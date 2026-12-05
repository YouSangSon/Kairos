package kiwoom

import (
	"context"
	"errors"
	"time"
)

// MockCandleHistoryFloor is the earliest base date the depth search asks about.
var MockCandleHistoryFloor = time.Date(1970, 1, 1, 0, 0, 0, 0, kiwoomMarketLocation)

// MockCandleHistoryEnd is one boundary bar with Kiwoom's raw time label and the
// same instant in UTC under the Asia/Seoul assumption the client already uses.
type MockCandleHistoryEnd struct {
	ProviderTime string
	At           time.Time
}

// MockCandleHistoryDepth reports the newest and oldest bars the mock server
// returns. When OldestAtFloor is set a bar exists on or before the floor date,
// so the real first bar is Oldest or earlier and stays unknown.
type MockCandleHistoryDepth struct {
	APIID          string
	Newest, Oldest MockCandleHistoryEnd
	OldestAtFloor  bool
	Requests       int
}

type kiwoomHistoryPage struct {
	newest, oldest MockCandleHistoryEnd
	continued      bool
}

// HistoryDepth binary-searches base_dt by day. A first page for day D is
// non-empty exactly when the oldest bar is on or before D, and every row must
// be on or before D or the server ignored the base date. The search always
// ends on the first day with bars, after an empty answer for the day before,
// so it never trusts a missing continuation header alone. That day's first
// page must then hold every bar, all of them on that day.
func (c *MockCandles) HistoryDepth(ctx context.Context, symbol, interval string) (MockCandleHistoryDepth, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		return MockCandleHistoryDepth{}, errors.New("Kiwoom mock candle capture is closed")
	}
	if err := ValidateMockCandleRequest(symbol, interval); err != nil {
		return MockCandleHistoryDepth{}, err
	}
	client := c.client
	apiID, _, minute := kiwoomCandleRequest(symbol, interval, "")
	depth := MockCandleHistoryDepth{APIID: apiID}
	probe := func(day time.Time) (*kiwoomHistoryPage, error) {
		_, body, _ := kiwoomCandleRequest(symbol, interval, day.Format("20060102"))
		depth.Requests++
		page, err := client.readPage(ctx, apiID, body, "", "")
		if err != nil {
			return nil, err
		}
		var response kiwoomCandleResponse
		if err := kiwoomDecode(page.body, &response); err != nil {
			return nil, &KiwoomError{Kind: "invalid_response", APIID: apiID}
		}
		if err := kiwoomCheckResult(apiID, response.kiwoomResult); err != nil {
			return nil, err
		}
		if responseSymbol, ok := kiwoomStockCode(response.StockCode); !ok || responseSymbol != symbol {
			return nil, &KiwoomError{Kind: "symbol_mismatch", APIID: apiID}
		}
		rows := response.DailyBars
		if minute {
			rows = response.MinuteBars
		}
		if len(rows) == 0 {
			if page.continued {
				return nil, &KiwoomError{Kind: "invalid_pagination", APIID: apiID}
			}
			return nil, nil
		}
		result := &kiwoomHistoryPage{continued: page.continued}
		endOfDay := day.AddDate(0, 0, 1)
		var previous time.Time
		for index, row := range rows {
			_, at, ok := kiwoomNormalizeCandle(row, minute)
			if !ok {
				return nil, &KiwoomError{Kind: "invalid_candle", APIID: apiID}
			}
			if !at.Before(endOfDay) {
				return nil, &KiwoomError{Kind: "base_date_ignored", APIID: apiID}
			}
			if index > 0 && !at.Before(previous) {
				return nil, &KiwoomError{Kind: "invalid_candle_order", APIID: apiID}
			}
			previous = at
			raw := row.Date
			if minute {
				raw = row.ExecutedAt
			}
			end := MockCandleHistoryEnd{ProviderTime: raw, At: at.UTC()}
			if index == 0 {
				result.newest = end
			}
			result.oldest = end
		}
		return result, nil
	}

	now := client.now().In(kiwoomMarketLocation)
	high := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, kiwoomMarketLocation)
	page, err := probe(high)
	if err != nil {
		return MockCandleHistoryDepth{}, err
	}
	if page == nil {
		return MockCandleHistoryDepth{}, errMarketDataNotFound
	}
	depth.Newest = page.newest
	low := MockCandleHistoryFloor
	if floor, err := probe(low); err != nil {
		return MockCandleHistoryDepth{}, err
	} else if floor != nil {
		depth.Oldest, depth.OldestAtFloor = floor.oldest, true
		return depth, nil
	}
	// Invariant: no bar on or before the low day; page is the first page for high.
	for days := int(high.Sub(low).Hours() / 24); days > 1; days = int(high.Sub(low).Hours() / 24) {
		mid := low.AddDate(0, 0, days/2)
		next, err := probe(mid)
		if err != nil {
			return MockCandleHistoryDepth{}, err
		}
		if next == nil {
			low = mid
			continue
		}
		high, page = mid, next
	}
	// Every bar on or before high falls on high itself, so an earlier row means
	// an empty answer below high was false, and a continued page means that
	// day alone overflowed one page.
	if page.oldest.At.Before(high) {
		return MockCandleHistoryDepth{}, &KiwoomError{Kind: "inconsistent_history", APIID: apiID}
	}
	if page.continued {
		return MockCandleHistoryDepth{}, &KiwoomError{Kind: "pagination_limit", APIID: apiID}
	}
	depth.Oldest = page.oldest
	return depth, nil
}
