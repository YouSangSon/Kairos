package toss

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	market "omni-folio/services/core/internal/modules/marketdata/contracts"
)

func TestTossDailyCandlesPaginateNormalizeAndDeduplicate(t *testing.T) {
	script := &tossScript{t: t}
	script.steps = []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(request *http.Request) *http.Response {
			query := assertGet(t, request, tossCandlesPath, "token")
			want := url.Values{"symbol": {"005930"}, "interval": {"1d"}, "count": {"200"}, "adjusted": {"true"}}
			if !reflect.DeepEqual(query, want) {
				t.Fatalf("first query=%v want=%v", query, want)
			}
			return candlePage(`"2026-03-24T00:00:00+09:00"`,
				candleJSON("2026-03-25T00:00:00+09:00", "71600", "72300", "71500", "72000", "3521000"),
				candleJSON("2026-03-24T00:00:00+09:00", "71200", "71800", "71000", "71600", "2984000"))
		},
		func(request *http.Request) *http.Response {
			query := assertGet(t, request, tossCandlesPath, "token")
			if query.Get("before") != "2026-03-24T00:00:00+09:00" || !strings.Contains(request.URL.RawQuery, "%2B09") {
				t.Fatalf("second query=%s", request.URL.RawQuery)
			}
			return candlePage(`null`,
				candleJSON("2026-03-24T00:00:00+09:00", "71200", "71800", "71000", "71600", "2984000"),
				candleJSON("2026-03-23T00:00:00+09:00", "70800.00", "71200", "70500", "71000.0", "0"))
		},
	}
	series, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
	if err != nil {
		t.Fatal(err)
	}
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
	if series.Symbol != "005930" || series.Venue != "XKRX" || series.Timezone != "Asia/Seoul" || series.Interval != "1d" ||
		series.PriceAdjustment != "provider_adjusted" || series.InstrumentID != nil || series.Currency != nil {
		t.Fatalf("unexpected series metadata: %#v", series)
	}
	want := []market.MarketDataBar{
		{At: "2026-03-22T15:00:00Z", Open: "70800", High: "71200", Low: "70500", Close: "71000", Volume: "0"},
		{At: "2026-03-23T15:00:00Z", Open: "71200", High: "71800", Low: "71000", Close: "71600", Volume: "2984000"},
		{At: "2026-03-24T15:00:00Z", Open: "71600", High: "72300", Low: "71500", Close: "72000", Volume: "3521000"},
	}
	if !reflect.DeepEqual(series.Bars, want) {
		t.Fatalf("bars=%#v want=%#v", series.Bars, want)
	}
}

func TestTossMinuteCandlesKeepProviderEndTimeLabel(t *testing.T) {
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(request *http.Request) *http.Response {
			if query := assertGet(t, request, tossCandlesPath, "token"); query.Get("interval") != "1m" {
				t.Fatalf("query=%v", query)
			}
			return candlePage(`null`,
				candleJSON("2026-03-25T09:32:00+09:00", "72000", "72100", "71950", "72050", "15200"),
				candleJSON("2026-03-25T09:31:00+09:00", "71950", "72050", "71900", "72000", "18400"))
		},
	}}
	series, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1m")
	if err != nil {
		t.Fatal(err)
	}
	if series.Interval != "1m" || len(series.Bars) != 2 || series.Bars[0].At != "2026-03-25T00:31:00Z" || series.Bars[1].At != "2026-03-25T00:32:00Z" {
		t.Fatalf("series=%#v", series)
	}
}

func TestTossCandlesReturnNewest500(t *testing.T) {
	newest := time.Date(2026, 3, 25, 0, 0, 0, 0, tossMarketLocation)
	page := func(offset int) func(*http.Request) *http.Response {
		return func(request *http.Request) *http.Response {
			query := assertGet(t, request, tossCandlesPath, "token")
			start := newest.AddDate(0, 0, -offset)
			if offset == 0 && query.Has("before") || offset > 0 && query.Get("before") != start.Format(time.RFC3339) {
				t.Fatalf("offset=%d query=%v", offset, query)
			}
			rows := make([]string, 200)
			for index := range rows {
				rows[index] = candleJSON(start.AddDate(0, 0, -index).Format(time.RFC3339), "100", "100", "100", "100", "1")
			}
			return candlePage(`"`+start.AddDate(0, 0, -199).Format(time.RFC3339)+`"`, rows...)
		}
	}
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{tokenStep(t, "token", 86400), page(0), page(199), page(398)}}
	series, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
	if err != nil {
		t.Fatal(err)
	}
	if script.calls != 4 || len(series.Bars) != 500 {
		t.Fatalf("requests=%d bars=%d", script.calls, len(series.Bars))
	}
	if series.Bars[499].At != newest.UTC().Format(time.RFC3339) || series.Bars[0].At != newest.AddDate(0, 0, -499).UTC().Format(time.RFC3339) {
		t.Fatalf("range=%s..%s", series.Bars[0].At, series.Bars[499].At)
	}
}

