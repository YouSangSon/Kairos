package kiwoom

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// historyBars lists provider labels newest first. Daily bars fall on every day
// from first to last; minute bars add perDay labels from 09:01 on each day.
type historyBars struct {
	first, last    time.Time
	perDay         int
	pageSize       int
	bases          []string
	ignoreBase     bool
	noContinuation bool
	falseEmpty     func(base time.Time) bool
}

func (h *historyBars) page(t *testing.T, request *http.Request) (*http.Response, error) {
	var body MockCandleRequestBody
	decodeKiwoomRequest(t, request, &body)
	minute := h.perDay > 0
	wantAPI, wantTick := "ka10081", ""
	if minute {
		wantAPI, wantTick = "ka10080", "1"
	}
	if request.Header.Get("api-id") != wantAPI || body.StockCode != "005930" || body.Adjustment != "1" || body.TickScope != wantTick {
		t.Fatalf("unexpected history request %s %+v", request.Header.Get("api-id"), body)
	}
	assertNoKiwoomCursor(t, request)
	h.bases = append(h.bases, body.BaseDate)
	base, err := time.ParseInLocation("20060102", body.BaseDate, kiwoomMarketLocation)
	if err != nil {
		t.Fatalf("base_dt %q", body.BaseDate)
	}
	if h.ignoreBase {
		base = h.last
	}
	if h.falseEmpty != nil && h.falseEmpty(base) {
		base = h.first.AddDate(0, 0, -1)
	}
	var rows []string
	for day := h.last; !day.Before(h.first) && len(rows) <= h.pageSize; day = day.AddDate(0, 0, -1) {
		if day.After(base) {
			continue
		}
		if !minute {
			rows = append(rows, strings.Replace(captureDailyRow, "20260824", day.Format("20060102"), 1))
			continue
		}
		for n := h.perDay; n >= 1; n-- {
			label := day.Add(9*time.Hour + time.Duration(n)*time.Minute).Format("20060102150405")
			rows = append(rows, `{"cntr_tm":"`+label+`","cur_prc":"1250","open_pric":"1200","high_pric":"1300","low_pric":"1150","trde_qty":"10"}`)
		}
	}
	header := map[string]string{"api-id": wantAPI}
	if len(rows) > h.pageSize {
		rows = rows[:h.pageSize]
		if !h.noContinuation {
			header["cont-yn"], header["next-key"] = "Y", "next"
		}
	}
	field := "stk_dt_pole_chart_qry"
	if minute {
		field = "stk_min_pole_chart_qry"
	}
	return kiwoomResponse(http.StatusOK, header, fmt.Sprintf(`{"stk_cd":"005930","%s":[%s],"return_code":0}`, field, strings.Join(rows, ","))), nil
}

func kstDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, kiwoomMarketLocation)
}

func historyDepth(t *testing.T, bars *historyBars, interval string) (MockCandleHistoryDepth, error) {
	t.Helper()
	client := newMockCandlePageClient(t, mockSyncNow, func(request *http.Request) (*http.Response, error) { return bars.page(t, request) })
	return client.HistoryDepth(context.Background(), "005930", interval)
}

func TestMockCandleHistoryDepthFindsTheOldestDailyBar(t *testing.T) {
	bars := &historyBars{first: kstDay(1985, 1, 4), last: kstDay(2030, 1, 1), pageSize: 600}
	depth, err := historyDepth(t, bars, "1d")
	if err != nil {
		t.Fatal(err)
	}
	if depth.APIID != "ka10081" || depth.Oldest.ProviderTime != "19850104" || !depth.Oldest.At.Equal(bars.first) || depth.Oldest.At.Location() != time.UTC ||
		depth.Newest.ProviderTime != "20300101" || depth.OldestAtFloor || depth.Requests != len(bars.bases) || depth.Requests > 20 {
		t.Fatalf("depth = %+v after %d requests", depth, len(bars.bases))
	}
	if bars.bases[0] != "20300101" || bars.bases[1] != "19700101" {
		t.Fatalf("first base dates = %v", bars.bases[:2])
	}
}

