package toss

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// historyServer serves one bar per step from first to last and answers with
// up to count bars, newest first, at or before the requested cursor.
type historyServer struct {
	t           *testing.T
	first, last time.Time
	step        time.Duration
	zone        *time.Location
	currency    string
	candles     int
	befores     []string
	respond     func(before time.Time, bar *time.Time) string
	falseEmpty  func(before time.Time) bool
}

func (s *historyServer) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Path == tossTokenPath {
		return tossResponse(http.StatusOK, nil, `{"access_token":"history-token","token_type":"Bearer","expires_in":86400}`), nil
	}
	query := request.URL.Query()
	count := map[string]int{"1": 1, "2": 2}[query.Get("count")]
	if request.URL.Path != tossCandlesPath || count == 0 || query.Get("adjusted") != "true" || query.Get("symbol") == "" {
		s.t.Fatalf("unexpected history request %s", request.URL)
	}
	s.candles++
	before := s.last
	if raw := query.Get("before"); raw != "" {
		s.befores = append(s.befores, raw)
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil || !strings.HasSuffix(raw, "+09:00") {
			s.t.Fatalf("before is not a KST RFC3339 instant: %q", raw)
		}
		before = parsed
	}
	var bar *time.Time
	if !before.Before(s.first) {
		at := s.last
		if before.Before(s.last) {
			at = s.first.Add(before.Sub(s.first) / s.step * s.step)
		}
		bar = &at
	}
	if s.respond != nil {
		return tossResponse(http.StatusOK, nil, s.respond(before, bar)), nil
	}
	var rows []string
	for at := bar; at != nil && len(rows) < count && !at.Before(s.first) && (s.falseEmpty == nil || !s.falseEmpty(before)); {
		rows = append(rows, historyCandle(at.In(s.zone).Format(time.RFC3339), s.currency))
		previous := at.Add(-s.step)
		at = &previous
	}
	return tossResponse(http.StatusOK, nil, `{"result":{"candles":[`+strings.Join(rows, ",")+`],"nextBefore":null}}`), nil
}

func historyCandle(timestamp, currency string) string {
	return `{"timestamp":"` + timestamp + `","openPrice":"1","highPrice":"1","lowPrice":"1","closePrice":"1","volume":"0","currency":"` + currency + `"}`
}