func TestTossCandlesRejectMalformedPages(t *testing.T) {
	day := func(date string) string { return "2026-03-" + date + "T00:00:00+09:00" }
	row := func(date string) string { return candleJSON(day(date), "100", "110", "90", "105", "10") }
	single := func(body string) []string { return []string{body} }
	page := func(next string, rows ...string) string {
		return fmt.Sprintf(`{"result":{"candles":[%s],"nextBefore":%s}}`, strings.Join(rows, ","), next)
	}
	for _, test := range []struct {
		name  string
		pages []string
		kind  string
	}{
		{"ascending", single(page(`null`, row("24"), row("25"))), "invalid_candle_order"},
		{"duplicate inside page", single(page(`null`, row("25"), row("25"))), "invalid_candle_order"},
		{"non-midnight daily", single(page(`null`, candleJSON("2026-03-25T09:00:00+09:00", "100", "110", "90", "105", "10"))), "invalid_candle"},
		{"fractional second", single(page(`null`, candleJSON("2026-03-25T00:00:00.5+09:00", "100", "110", "90", "105", "10"))), "invalid_candle"},
		{"missing offset", single(page(`null`, candleJSON("2026-03-25T00:00:00", "100", "110", "90", "105", "10"))), "invalid_candle"},
		{"usd currency", single(page(`null`, strings.Replace(row("25"), `"KRW"`, `"USD"`, 1))), "invalid_candle"},
		{"non-zero second", single(page(`null`, candleJSON("2026-03-25T00:00:30+09:00", "100", "110", "90", "105", "10"))), "invalid_candle"},
		{"low above open", single(page(`null`, candleJSON(day("25"), "100", "110", "101", "105", "10"))), "invalid_candle"},
		{"low above close", single(page(`null`, candleJSON(day("25"), "100", "110", "95", "92", "10"))), "invalid_candle"},
		{"open above high", single(page(`null`, candleJSON(day("25"), "120", "110", "90", "105", "10"))), "invalid_candle"},
		{"close above high", single(page(`null`, candleJSON(day("25"), "100", "110", "90", "111", "10"))), "invalid_candle"},
		{"zero price", single(page(`null`, candleJSON(day("25"), "0", "110", "0", "105", "10"))), "invalid_candle"},
		{"negative volume", single(page(`null`, candleJSON(day("25"), "100", "110", "90", "105", "-1"))), "invalid_candle"},
		{"negative zero volume", single(page(`null`, candleJSON(day("25"), "100", "110", "90", "105", "-0"))), "invalid_candle"},
		{"comma decimal", single(page(`null`, candleJSON(day("25"), "1,000", "1,100", "900", "1050", "10"))), "invalid_candle"},
		{"plus decimal", single(page(`null`, candleJSON(day("25"), "+100", "110", "90", "105", "10"))), "invalid_candle"},
		{"exponent decimal", single(page(`null`, candleJSON(day("25"), "1e2", "110", "90", "105", "10"))), "invalid_candle"},
		{"too long decimal", single(page(`null`, candleJSON(day("25"), "100", "110", "90", "105", strings.Repeat("1", 31)))), "invalid_candle"},
		{"missing volume", single(page(`null`, strings.Replace(row("25"), `"volume":"10",`, ``, 1))), "invalid_candle"},
		{"json number", single(page(`null`, strings.Replace(row("25"), `"openPrice":"100"`, `"openPrice":100`, 1))), "invalid_response"},
		{"missing candles", single(`{"result":{"nextBefore":null}}`), "invalid_response"},
		{"missing result", single(`{}`), "invalid_response"},
		{"null result", single(`{"result":null}`), "invalid_response"},
		{"trailing json", single(page(`null`, row("25")) + `{}`), "invalid_response"},
		{"cursor after oldest", single(page(`"`+day("25")+`"`, row("25"), row("24"))), "invalid_pagination"},
		{"cursor without rows", single(page(`"` + day("24") + `"`)), "invalid_pagination"},
		{"malformed cursor", single(page(`"yesterday"`, row("25"), row("24"))), "invalid_pagination"},
		{"conflicting overlap", []string{
			page(`"`+day("24")+`"`, row("25"), row("24")),
			page(`null`, candleJSON(day("24"), "100", "111", "90", "105", "10"), row("23")),
		}, "conflicting_candle"},
		{"row newer than cursor", []string{
			page(`"`+day("24")+`"`, row("25"), row("24")),
			page(`null`, row("25"), row("23")),
		}, "invalid_candle_order"},
		{"skipped overlap", []string{
			page(`"`+day("24")+`"`, row("25"), row("24")),
			page(`null`, row("20"), row("19")),
		}, "invalid_pagination"},
		{"empty page after overlap", []string{
			page(`"`+day("24")+`"`, row("25"), row("24")),
			page(`null`),
		}, "invalid_pagination"},
		{"stuck cursor", []string{
			page(`"`+day("24")+`"`, row("25"), row("24")),
			page(`"`+day("24")+`"`, row("24")),
		}, "invalid_pagination"},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{tokenStep(t, "token", 86400)}}
			for _, body := range test.pages {
				script.steps = append(script.steps, func(*http.Request) *http.Response { return tossResponse(http.StatusOK, nil, body) })
			}
			_, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
			assertTossErrorKind(t, err, test.kind)
			if script.calls != len(script.steps) {
				t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
			}
		})
	}
}

