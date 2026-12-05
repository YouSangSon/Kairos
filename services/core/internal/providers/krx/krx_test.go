package krx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }

func krxResponse(status int, headers map[string]string, body string) *http.Response {
	header := http.Header{}
	for key, value := range headers {
		header.Set(key, value)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

// newSyntheticClient answers every request with response and counts calls.
func newSyntheticClient(t *testing.T, calls *int, respond func(*http.Request) (*http.Response, error)) *Client {
	t.Helper()
	clock := time.Date(2026, 12, 5, 1, 0, 0, 123_000_000, time.UTC)
	client, err := NewClient(Config{AuthKey: syntheticAuthKey, Now: func() time.Time { clock = clock.Add(333 * time.Millisecond); return clock },
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) { *calls++; return respond(request) })})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestKRXDailySendsOneKeyedGetAndReturnsTheExactBody(t *testing.T) {
	body := `{"OutBlock_1":[{"BAS_DD":"20200414","ISU_CD":"005930","ISU_NM":"삼성전자","TDD_CLSPRC":"49,000"},{"BAS_DD":"20200414","ISU_CD":"000660","ISU_NM":"SK하이닉스 <보통주> & 1","TDD_CLSPRC":"85,600"}]}`
	for _, test := range []struct{ dataset, path, body string }{
		{"stk_bydd_trd", "/svc/apis/sto/stk_bydd_trd", body},
		{"kospi_dd_trd", "/svc/apis/idx/kospi_dd_trd", `{"OutBlock_1":[{"BAS_DD":"20200414","IDX_NM":"코스피"}]}`},
		{"stk_isu_base_info", "/svc/apis/sto/stk_isu_base_info", `{"OutBlock_1":[{"ISU_CD":"005930"}]}`},
	} {
		t.Run(test.dataset, func(t *testing.T) {
			calls := 0
			client := newSyntheticClient(t, &calls, func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet || request.URL.String() != "https://data-dbg.krx.co.kr"+test.path+"?basDd=20200414" ||
					request.Body != nil && request.Body != http.NoBody {
					t.Fatalf("request = %s %s", request.Method, request.URL)
				}
				if got := request.Header["AUTH_KEY"]; len(got) != 1 || got[0] != syntheticAuthKey || request.Header.Get("Authorization") != "" {
					t.Fatalf("AUTH_KEY header = %q", request.Header)
				}
				return krxResponse(http.StatusOK, map[string]string{"Content-Type": "application/json"}, test.body), nil
			})
			daily, err := client.Daily(context.Background(), test.dataset, "20200414")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(daily.Body, []byte(test.body)) || daily.Host != "data-dbg.krx.co.kr" || daily.Path != test.path || daily.BasDd != "20200414" || calls != 1 {
				t.Fatalf("daily = %+v calls=%d", daily, calls)
			}
			if !daily.FetchStartedAt.Equal(time.Date(2026, 12, 5, 1, 0, 0, 456_000_000, time.UTC)) || !daily.FetchedAt.Equal(time.Date(2026, 12, 5, 1, 0, 0, 789_000_000, time.UTC)) {
				t.Fatalf("fetch times = %s %s", daily.FetchStartedAt, daily.FetchedAt)
			}
		})
	}
	calls := 0
	daily, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return krxResponse(http.StatusOK, nil, body), nil
	}).Daily(context.Background(), "stk_bydd_trd", "20200414")
	if err != nil || daily.Rows != 2 {
		t.Fatalf("rows = %d, %v", daily.Rows, err)
	}
	daily, err = newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return krxResponse(http.StatusOK, nil, `{"OutBlock_1":[]}`), nil
	}).Daily(context.Background(), "stk_bydd_trd", "20200415")
	if err != nil || daily.Rows != 0 || string(daily.Body) != `{"OutBlock_1":[]}` {
		t.Fatalf("empty daily = %+v, %v", daily, err)
	}
}

