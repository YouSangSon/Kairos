package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "omni-folio/services/core/internal/providers/kiwoom"
)

const syntheticTossSecret = "synthetic-toss-secret-never-print"

func syntheticTossRecord() []byte {
	alias := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	return []byte(`{"schema_version":"toss-read.v1","client_id":"synthetic-toss-id","client_secret":"` + syntheticTossSecret + `","alias_key_base64":"` + alias + `"}`)
}

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

// tossDailyHistory serves daily KST bars from first to last, one bar per page.
func tossDailyHistory(t *testing.T, first, last time.Time) http.RoundTripper {
	kst := time.FixedZone("KST", 9*60*60)
	return kiwoomRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "openapi.tossinvest.com" {
			t.Fatalf("unexpected host %s", request.URL.Host)
		}
		if request.URL.Path == "/oauth2/token" {
			return jsonResponse(`{"access_token":"synthetic-token","token_type":"Bearer","expires_in":86400}`), nil
		}
		before := last
		if raw := request.URL.Query().Get("before"); raw != "" {
			before, _ = time.Parse(time.RFC3339, raw)
		}
		if before.Before(first) {
			return jsonResponse(`{"result":{"candles":[],"nextBefore":null}}`), nil
		}
		at := last
		if before.Before(last) {
			at = first.Add(before.Sub(first) / (24 * time.Hour) * (24 * time.Hour))
		}
		return jsonResponse(`{"result":{"candles":[{"timestamp":"` + at.In(kst).Format(time.RFC3339) +
			`","openPrice":"1","highPrice":"1","lowPrice":"1","closePrice":"1","volume":"0","currency":"KRW"}],"nextBefore":null}}`), nil
	})
}

// kiwoomDailyHistory serves daily bars on or before base_dt, newest first, in
// pages of pageSize rows.
func kiwoomDailyHistory(t *testing.T, first, last time.Time, pageSize int) http.RoundTripper {
	return kiwoomRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == kiwoomTokenPath {
			return jsonResponse(syntheticTokenJSON("synthetic-token")), nil
		}
		var body sdk.MockCandleRequestBody
		if request.URL.Path != kiwoomChartPath || json.NewDecoder(request.Body).Decode(&body) != nil {
			t.Fatalf("unexpected Kiwoom request %s", request.URL)
		}
		base, _ := time.ParseInLocation("20060102", body.BaseDate, first.Location())
		var rows []string
		for day := last; !day.Before(first) && len(rows) <= pageSize; day = day.AddDate(0, 0, -1) {
			if !day.After(base) {
				rows = append(rows, strings.Replace(captureDailyRow, "20260824", day.Format("20060102"), 1))
			}
		}
		response := jsonResponse(candleDailyBody(strings.Join(rows[:min(len(rows), pageSize)], ",")))
		response.Header.Set("api-id", "ka10081")
		if len(rows) > pageSize {
			response.Header.Set("cont-yn", "Y")
			response.Header.Set("next-key", "next")
		}
		return response, nil
	})
}

func runHistoryDepthCommand(t *testing.T, args []string, config Config) (map[string]any, string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Run(context.Background(), "market-history-depth", args, config, &out)
	var report map[string]any
	if err == nil && json.Unmarshal(out.Bytes(), &report) != nil {
		t.Fatalf("success without one JSON report: %q", out.String())
	}
	return report, out.String(), err
}