func TestTossCandlesStopAfterPageLimit(t *testing.T) {
	newest := time.Date(2026, 3, 25, 0, 0, 0, 0, tossMarketLocation)
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{tokenStep(t, "token", 86400)}}
	for index := range tossMaxCandlePages {
		start := newest.AddDate(0, 0, -index)
		script.steps = append(script.steps, func(*http.Request) *http.Response {
			older := start.AddDate(0, 0, -1).Format(time.RFC3339)
			return candlePage(`"`+older+`"`,
				candleJSON(start.Format(time.RFC3339), "100", "100", "100", "100", "1"),
				candleJSON(older, "100", "100", "100", "100", "1"))
		})
	}
	_, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
	assertTossErrorKind(t, err, "too_many_pages")
	if script.calls != len(script.steps) {
		t.Fatalf("requests=%d want=%d", script.calls, len(script.steps))
	}
}

func TestTossCandlesEmptyFirstPageIsNotFound(t *testing.T) {
	script := &tossScript{t: t, steps: []func(*http.Request) *http.Response{
		tokenStep(t, "token", 86400),
		func(*http.Request) *http.Response { return candlePage(`null`) },
	}}
	_, err := newSyntheticClient(t, script).Candles(context.Background(), "005930", "1d")
	if !errors.Is(err, market.ErrMarketDataNotFound) {
		t.Fatalf("error=%v", err)
	}
}

func TestTossCandlesRejectUnsupportedRequestsBeforeNetwork(t *testing.T) {
	client := newSyntheticClient(t, &tossScript{t: t})
	for _, symbol := range []string{"AAPL", "00593", "0101N0", "005930 ", ""} {
		_, err := client.Candles(context.Background(), symbol, "1d")
		assertTossErrorKind(t, err, "invalid_symbol")
	}
	for _, interval := range []string{"5m", "1w", "1D", ""} {
		_, err := client.Candles(context.Background(), "005930", interval)
		assertTossErrorKind(t, err, "unsupported_interval")
	}
}

func candleJSON(timestamp, open, high, low, close, volume string) string {
	return fmt.Sprintf(`{"timestamp":%q,"openPrice":%q,"highPrice":%q,"lowPrice":%q,"closePrice":%q,"volume":%q,"currency":"KRW"}`,
		timestamp, open, high, low, close, volume)
}

func candlePage(nextBefore string, rows ...string) *http.Response {
	return tossResponse(http.StatusOK, nil, `{"result":{"candles":[`+strings.Join(rows, ",")+`],"nextBefore":`+nextBefore+`}}`)
}