func TestKRXDailyRejectsUnknownDatasetsAndDatesBeforeTheNetwork(t *testing.T) {
	for _, test := range []struct{ dataset, basDd, kind string }{
		{"stk_bydd_trd2", "20200414", "unknown_dataset"},
		{"", "20200414", "unknown_dataset"},
		{"../stk_bydd_trd", "20200414", "unknown_dataset"},
		{"stk_bydd_trd", "2020-04-14", "invalid_date"},
		{"stk_bydd_trd", "20200231", "invalid_date"},
		{"stk_bydd_trd", "2020041", "invalid_date"},
	} {
		calls := 0
		_, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
			return krxResponse(http.StatusOK, nil, `{"OutBlock_1":[]}`), nil
		}).Daily(context.Background(), test.dataset, test.basDd)
		assertKRXErrorKind(t, err, test.kind)
		if calls != 0 {
			t.Fatalf("%s/%s reached the network", test.dataset, test.basDd)
		}
	}
	if _, err := DatasetFloor("stk_bydd_trd2"); err == nil {
		t.Fatal("unknown dataset has a floor")
	}
	for name, want := range map[string]string{"stk_bydd_trd": "20100104", "knx_bydd_trd": "20130701", "knx_isu_base_info": "20130701", "kosdaq_dd_trd": "20100104"} {
		if floor, err := DatasetFloor(name); err != nil || floor.Format("20060102") != want || floor.Location() != time.UTC {
			t.Fatalf("%s floor = %s, %v", name, floor, err)
		}
	}
}

func TestKRXDailyBodyCheckRejectsUnexpectedShapes(t *testing.T) {
	for name, body := range map[string]string{
		"invalid utf8":       "{\"OutBlock_1\":[{\"BAS_DD\":\"20200414\",\"ISU_NM\":\"\xff\"}]}",
		"bom":                "\xEF\xBB\xBF" + `{"OutBlock_1":[]}`,
		"extra top key":      `{"OutBlock_1":[],"respCode":"200"}`,
		"duplicate top key":  `{"OutBlock_1":[],"OutBlock_1":[]}`,
		"missing block":      `{}`,
		"other block":        `{"OutBlock_2":[]}`,
		"null block":         `{"OutBlock_1":null}`,
		"object block":       `{"OutBlock_1":{"BAS_DD":"20200414"}}`,
		"string rows":        `{"OutBlock_1":["20200414"]}`,
		"null row":           `{"OutBlock_1":[null]}`,
		"top array":          `[{"OutBlock_1":[]}]`,
		"trailing value":     `{"OutBlock_1":[]} {}`,
		"truncated":          `{"OutBlock_1":[{"BAS_DD":"20200414"}`,
		"BAS_DD mismatch":    `{"OutBlock_1":[{"BAS_DD":"20200414"},{"BAS_DD":"20200413"}]}`,
		"BAS_DD missing":     `{"OutBlock_1":[{"ISU_CD":"005930"}]}`,
		"BAS_DD number":      `{"OutBlock_1":[{"BAS_DD":20200414}]}`,
		"200 error envelope": `{"respCode":"401","respMsg":"Unauthorized API Call"}`,
		"empty":              ``,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			_, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
				return krxResponse(http.StatusOK, nil, body), nil
			}).Daily(context.Background(), "stk_bydd_trd", "20200414")
			assertKRXErrorKind(t, err, "invalid_body")
			assertNoLeak(t, err.Error(), "Unauthorized API Call", "005930")
		})
	}
	calls := 0
	_, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return krxResponse(http.StatusOK, nil, `{"OutBlock_1":[null]}`), nil
	}).Daily(context.Background(), "stk_isu_base_info", "20200414")
	assertKRXErrorKind(t, err, "invalid_body")
}