func TestMarketHistoryDepthReportsTossDailyBounds(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	first, last := time.Date(2001, 6, 12, 0, 0, 0, 0, kst), time.Date(2026, 3, 25, 0, 0, 0, 0, kst)
	clock := time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC)
	reads, waits := 0, 0
	pacerClock := mockSyncNow()
	pacer := sdk.NewMockReadPacer(func() time.Time { return pacerClock }, func(ctx context.Context, delay time.Duration) error {
		waits++
		pacerClock = pacerClock.Add(delay)
		return ctx.Err()
	})
	report, raw, err := runHistoryDepthCommand(t, []string{"-provider", "toss", "-symbol", "005930", "-interval", "1d"}, Config{
		ReadTossSecret: func(context.Context) ([]byte, error) { reads++; return syntheticTossRecord(), nil },
		Transport:      tossDailyHistory(t, first, last),
		Now:            func() time.Time { clock = clock.Add(time.Millisecond); return clock },
		Pacer:          pacer,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"schema_version": "market-history-depth.v1", "provider": "toss", "environment": "production", "symbol": "005930", "interval": "1d",
		"at_basis": "provider_offset", "oldest_at_search_floor": false, "search_floor": "1970-01-01T00:00:00+09:00",
		"newest": map[string]any{"provider_time": "2026-03-25T00:00:00+09:00", "at": "2026-03-24T15:00:00Z"},
		"oldest": map[string]any{"provider_time": "2001-06-12T00:00:00+09:00", "at": "2001-06-11T15:00:00Z"},
	}
	for key, value := range want {
		if fmt.Sprint(report[key]) != fmt.Sprint(value) {
			t.Fatalf("%s = %v, want %v", key, report[key], value)
		}
	}
	if requests, _ := report["requests"].(float64); requests < 2 || requests > 40 || waits != int(requests)-1 || reads != 1 || report["fetched_at"].(string) <= report["fetch_started_at"].(string) {
		t.Fatalf("report = %s (secret reads %d, paced waits %d)", raw, reads, waits)
	}
	if strings.Contains(raw, syntheticTossSecret) || strings.Contains(raw, "synthetic-token") {
		t.Fatal("report leaked a credential")
	}
}

func TestMarketHistoryDepthReportsKiwoomMockDailyBounds(t *testing.T) {
	kst := time.FixedZone("Asia/Seoul", 9*60*60)
	report, raw, err := runHistoryDepthCommand(t, []string{"-provider", "kiwoom-mock", "-symbol", "005930", "-interval", "1d"}, Config{
		ReadSecret: func(context.Context) ([]byte, error) { return mockSyncSecret("9876543210"), nil },
		Transport:  kiwoomDailyHistory(t, time.Date(1985, 1, 4, 0, 0, 0, 0, kst), time.Date(2030, 1, 1, 0, 0, 0, 0, kst), 600),
		Now:        mockSyncNow,
		Pacer:      mockSyncPacer(),
	})
	if err != nil {
		t.Fatal(err)
	}
	newest, oldest := report["newest"].(map[string]any), report["oldest"].(map[string]any)
	if report["provider"] != "kiwoom" || report["environment"] != "mock" || report["at_basis"] != "assumed_asia_seoul" ||
		newest["provider_time"] != "20300101" || oldest["provider_time"] != "19850104" || oldest["at"] != "1985-01-03T15:00:00Z" ||
		report["oldest_at_search_floor"] != false || strings.Contains(raw, "9876543210") {
		t.Fatalf("report = %s", raw)
	}
}

