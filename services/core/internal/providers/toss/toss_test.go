package toss

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	syntheticClientID     = "synthetic-client-id"
	syntheticClientSecret = "synthetic-client-secret-never-print"
)

var syntheticAliasKey = []byte("synthetic-alias-key-32-bytes-min")

type tossScript struct {
	t     *testing.T
	steps []func(*http.Request) *http.Response
	calls int
}

func (script *tossScript) RoundTrip(request *http.Request) (*http.Response, error) {
	script.t.Helper()
	if script.calls >= len(script.steps) {
		script.t.Fatalf("unexpected request %s %s", request.Method, request.URL)
	}
	step := script.steps[script.calls]
	script.calls++
	return step(request), nil
}

type tossRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn tossRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestTossTokenIsReusedUntilExpiryMargin(t *testing.T) {
	now := time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC)
	script := &tossScript{t: t}
	script.steps = []func(*http.Request) *http.Response{
		tokenStep(t, "token-a", 120),
		dailyPageStep(t, "token-a"),
		dailyPageStep(t, "token-a"),
		tokenStep(t, "token-b", 120),
		dailyPageStep(t, "token-b"),
	}
	client := newSyntheticClient(t, script)
	client.now = func() time.Time { return now }
	for range 2 {
		if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(91 * time.Second)
	if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
}

func TestTossTokenLifetimeStartsWhenTheRequestStarts(t *testing.T) {
	start := time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC)
	now := start
	slowToken := tokenStep(t, "token-a", 120)
	script := &tossScript{t: t}
	script.steps = []func(*http.Request) *http.Response{
		func(request *http.Request) *http.Response {
			now = now.Add(20 * time.Second)
			return slowToken(request)
		},
		dailyPageStep(t, "token-a"),
		tokenStep(t, "token-b", 120),
		dailyPageStep(t, "token-b"),
	}
	client := newSyntheticClient(t, script)
	client.now = func() time.Time { return now }
	if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	// 91s after the request started, the 30s margin passes the 120s lifetime.
	now = start.Add(91 * time.Second)
	if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
}

func TestTossStaleUnauthorizedKeepsTheNewerToken(t *testing.T) {
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token-b", 86400), dailyPageStep(t, "token-b"), dailyPageStep(t, "token-b"),
	}}
	client := newSyntheticClient(t, script)
	if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	// A concurrent call that got 401 for an older token must not drop token-b.
	client.invalidateToken("token-a")
	if _, err := client.Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
}

func TestTossRetriesOneUnauthorizedWithFreshToken(t *testing.T) {
	unauthorized := func(token string) func(*http.Request) *http.Response {
		return func(request *http.Request) *http.Response {
			assertGet(t, request, tossCandlesPath, token)
			return tossResponse(http.StatusUnauthorized, map[string]string{"WWW-Authenticate": `Bearer error="invalid_token"`}, `{"error":{"requestId":"REQ-1","code":"token-revoked","message":"revoked"}}`)
		}
	}
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token-a", 86400), unauthorized("token-a"), tokenStep(t, "token-b", 86400), dailyPageStep(t, "token-b"),
	}}
	if _, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d"); err != nil {
		t.Fatal(err)
	}
	if script.calls != 4 {
		t.Fatalf("requests=%d want=4", script.calls)
	}

	script = &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token-a", 86400), unauthorized("token-a"), tokenStep(t, "token-b", 86400), unauthorized("token-b"),
	}}
	client := newSyntheticClient(t, script)
	_, err := client.Candles(context.Background(), "005930", "1d")
	failure := assertTossErrorKind(t, err, "unauthorized")
	if failure.Operation != "candles" || failure.HTTPStatus != http.StatusUnauthorized || failure.ProviderCode != "token-revoked" || script.calls != 4 {
		t.Fatalf("error=%#v requests=%d", failure, script.calls)
	}
	if client.accessToken != "" {
		t.Fatal("rejected token stayed cached")
	}
}