func TestKRXDailyClassifiesFailuresWithoutRetryOrLeak(t *testing.T) {
	leakBody := `{"respMsg":"key ` + syntheticAuthKey + ` rejected","OutBlock_1":[]}`
	for _, test := range []struct {
		status int
		kind   string
	}{
		{http.StatusBadRequest, "invalid_request"},
		{http.StatusUnauthorized, "unauthorized"},
		{http.StatusForbidden, "forbidden"},
		{http.StatusNotFound, "not_found"},
		{http.StatusTooManyRequests, "rate_limited"},
		{http.StatusInternalServerError, "provider_unavailable"},
		{http.StatusServiceUnavailable, "provider_unavailable"},
		{http.StatusFound, "http_error"},
		{http.StatusNoContent, "http_error"},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			calls := 0
			_, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
				return krxResponse(test.status, map[string]string{"Location": "https://example.invalid/" + syntheticAuthKey, "X-Echo": syntheticAuthKey}, leakBody), nil
			}).Daily(context.Background(), "stk_bydd_trd", "20200414")
			failure := assertKRXErrorKind(t, err, test.kind)
			if failure.HTTPStatus != test.status || calls != 1 {
				t.Fatalf("error=%#v calls=%d", failure, calls)
			}
			assertNoLeak(t, err.Error(), syntheticAuthKey, "rejected", "example.invalid")
		})
	}
}

func TestKRXDailyTransportFailuresAreBounded(t *testing.T) {
	calls := 0
	_, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return krxResponse(http.StatusOK, nil, `{"OutBlock_1":[{"BAS_DD":"20200414","X":"`+strings.Repeat("a", maxBodyBytes)+`"}]}`), nil
	}).Daily(context.Background(), "stk_bydd_trd", "20200414")
	assertKRXErrorKind(t, err, "response_too_large")

	exact := `{"OutBlock_1":[{"BAS_DD":"20200414","X":"` + strings.Repeat("a", maxBodyBytes-45) + `"}]}`
	if len(exact) != maxBodyBytes {
		t.Fatalf("fixture length %d", len(exact))
	}
	if _, err := newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return krxResponse(http.StatusOK, nil, exact), nil
	}).Daily(context.Background(), "stk_bydd_trd", "20200414"); err != nil {
		t.Fatalf("1 MiB body rejected: %v", err)
	}

	_, err = newSyntheticClient(t, &calls, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial " + syntheticAuthKey)
	}).Daily(context.Background(), "stk_bydd_trd", "20200414")
	assertKRXErrorKind(t, err, "network_error")
	assertNoLeak(t, err.Error(), syntheticAuthKey)

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = newSyntheticClient(t, &calls, func(request *http.Request) (*http.Response, error) {
		return nil, request.Context().Err()
	}).Daily(expired, "stk_bydd_trd", "20200414")
	assertKRXErrorKind(t, err, "timeout")

	var deadline time.Time
	_, _ = newSyntheticClient(t, &calls, func(request *http.Request) (*http.Response, error) {
		deadline, _ = request.Context().Deadline()
		return krxResponse(http.StatusOK, nil, `{"OutBlock_1":[]}`), nil
	}).Daily(context.Background(), "stk_bydd_trd", "20200414")
	if remaining := time.Until(deadline); remaining <= 9*time.Second || remaining > 10*time.Second {
		t.Fatalf("per-call deadline remaining = %s", remaining)
	}
}

func TestKRXRejectsInvalidConfiguration(t *testing.T) {
	for _, key := range []string{"", " ", "key\n", strings.Repeat("k", 1025)} {
		_, err := NewClient(Config{AuthKey: key})
		assertKRXErrorKind(t, err, "invalid_config")
	}
}

func assertKRXErrorKind(t *testing.T, err error, kind string) *Error {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Kind != kind {
		t.Fatalf("error=%v want kind %s", err, kind)
	}
	return failure
}

func assertNoLeak(t *testing.T, text string, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(text, value) {
			t.Fatalf("%q exposes %q", text, value)
		}
	}
}