func TestMockCandleHistoryDepthFindsTheOldestMinuteBar(t *testing.T) {
	bars := &historyBars{first: kstDay(2029, 3, 2), last: kstDay(2030, 1, 1), perDay: 3, pageSize: 900}
	depth, err := historyDepth(t, bars, "1m")
	if err != nil {
		t.Fatal(err)
	}
	if depth.APIID != "ka10080" || depth.Oldest.ProviderTime != "20290302090100" || depth.Newest.ProviderTime != "20300101090300" || depth.OldestAtFloor {
		t.Fatalf("depth = %+v", depth)
	}
}

func TestMockCandleHistoryDepthDoesNotTrustAMissingContinuation(t *testing.T) {
	for name, bars := range map[string]*historyBars{
		"short history":     {first: kstDay(2029, 12, 1), last: kstDay(2030, 1, 1), pageSize: 600},
		"header never sent": {first: kstDay(1985, 1, 4), last: kstDay(2030, 1, 1), pageSize: 600, noContinuation: true},
	} {
		t.Run(name, func(t *testing.T) {
			depth, err := historyDepth(t, bars, "1d")
			if err != nil || depth.Oldest.ProviderTime != bars.first.Format("20060102") || depth.Requests > 20 {
				t.Fatalf("depth = %+v, %v", depth, err)
			}
		})
	}
}

func TestMockCandleHistoryDepthRejectsAFalseEmptyDay(t *testing.T) {
	answered := false
	bars := &historyBars{first: kstDay(1985, 1, 4), last: kstDay(2030, 1, 1), pageSize: 600,
		// One base date between 1990 and 2013 wrongly answers with no bars.
		falseEmpty: func(base time.Time) bool {
			if answered || base.Before(kstDay(1990, 1, 1)) || !base.Before(kstDay(2013, 1, 1)) {
				return false
			}
			answered = true
			return true
		}}
	_, err := historyDepth(t, bars, "1d")
	if !answered {
		t.Fatal("scenario never sent the false empty answer")
	}
	assertKiwoomHistoryKind(t, err, "inconsistent_history")
}

func TestMockCandleHistoryDepthStartsFromTheSeoulDate(t *testing.T) {
	bars := &historyBars{first: kstDay(2029, 12, 1), last: kstDay(2030, 1, 1), pageSize: 600}
	// 20:00 UTC on 31 December is already 1 January in Seoul.
	now := func() time.Time { return time.Date(2029, 12, 31, 20, 0, 0, 0, time.UTC) }
	client := newMockCandlePageClient(t, now, func(request *http.Request) (*http.Response, error) { return bars.page(t, request) })
	if _, err := client.HistoryDepth(context.Background(), "005930", "1d"); err != nil || bars.bases[0] != "20300101" {
		t.Fatalf("first base %v, %v", bars.bases, err)
	}
}

func TestMockCandleHistoryDepthLeavesHistoryBeforeTheFloorUnknown(t *testing.T) {
	bars := &historyBars{first: kstDay(1960, 1, 4), last: kstDay(2030, 1, 1), pageSize: 600}
	depth, err := historyDepth(t, bars, "1d")
	if err != nil || !depth.OldestAtFloor || depth.Requests != 2 || depth.Oldest.At.After(MockCandleHistoryFloor) {
		t.Fatalf("depth = %+v, %v", depth, err)
	}
}