func TestTossClassifiesFailuresWithoutRetryOrLeak(t *testing.T) {
	leakBody := `{"error":{"requestId":"REQ-SECRET-ID","code":"rate-limit-exceeded","message":"계좌 12345678901 오류","data":{"retryAfterSeconds":1}}}`
	for _, test := range []struct {
		status int
		body   string
		kind   string
		code   string
	}{
		{http.StatusBadRequest, leakBody, "invalid_request", "rate-limit-exceeded"},
		{http.StatusForbidden, leakBody, "forbidden", "rate-limit-exceeded"},
		{http.StatusNotFound, `{"error":{"requestId":"REQ-SECRET-ID","code":"stock-not-found","message":"없음"}}`, "not_found", "stock-not-found"},
		{http.StatusTooManyRequests, leakBody, "rate_limited", "rate-limit-exceeded"},
		{http.StatusInternalServerError, leakBody, "provider_unavailable", "rate-limit-exceeded"},
		{http.StatusServiceUnavailable, `not json REQ-SECRET-ID`, "provider_unavailable", ""},
		{http.StatusTeapot, `{"error":{"requestId":"REQ-SECRET-ID","code":"Bad Code <x>","message":"m"}}`, "http_error", ""},
		{http.StatusFound, ``, "http_error", ""},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
				tokenStep(t, "token-secret-value", 86400),
				func(*http.Request) *http.Response {
					return tossResponse(test.status, map[string]string{"Retry-After": "1", "X-Request-Id": "REQ-SECRET-ID", "Location": "https://example.invalid/"}, test.body)
				},
			}}
			_, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
			failure := assertTossErrorKind(t, err, test.kind)
			if failure.Operation != "candles" || failure.HTTPStatus != test.status || failure.ProviderCode != test.code || script.calls != 2 {
				t.Fatalf("error=%#v requests=%d", failure, script.calls)
			}
			assertNoLeak(t, err, "REQ-SECRET-ID", "12345678901", "token-secret-value", syntheticClientSecret, "계좌")
		})
	}
}

func TestTossTokenFailuresAreClassified(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		kind   string
		code   string
	}{
		{"oauth rejection", http.StatusUnauthorized, `{"error":"invalid_client","error_description":"secret synthetic-client-secret-never-print"}`, "unauthorized", "invalid_client"},
		{"oauth rate limit", http.StatusTooManyRequests, `{"error":{"requestId":"REQ-SECRET-ID","code":"rate-limit-exceeded","message":"m"}}`, "rate_limited", "rate-limit-exceeded"},
		{"token type", http.StatusOK, `{"access_token":"abc","token_type":"MAC","expires_in":86400}`, "invalid_token", ""},
		{"empty token", http.StatusOK, `{"access_token":"","token_type":"Bearer","expires_in":86400}`, "invalid_token", ""},
		{"header injection", http.StatusOK, `{"access_token":"abc\r\nX-Evil: 1","token_type":"Bearer","expires_in":86400}`, "invalid_token", ""},
		{"oversized token", http.StatusOK, `{"access_token":"` + strings.Repeat("a", 8193) + `","token_type":"Bearer","expires_in":86400}`, "invalid_token", ""},
		{"missing expiry", http.StatusOK, `{"access_token":"abc","token_type":"Bearer"}`, "invalid_token_expiry", ""},
		{"zero expiry", http.StatusOK, `{"access_token":"abc","token_type":"Bearer","expires_in":0}`, "invalid_token_expiry", ""},
		{"expiry inside margin", http.StatusOK, `{"access_token":"abc","token_type":"Bearer","expires_in":30}`, "invalid_token_expiry", ""},
		{"expiry beyond 31 days", http.StatusOK, `{"access_token":"abc","token_type":"Bearer","expires_in":2678401}`, "invalid_token_expiry", ""},
		{"string expiry", http.StatusOK, `{"access_token":"abc","token_type":"Bearer","expires_in":"86400"}`, "invalid_response", ""},
		{"trailing json", http.StatusOK, `{"access_token":"abc","token_type":"Bearer","expires_in":86400}{}`, "invalid_response", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
				func(request *http.Request) *http.Response {
					assertTokenRequest(t, request)
					return tossResponse(test.status, nil, test.body)
				},
			}}
			_, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
			failure := assertTossErrorKind(t, err, test.kind)
			if failure.Operation != "token" || failure.ProviderCode != test.code || script.calls != 1 {
				t.Fatalf("error=%#v requests=%d", failure, script.calls)
			}
			assertNoLeak(t, err, syntheticClientSecret, "REQ-SECRET-ID")
		})
	}
}