func historyClient(t *testing.T, server *historyServer) *Client {
	t.Helper()
	client, err := NewClient(Config{ClientID: syntheticClientID, ClientSecret: syntheticClientSecret, AliasKey: syntheticAliasKey, Transport: server,
		Now: func() time.Time { return time.Date(2026, 3, 25, 6, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestTossCandleHistoryDepthFindsTheOldestDailyBar(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	server := &historyServer{t: t, zone: kst, currency: "KRW", step: 24 * time.Hour,
		first: time.Date(2001, 6, 12, 0, 0, 0, 0, kst), last: time.Date(2026, 3, 25, 0, 0, 0, 0, kst)}
	paced := 0
	depth, err := historyClient(t, server).CandleHistoryDepth(context.Background(), "005930", "1d", func(context.Context) error { paced++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if depth.Oldest.ProviderTime != "2001-06-12T00:00:00+09:00" || !depth.Oldest.At.Equal(server.first) || depth.Oldest.At.Location() != time.UTC ||
		depth.Newest.ProviderTime != "2026-03-25T00:00:00+09:00" || depth.Oldest.Currency != "KRW" || depth.OldestAtFloor {
		t.Fatalf("depth = %+v", depth)
	}
	if depth.Requests != server.candles || paced != server.candles || depth.Requests > 40 || server.befores[0] != "1970-01-01T00:00:00+09:00" {
		t.Fatalf("requests=%d candles=%d paced=%d first before=%q", depth.Requests, server.candles, paced, server.befores[0])
	}
}

func TestTossCandleHistoryDepthFindsTheOldestUSMinuteBar(t *testing.T) {
	newYork := time.FixedZone("EST", -5*60*60)
	server := &historyServer{t: t, zone: newYork, currency: "USD", step: time.Minute,
		first: time.Date(2016, 1, 4, 9, 31, 0, 0, newYork), last: time.Date(2026, 3, 24, 16, 0, 0, 0, newYork)}
	depth, err := historyClient(t, server).CandleHistoryDepth(context.Background(), "BRK.B", "1m", func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if depth.Oldest.ProviderTime != "2016-01-04T09:31:00-05:00" || depth.Newest.ProviderTime != "2026-03-24T16:00:00-05:00" ||
		depth.Oldest.Currency != "USD" || depth.Symbol != "BRK.B" || depth.Interval != "1m" || depth.Requests > 40 {
		t.Fatalf("depth = %+v", depth)
	}
}

func TestTossCandleHistoryDepthLeavesHistoryBeforeTheFloorUnknown(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	server := &historyServer{t: t, zone: kst, currency: "KRW", step: 24 * time.Hour,
		first: time.Date(1965, 1, 4, 0, 0, 0, 0, kst), last: time.Date(2026, 3, 25, 0, 0, 0, 0, kst)}
	depth, err := historyClient(t, server).CandleHistoryDepth(context.Background(), "005930", "1d", func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !depth.OldestAtFloor || depth.Oldest.ProviderTime != "1970-01-01T00:00:00+09:00" || depth.Requests != 2 {
		t.Fatalf("depth = %+v", depth)
	}
}

func TestTossCandleHistoryDepthRejectsAFalseEmptyAnswer(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	first, last := time.Date(2001, 6, 12, 0, 0, 0, 0, kst), time.Date(2026, 3, 25, 0, 0, 0, 0, kst)
	gap := time.Date(2013, 1, 1, 0, 0, 0, 0, kst)
	answered := false
	server := &historyServer{t: t, zone: kst, currency: "KRW", step: 24 * time.Hour, first: first, last: last,
		// One cursor between 1998 and 2013 wrongly answers with no bars.
		falseEmpty: func(before time.Time) bool {
			if answered || before.Before(time.Date(1998, 1, 1, 0, 0, 0, 0, kst)) || !before.Before(gap) {
				return false
			}
			answered = true
			return true
		}}
	_, err := historyClient(t, server).CandleHistoryDepth(context.Background(), "005930", "1d", func(context.Context) error { return nil })
	if !answered {
		t.Fatal("scenario never sent the false empty answer")
	}
	assertTossErrorKind(t, err, "inconsistent_history")
}

func TestTossCandleHistoryDepthRejectsBadAnswers(t *testing.T) {
	kst := time.FixedZone("KST", 9*60*60)
	first, last := time.Date(2001, 6, 12, 0, 0, 0, 0, kst), time.Date(2026, 3, 25, 0, 0, 0, 0, kst)
	empty := `{"result":{"candles":[],"nextBefore":null}}`
	one := func(timestamp, currency string) string {
		return `{"result":{"candles":[` + historyCandle(timestamp, currency) + `],"nextBefore":null}}`
	}
	cases := []struct {
		name, kind string
		respond    func(before time.Time, bar *time.Time) string
	}{
		{"empty newest page", "not_found", func(time.Time, *time.Time) string { return empty }},
		{"null candles", "invalid_response", func(time.Time, *time.Time) string { return `{"result":{"candles":null,"nextBefore":null}}` }},
		{"two bars", "invalid_response", func(time.Time, *time.Time) string {
			return `{"result":{"candles":[` + historyCandle("2026-03-25T00:00:00+09:00", "KRW") + `,` + historyCandle("2026-03-24T00:00:00+09:00", "KRW") + `],"nextBefore":null}}`
		}},
		{"cursor ignored", "invalid_candle", func(time.Time, *time.Time) string { return one("2026-03-25T00:00:00+09:00", "KRW") }},
		{"fractional timestamp", "invalid_candle", func(time.Time, *time.Time) string { return one("2026-03-25T00:00:00.5+09:00", "KRW") }},
		{"missing offset", "invalid_candle", func(time.Time, *time.Time) string { return one("2026-03-25T00:00:00", "KRW") }},
		{"unknown currency", "invalid_candle", func(_ time.Time, bar *time.Time) string {
			if bar == nil {
				return empty
			}
			return one(bar.In(kst).Format(time.RFC3339), "EUR")
		}},
		{"currency changes", "invalid_candle", func(before time.Time, bar *time.Time) string {
			if bar == nil {
				return empty
			}
			currency := "KRW"
			if bar.Before(last) {
				currency = "USD"
			}
			return one(bar.In(kst).Format(time.RFC3339), currency)
		}},
		{"history reappears below an empty cursor", "inconsistent_history", func(before time.Time, bar *time.Time) string {
			// After an empty answer at ~1998, a later cursor returns a 1970 bar,
			// and a cursor at that bar keeps returning it.
			reappeared := time.Date(1970, 1, 2, 0, 0, 0, 0, kst)
			switch {
			case before.Equal(last):
				return one(bar.In(kst).Format(time.RFC3339), "KRW")
			case !before.Before(reappeared) && before.Before(time.Date(1990, 1, 1, 0, 0, 0, 0, kst)):
				return one(reappeared.Format(time.RFC3339), "KRW")
			case bar == nil:
				return empty
			}
			return one(reappeared.Format(time.RFC3339), "KRW")
		}},
		{"final page skips the oldest bar", "inconsistent_history", func(before time.Time, bar *time.Time) string {
			if bar == nil {
				return empty
			}
			if before.Equal(first) {
				return one(first.AddDate(0, 0, -1).Format(time.RFC3339), "KRW")
			}
			return one(bar.In(kst).Format(time.RFC3339), "KRW")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := &historyServer{t: t, zone: kst, currency: "KRW", step: 24 * time.Hour, first: first, last: last, respond: tc.respond}
			_, err := historyClient(t, server).CandleHistoryDepth(context.Background(), "005930", "1d", func(context.Context) error { return nil })
			assertTossErrorKind(t, err, tc.kind)
		})
	}
}

func TestTossCandleHistoryDepthChecksInputsBeforeNetwork(t *testing.T) {
	server := &historyServer{t: t}
	client := historyClient(t, server)
	pace := func(context.Context) error { return nil }
	for _, tc := range []struct{ symbol, interval, kind string }{
		{"", "1d", "invalid_symbol"}, {"AAPL/X", "1d", "invalid_symbol"}, {strings.Repeat("A", 21), "1d", "invalid_symbol"},
		{"AAPL", "5m", "unsupported_interval"},
	} {
		_, err := client.CandleHistoryDepth(context.Background(), tc.symbol, tc.interval, pace)
		assertTossErrorKind(t, err, tc.kind)
	}
	_, err := client.CandleHistoryDepth(context.Background(), "AAPL", "1d", nil)
	assertTossErrorKind(t, err, "invalid_config")
	var missing *Client
	_, err = missing.CandleHistoryDepth(context.Background(), "AAPL", "1d", pace)
	assertTossErrorKind(t, err, "invalid_config")

	stop := errors.New("pacer stopped")
	_, err = client.CandleHistoryDepth(context.Background(), "AAPL", "1d", func(context.Context) error { return stop })
	if !errors.Is(err, stop) || server.candles != 0 {
		t.Fatalf("pace error = %v after %d candle requests", err, server.candles)
	}
}
