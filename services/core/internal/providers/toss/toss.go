package toss

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"omni-folio/services/core/internal/exact"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	tossBaseURL     = "https://openapi.tossinvest.com"
	tossTokenPath   = "/oauth2/token"
	tossCallTimeout = 10 * time.Second
	tossTokenSkew   = 30 * time.Second
	// shortcut: Toss documents no maximum token lifetime; 31 days bounds stale
	// token reuse and Duration overflow until a maximum is published.
	tossMaxTokenSeconds = 31 * 24 * 60 * 60
	maxBodyBytes        = 1 << 20
	maxTokenBytes       = 8192
	maxDecimalLength    = 30
)

var (
	tossProviderCodePattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	tossTokenPattern        = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
	tossDecimalPattern      = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

// TossError carries only a classification. Provider messages, request IDs and
// hint data are dropped because they may echo account or credential values.
type TossError struct {
	Kind         string
	Operation    string
	HTTPStatus   int
	ProviderCode string
}

func (e *TossError) Error() string {
	if e == nil {
		return "toss request failed"
	}
	message := "toss " + e.Kind
	if e.Operation != "" {
		message += " (" + e.Operation + ")"
	}
	if e.HTTPStatus != 0 {
		message += fmt.Sprintf(" status=%d", e.HTTPStatus)
	}
	if e.ProviderCode != "" {
		message += " code=" + e.ProviderCode
	}
	return message
}

// Client holds one access token. Toss revokes the previous token whenever the
// same client ID issues a new one, so share one Client per client ID.
type Client struct {
	clientID     string
	clientSecret string
	aliasKey     []byte
	transport    http.RoundTripper
	now          func() time.Time

	tokenMu        sync.Mutex
	accessToken    string
	tokenExpiresAt time.Time
}

// Config holds the credentials and the network seam. A nil Transport or Now
// keeps http.DefaultTransport or time.Now.
type Config struct {
	ClientID, ClientSecret string
	AliasKey               []byte
	Transport              http.RoundTripper
	Now                    func() time.Time
}

// NewClient needs an alias key of at least 32 bytes; account numbers and order
// IDs leave the client only as keyed HMAC aliases.
func NewClient(config Config) (*Client, error) {
	if config.ClientID == "" || config.ClientSecret == "" || len(config.AliasKey) < 32 {
		return nil, &TossError{Kind: "invalid_config"}
	}
	client := &Client{
		clientID: config.ClientID, clientSecret: config.ClientSecret, aliasKey: append([]byte(nil), config.AliasKey...),
		transport: config.Transport, now: config.Now,
	}
	if client.transport == nil {
		client.transport = http.DefaultTransport
	}
	if client.now == nil {
		client.now = time.Now
	}
	return client, nil
}

func (c *Client) get(ctx context.Context, operation, path string, query url.Values, account http.Header, destination any) error {
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		headers := account.Clone()
		if headers == nil {
			headers = http.Header{}
		}
		headers.Set("Authorization", "Bearer "+token)
		headers.Set("Accept", "application/json")
		response, body, err := c.roundTrip(ctx, operation, http.MethodGet, path+"?"+query.Encode(), nil, headers)
		if err != nil {
			return err
		}
		if response.StatusCode == http.StatusUnauthorized {
			c.invalidateToken(token)
			if attempt == 0 {
				if token, err = c.token(ctx); err != nil {
					return err
				}
				continue
			}
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return tossHTTPError(operation, response.StatusCode, body)
		}
		var envelope struct {
			Result json.RawMessage `json:"result"`
		}
		if tossDecode(body, &envelope) != nil || len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null")) ||
			json.Unmarshal(envelope.Result, destination) != nil {
			return &TossError{Kind: "invalid_response", Operation: operation}
		}
		return nil
	}
}