func TestTossTransportFailuresAreBounded(t *testing.T) {
	oversized := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(*http.Request) *http.Response {
			return tossResponse(http.StatusOK, nil, `{"result":"`+strings.Repeat("a", maxBodyBytes)+`"}`)
		},
	}}
	_, err := newSyntheticClient(t, oversized).Candles(context.Background(), "005930", "1d")
	assertTossErrorKind(t, err, "response_too_large")

	failing := newSyntheticClient(t, tossRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial synthetic-client-secret-never-print")
	}))
	_, err = failing.Candles(context.Background(), "005930", "1d")
	assertTossErrorKind(t, err, "network_error")
	assertNoLeak(t, err, syntheticClientSecret)

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	waiting := newSyntheticClient(t, tossRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		return nil, request.Context().Err()
	}))
	_, err = waiting.Candles(expired, "005930", "1d")
	assertTossErrorKind(t, err, "timeout")
}

// A null result must not decode into an empty list (for example "no accounts").
func TestTossGetRejectsNullResultForListDestinations(t *testing.T) {
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(*http.Request) *http.Response { return tossResponse(http.StatusOK, nil, `{"result":null}`) },
	}}
	var rows []map[string]any
	err := newSyntheticClient(t, script).get(context.Background(), "list", "/api/v1/list", url.Values{}, nil, &rows)
	assertTossErrorKind(t, err, "invalid_response")
}

func TestTossRejectsInvalidConfiguration(t *testing.T) {
	for _, credentials := range [][2]string{{"", "secret"}, {"id", ""}} {
		if _, err := NewClient(Config{ClientID: credentials[0], ClientSecret: credentials[1], AliasKey: syntheticAliasKey}); err == nil {
			t.Fatalf("accepted credentials %q", credentials)
		} else {
			assertTossErrorKind(t, err, "invalid_config")
		}
	}
	var client *Client
	_, err := client.Candles(context.Background(), "005930", "1d")
	assertTossErrorKind(t, err, "invalid_config")
}

func newSyntheticClient(t *testing.T, transport http.RoundTripper) *Client {
	t.Helper()
	client, err := NewClient(Config{
		ClientID: syntheticClientID, ClientSecret: syntheticClientSecret, AliasKey: syntheticAliasKey,
		Transport: transport, Now: func() time.Time { return time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func tokenStep(t *testing.T, token string, expiresIn int) func(*http.Request) *http.Response {
	return func(request *http.Request) *http.Response {
		assertTokenRequest(t, request)
		return tossResponse(http.StatusOK, nil, `{"access_token":"`+token+`","token_type":"Bearer","expires_in":`+strconv.Itoa(expiresIn)+`}`)
	}
}

func dailyPageStep(t *testing.T, token string) func(*http.Request) *http.Response {
	return func(request *http.Request) *http.Response {
		assertGet(t, request, tossCandlesPath, token)
		return tossResponse(http.StatusOK, nil, `{"result":{"candles":[`+candleJSON("2026-03-25T00:00:00+09:00", "100", "110", "90", "105", "10")+`],"nextBefore":null}}`)
	}
}

func tossResponse(status int, headers map[string]string, body string) *http.Response {
	header := http.Header{}
	for key, value := range headers {
		header.Set(key, value)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func assertTokenRequest(t *testing.T, request *http.Request) {
	t.Helper()
	if request.Method != http.MethodPost || request.URL.String() != "https://openapi.tossinvest.com/oauth2/token" ||
		request.Header.Get("Authorization") != "" || request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("token request=%s %s headers=%v", request.Method, request.URL, request.Header)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	values, err := url.ParseQuery(string(body))
	want := url.Values{"grant_type": {"client_credentials"}, "client_id": {syntheticClientID}, "client_secret": {syntheticClientSecret}}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("token form=%v err=%v", values, err)
	}
}

func assertGet(t *testing.T, request *http.Request, path, token string) url.Values {
	t.Helper()
	if request.Method != http.MethodGet || request.URL.Scheme != "https" || request.URL.Host != "openapi.tossinvest.com" || request.URL.Path != path ||
		request.Header.Get("Authorization") != "Bearer "+token || request.Body != nil && request.Body != http.NoBody {
		t.Fatalf("request=%s %s authorization=%q", request.Method, request.URL, request.Header.Get("Authorization"))
	}
	return request.URL.Query()
}

func assertTossErrorKind(t *testing.T, err error, kind string) *TossError {
	t.Helper()
	var failure *TossError
	if !errors.As(err, &failure) || failure.Kind != kind {
		t.Fatalf("error=%v want kind %s", err, kind)
	}
	return failure
}

func assertNoLeak(t *testing.T, err error, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(err.Error(), value) {
			t.Fatalf("error %q exposes %q", err, value)
		}
	}
}