func TestMockCandleHistoryDepthRejectsUnusableAnswers(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		_, err := historyDepth(t, &historyBars{first: kstDay(2031, 1, 1), last: kstDay(2030, 1, 1), pageSize: 600}, "1d")
		if !errors.Is(err, errMarketDataNotFound) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("base date ignored", func(t *testing.T) {
		_, err := historyDepth(t, &historyBars{first: kstDay(1985, 1, 4), last: kstDay(2030, 1, 1), pageSize: 600, ignoreBase: true}, "1d")
		assertKiwoomHistoryKind(t, err, "base_date_ignored")
	})
	t.Run("one day overflows a page", func(t *testing.T) {
		_, err := historyDepth(t, &historyBars{first: kstDay(2030, 1, 1), last: kstDay(2030, 1, 1), perDay: 5, pageSize: 3}, "1m")
		assertKiwoomHistoryKind(t, err, "pagination_limit")
	})
	for name, body := range map[string]string{
		"rows out of order":    candleDailyBody(strings.Replace(captureDailyRow, "20260824", "20291231", 1) + "," + strings.Replace(captureDailyRow, "20260824", "20300101", 1)),
		"another symbol":       strings.Replace(candleDailyBody(captureDailyRow), `"005930"`, `"000660"`, 1),
		"malformed price":      candleDailyBody(strings.Replace(captureDailyRow, `"1300"`, `"abc"`, 1)),
		"empty continued page": candleDailyBody(""),
		"row after base date":  candleDailyBody(strings.Replace(captureDailyRow, "20260824", "20300102", 1)),
		"provider rejection":   strings.Replace(candleDailyBody(captureDailyRow), `"return_code":0`, `"return_code":1`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			client := newMockCandlePageClient(t, mockSyncNow, func(*http.Request) (*http.Response, error) {
				header := map[string]string{"api-id": "ka10081"}
				if name == "empty continued page" {
					header["cont-yn"], header["next-key"] = "Y", "next"
				}
				return kiwoomResponse(http.StatusOK, header, body), nil
			})
			_, err := client.HistoryDepth(context.Background(), "005930", "1d")
			want := map[string]string{"rows out of order": "invalid_candle_order", "another symbol": "symbol_mismatch", "malformed price": "invalid_candle", "empty continued page": "invalid_pagination", "row after base date": "base_date_ignored", "provider rejection": "provider_rejected"}[name]
			assertKiwoomHistoryKind(t, err, want)
		})
	}
}

func TestMockCandleHistoryDepthRejectsTheDayAfterTheBaseDate(t *testing.T) {
	client := newMockCandlePageClient(t, mockSyncNow, func(request *http.Request) (*http.Response, error) {
		var body MockCandleRequestBody
		decodeKiwoomRequest(t, request, &body)
		base, err := time.ParseInLocation("20060102", body.BaseDate, kiwoomMarketLocation)
		if err != nil {
			t.Fatalf("base_dt %q", body.BaseDate)
		}
		row := strings.Replace(captureDailyRow, "20260824", base.AddDate(0, 0, 1).Format("20060102"), 1)
		return kiwoomResponse(http.StatusOK, map[string]string{"api-id": "ka10081"}, candleDailyBody(row)), nil
	})
	_, err := client.HistoryDepth(context.Background(), "005930", "1d")
	assertKiwoomHistoryKind(t, err, "base_date_ignored")
}

func TestMockCandleHistoryDepthChecksInputsBeforeNetwork(t *testing.T) {
	client := newMockCandlePageClient(t, mockSyncNow, func(request *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s", request.URL)
		return nil, nil
	})
	for _, input := range [][2]string{{"5930", "1d"}, {"005930", "2m"}} {
		if _, err := client.HistoryDepth(context.Background(), input[0], input[1]); err == nil {
			t.Fatalf("accepted %v", input)
		}
	}
	client.Close()
	if _, err := client.HistoryDepth(context.Background(), "005930", "1d"); err == nil {
		t.Fatal("closed client probed history")
	}
}

func assertKiwoomHistoryKind(t *testing.T, err error, kind string) {
	t.Helper()
	var kiwoomErr *KiwoomError
	if !errors.As(err, &kiwoomErr) || kiwoomErr.Kind != kind {
		t.Fatalf("error = %v, want kind %s", err, kind)
	}
}

func TestMockReadPacerWaitSpacesCallbacksOneSecondApart(t *testing.T) {
	clock := mockSyncNow()
	var waits []time.Duration
	pacer := NewMockReadPacer(func() time.Time { return clock }, func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		clock = clock.Add(delay)
		return ctx.Err()
	})
	for range 3 {
		if err := pacer.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(300 * time.Millisecond)
	}
	if len(waits) != 2 || waits[0] != 700*time.Millisecond || waits[1] != 700*time.Millisecond {
		t.Fatalf("waits = %v", waits)
	}
	// A cancelled caller must not queue behind the slot another caller holds.
	pacer.gate <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- pacer.Wait(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled wait queued behind a held slot")
	}
	<-pacer.gate
	var missing *MockReadPacer
	if err := missing.Wait(context.Background()); err == nil {
		t.Fatal("nil pacer waited")
	}
}
