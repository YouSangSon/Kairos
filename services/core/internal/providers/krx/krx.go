// Package krx reads KRX Data Marketplace OPEN API daily datasets.
package krx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"
)

const (
	krxHost        = "data-dbg.krx.co.kr"
	krxCallTimeout = 10 * time.Second
	maxBodyBytes   = 1 << 20
)

// Error carries only a classification. Response bodies and headers are
// dropped because they may echo the request or the key.
type Error struct {
	Kind       string
	HTTPStatus int
}

func (e *Error) Error() string {
	if e == nil {
		return "krx request failed"
	}
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("krx %s status=%d", e.Kind, e.HTTPStatus)
	}
	return "krx " + e.Kind
}

type dataset struct {
	group     string
	dateField bool
	floor     string
}

var datasets = map[string]dataset{
	"stk_bydd_trd":      {"sto", true, "20100104"},
	"ksq_bydd_trd":      {"sto", true, "20100104"},
	"knx_bydd_trd":      {"sto", true, "20130701"},
	"stk_isu_base_info": {"sto", false, "20100104"},
	"ksq_isu_base_info": {"sto", false, "20100104"},
	"knx_isu_base_info": {"sto", false, "20130701"},
	"krx_dd_trd":        {"idx", true, "20100104"},
	"kospi_dd_trd":      {"idx", true, "20100104"},
	"kosdaq_dd_trd":     {"idx", true, "20100104"},
}

// DatasetFloor returns the first basDd a dataset accepts as a UTC-midnight
// calendar date, or an unknown_dataset error.
func DatasetFloor(name string) (time.Time, error) {
	spec, ok := datasets[name]
	if !ok {
		return time.Time{}, &Error{Kind: "unknown_dataset"}
	}
	floor, _ := time.Parse("20060102", spec.floor)
	return floor, nil
}

// Config holds the key and the network seam. A nil Transport or Now keeps
// http.DefaultTransport or time.Now.
type Config struct {
	AuthKey   string
	Transport http.RoundTripper
	Now       func() time.Time
}

type Client struct {
	authKey   string
	transport http.RoundTripper
	now       func() time.Time
}

func NewClient(config Config) (*Client, error) {
	if !validAuthKey(config.AuthKey) {
		return nil, &Error{Kind: "invalid_config"}
	}
	client := &Client{authKey: config.AuthKey, transport: config.Transport, now: config.Now}
	if client.transport == nil {
		client.transport = http.DefaultTransport
	}
	if client.now == nil {
		client.now = time.Now
	}
	return client, nil
}

// Daily is one checked response: the exact body bytes after transport
// decompression and the request that produced them.
type Daily struct {
	Host, Path, BasDd         string
	Body                      []byte
	Rows                      int
	FetchStartedAt, FetchedAt time.Time
}

// Daily sends one GET for dataset and basDd. Redirects are not followed and a
// non-200 status is classified without reading its body.
func (c *Client) Daily(ctx context.Context, name, basDd string) (Daily, error) {
	spec, ok := datasets[name]
	if !ok {
		return Daily{}, &Error{Kind: "unknown_dataset"}
	}
	if _, err := time.Parse("20060102", basDd); err != nil {
		return Daily{}, &Error{Kind: "invalid_date"}
	}
	path := "/svc/apis/" + spec.group + "/" + name
	callCtx, cancel := context.WithTimeout(ctx, krxCallTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, http.MethodGet, "https://"+krxHost+path+"?"+url.Values{"basDd": {basDd}}.Encode(), nil)
	if err != nil {
		return Daily{}, &Error{Kind: "invalid_request"}
	}
	// Assign directly so the documented AUTH_KEY spelling is not canonicalized.
	request.Header["AUTH_KEY"] = []string{c.authKey}
	request.Header.Set("Accept", "application/json")
	startedAt := c.now()
	response, err := c.transport.RoundTrip(request)
	if err != nil {
		if callCtx.Err() != nil {
			return Daily{}, &Error{Kind: "timeout"}
		}
		return Daily{}, &Error{Kind: "network_error"}
	}
	if response == nil || response.Body == nil {
		return Daily{}, &Error{Kind: "invalid_response"}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Daily{}, httpError(response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		if callCtx.Err() != nil {
			return Daily{}, &Error{Kind: "timeout"}
		}
		return Daily{}, &Error{Kind: "network_error"}
	}
	if len(body) > maxBodyBytes {
		return Daily{}, &Error{Kind: "response_too_large"}
	}
	rows, ok := checkBody(body, spec.dateField, basDd)
	if !ok {
		return Daily{}, &Error{Kind: "invalid_body"}
	}
	return Daily{Host: krxHost, Path: path, BasDd: basDd, Body: body, Rows: rows, FetchStartedAt: startedAt, FetchedAt: c.now()}, nil
}

func httpError(status int) error {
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
	return &Error{Kind: kind, HTTPStatus: status}
}

// checkBody accepts valid UTF-8 holding exactly
// {"OutBlock_1":[{...},...]}. When the dataset has BAS_DD, every row must
// carry the requested basDd as a string.
func checkBody(body []byte, dateField bool, basDd string) (int, bool) {
	// encoding/json rejects a leading BOM.
	if !utf8.Valid(body) {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return 0, false
	}
	if token, err := dec.Token(); err != nil || token != "OutBlock_1" {
		return 0, false
	}
	var rows []map[string]json.RawMessage
	if dec.Decode(&rows) != nil || rows == nil {
		return 0, false
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return 0, false
	}
	for _, row := range rows {
		if row == nil {
			return 0, false
		}
		if dateField {
			var day string
			if json.Unmarshal(row["BAS_DD"], &day) != nil || day != basDd {
				return 0, false
			}
		}
	}
	return len(rows), true
}