func (c *Client) token(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.accessToken != "" && c.now().Add(tossTokenSkew).Before(c.tokenExpiresAt) {
		return c.accessToken, nil
	}
	requestedAt := c.now()
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.clientID}, "client_secret": {c.clientSecret}}
	headers := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/json"}}
	response, body, err := c.roundTrip(ctx, "token", http.MethodPost, tossTokenPath, []byte(form.Encode()), headers)
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", tossHTTPError("token", response.StatusCode, body)
	}
	var tokenResponse struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   *int64 `json:"expires_in"`
	}
	if tossDecode(body, &tokenResponse) != nil {
		return "", &TossError{Kind: "invalid_response", Operation: "token"}
	}
	if !strings.EqualFold(tokenResponse.TokenType, "Bearer") || len(tokenResponse.AccessToken) > maxTokenBytes || !tossTokenPattern.MatchString(tokenResponse.AccessToken) {
		return "", &TossError{Kind: "invalid_token", Operation: "token"}
	}
	if tokenResponse.ExpiresIn == nil || *tokenResponse.ExpiresIn <= 0 || *tokenResponse.ExpiresIn > tossMaxTokenSeconds {
		return "", &TossError{Kind: "invalid_token_expiry", Operation: "token"}
	}
	// Count the lifetime from the request start so network delay only shortens it.
	expiresAt := requestedAt.Add(time.Duration(*tokenResponse.ExpiresIn) * time.Second)
	if !expiresAt.After(c.now().Add(tossTokenSkew)) {
		return "", &TossError{Kind: "invalid_token_expiry", Operation: "token"}
	}
	c.accessToken, c.tokenExpiresAt = tokenResponse.AccessToken, expiresAt
	return c.accessToken, nil
}

func (c *Client) invalidateToken(stale string) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if hmac.Equal([]byte(c.accessToken), []byte(stale)) {
		c.accessToken = ""
		c.tokenExpiresAt = time.Time{}
	}
}

func (c *Client) roundTrip(ctx context.Context, operation, method, target string, payload []byte, headers http.Header) (*http.Response, []byte, error) {
	callCtx, cancel := context.WithTimeout(ctx, tossCallTimeout)
	defer cancel()
	var requestBody io.Reader
	if payload != nil {
		requestBody = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(callCtx, method, tossBaseURL+target, requestBody)
	if err != nil {
		return nil, nil, &TossError{Kind: "invalid_request", Operation: operation}
	}
	request.Header = headers.Clone()
	response, err := c.transport.RoundTrip(request)
	if err != nil {
		kind := "network_error"
		if callCtx.Err() != nil {
			kind = "timeout"
		}
		return nil, nil, &TossError{Kind: kind, Operation: operation}
	}
	if response == nil || response.Body == nil {
		return nil, nil, &TossError{Kind: "invalid_response", Operation: operation}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return nil, nil, &TossError{Kind: "network_error", Operation: operation}
	}
	if len(body) > maxBodyBytes {
		return nil, nil, &TossError{Kind: "response_too_large", Operation: operation}
	}
	return response, body, nil
}

func tossHTTPError(operation string, status int, body []byte) error {
	kind := "http_error"
	switch {
	case status == http.StatusBadRequest:
		kind = "invalid_request"
	case status == http.StatusUnauthorized:
		kind = "unauthorized"
	case status == http.StatusForbidden:
		kind = "forbidden"
	case status == http.StatusNotFound:
		kind = "not_found"
	case status == http.StatusTooManyRequests:
		kind = "rate_limited"
	case status >= 500 && status <= 599:
		kind = "provider_unavailable"
	}
	return &TossError{Kind: kind, Operation: operation, HTTPStatus: status, ProviderCode: tossErrorCode(body)}
}

// tossErrorCode reads the API envelope {"error":{"code":...}} or the OAuth
// form {"error":"..."} and keeps only a plain identifier.
func tossErrorCode(body []byte) string {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(envelope.Error, &code) != nil {
		var apiError struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(envelope.Error, &apiError) != nil {
			return ""
		}
		code = apiError.Code
	}
	if !tossProviderCodePattern.MatchString(code) {
		return ""
	}
	return code
}

func tossDecode(body []byte, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return &TossError{Kind: "invalid_response"}
	}
	return nil
}

// tossDecimal accepts the plain decimal strings Toss documents (no sign prefix,
// grouping or exponent) and returns the exact value and its canonical form.
func tossDecimal(raw string) (*big.Rat, string, bool) {
	if len(raw) == 0 || len(raw) > maxDecimalLength || !tossDecimalPattern.MatchString(raw) {
		return nil, "", false
	}
	number, ok := new(big.Rat).SetString(raw)
	if !ok {
		return nil, "", false
	}
	canonical, err := exact.FormatDecimal(number)
	return number, canonical, err == nil
}