func TestMarketHistoryDepthRejectsBadInputsBeforeReadingSecrets(t *testing.T) {
	failRead := func(context.Context) ([]byte, error) { t.Fatal("secret read before input validation"); return nil, nil }
	for _, args := range [][]string{
		{}, {"-provider", "toss", "-symbol", "005930"}, {"-provider", "toss", "-symbol", "005930", "-interval", "5m"},
		{"-provider", "alpaca", "-symbol", "AAPL", "-interval", "1d"}, {"-provider", "toss", "-interval", "1d"},
		{"-provider", "kiwoom-mock", "-symbol", "AAPL", "-interval", "1d"}, {"-provider", "toss", "-symbol", "005930", "-interval", "1d", "extra"},
		{"-provider", "toss", "-symbol", "AAPL/X", "-interval", "1d"}, {"-provider", "kiwoom-mock", "-symbol", "005930", "-interval", "5m"},
	} {
		_, _, err := runHistoryDepthCommand(t, args, Config{ReadSecret: failRead, ReadTossSecret: failRead, Transport: kiwoomRoundTripFunc(nil), Now: mockSyncNow, Pacer: mockSyncPacer()})
		if err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	tossArgs := []string{"-provider", "toss", "-symbol", "005930", "-interval", "1d"}
	for name, config := range map[string]Config{
		"pacer":     {ReadTossSecret: failRead, Transport: kiwoomRoundTripFunc(nil), Now: mockSyncNow},
		"transport": {ReadTossSecret: failRead, Now: mockSyncNow, Pacer: mockSyncPacer()},
		"clock":     {ReadTossSecret: failRead, Transport: kiwoomRoundTripFunc(nil), Pacer: mockSyncPacer()},
	} {
		if _, _, err := runHistoryDepthCommand(t, tossArgs, config); err == nil {
			t.Fatalf("missing %s accepted", name)
		}
	}
	var missing context.Context
	if err := Run(missing, "market-history-depth", tossArgs, Config{ReadTossSecret: failRead}, io.Discard); err == nil {
		t.Fatal("nil context accepted")
	}
}

func TestMarketHistoryDepthKeepsSecretsOutOfFailures(t *testing.T) {
	noNetwork := kiwoomRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("network used with an unusable secret")
		return nil, nil
	})
	leaky := func(context.Context) ([]byte, error) {
		return []byte(syntheticTossSecret), errors.New("security: " + syntheticTossSecret)
	}
	for _, tc := range []struct {
		name, provider, symbol, want string
		read                         func(context.Context) ([]byte, error)
	}{
		{"toss unavailable", "toss", "AAPL", "toss Keychain record is unavailable", leaky},
		{"kiwoom unavailable", "kiwoom-mock", "005930", "kiwoom mock Keychain record is unavailable", leaky},
		{"toss malformed", "toss", "AAPL", "toss invalid_credentials", func(context.Context) ([]byte, error) {
			return bytes.Replace(syntheticTossRecord(), []byte("toss-read.v1"), []byte("v0"), 1), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, raw, err := runHistoryDepthCommand(t, []string{"-provider", tc.provider, "-symbol", tc.symbol, "-interval", "1d"},
				Config{ReadSecret: tc.read, ReadTossSecret: tc.read, Transport: noNetwork, Now: mockSyncNow, Pacer: mockSyncPacer()})
			if err == nil || err.Error() != tc.want || raw != "" {
				t.Fatalf("error = %v, output %q", err, raw)
			}
		})
	}
}

func TestMarketHistoryDepthKeepsProviderFailuresOffStdout(t *testing.T) {
	failing := kiwoomRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		response := jsonResponse(`{"message":"` + syntheticTossSecret + `"}`)
		response.StatusCode = http.StatusInternalServerError
		return response, nil
	})
	for name, config := range map[string]Config{
		"toss":        {ReadTossSecret: func(context.Context) ([]byte, error) { return syntheticTossRecord(), nil }, Transport: failing, Now: mockSyncNow, Pacer: mockSyncPacer()},
		"kiwoom-mock": {ReadSecret: func(context.Context) ([]byte, error) { return mockSyncSecret("9876543210"), nil }, Transport: failing, Now: mockSyncNow, Pacer: mockSyncPacer()},
	} {
		t.Run(name, func(t *testing.T) {
			_, raw, err := runHistoryDepthCommand(t, []string{"-provider", name, "-symbol", "005930", "-interval", "1d"}, config)
			if err == nil || raw != "" || strings.Contains(err.Error(), syntheticTossSecret) || strings.Contains(err.Error(), "9876543210") {
				t.Fatalf("error = %v, output %q", err, raw)
			}
		})
	}
}

func TestMarketHistoryDepthRejectsABackwardClock(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	clock := time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC)
	_, raw, err := runHistoryDepthCommand(t, []string{"-provider", "toss", "-symbol", "005930", "-interval", "1d"}, Config{
		ReadTossSecret: func(context.Context) ([]byte, error) { return syntheticTossRecord(), nil },
		Transport:      tossDailyHistory(t, time.Date(2001, 6, 12, 0, 0, 0, 0, kst), time.Date(2026, 3, 25, 0, 0, 0, 0, kst)),
		Now:            func() time.Time { clock = clock.Add(-time.Millisecond); return clock },
		Pacer:          mockSyncPacer(),
	})
	if err == nil || !strings.Contains(err.Error(), "clock moved backwards") || raw != "" {
		t.Fatalf("error = %v, output %q", err, raw)
	}
}
