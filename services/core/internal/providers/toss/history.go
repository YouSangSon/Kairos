package toss

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// CandleHistoryFloor is the earliest instant the depth search asks about.
var CandleHistoryFloor = time.Date(1970, 1, 1, 0, 0, 0, 0, tossMarketLocation)

var tossSymbolPattern = regexp.MustCompile(`^[A-Za-z0-9.-]{1,20}$`)

// CandleHistoryEnd is one boundary bar as Toss labelled it. Only its time and
// currency are read; prices are not validated or kept.
type CandleHistoryEnd struct {
	ProviderTime string
	At           time.Time
	Currency     string
}

// CandleHistoryDepth reports the newest and oldest bars Toss serves. When
// OldestAtFloor is set a bar exists at or before CandleHistoryFloor, so the
// real first bar is Oldest or earlier and stays unknown.
type CandleHistoryDepth struct {
	Symbol, Interval string
	Newest, Oldest   CandleHistoryEnd
	OldestAtFloor    bool
	Requests         int
}

// ValidateCandleHistoryRequest checks the inputs CandleHistoryDepth accepts so
// callers can reject them before reading credentials.
func ValidateCandleHistoryRequest(symbol, interval string) error {
	if !tossSymbolPattern.MatchString(symbol) {
		return &TossError{Kind: "invalid_symbol", Operation: "candle_history"}
	}
	if interval != "1d" && interval != "1m" {
		return &TossError{Kind: "unsupported_interval", Operation: "candle_history"}
	}
	return nil
}

// CandleHistoryDepth finds the oldest bar by binary search on the inclusive
// before cursor: a one-bar page at T is non-empty exactly when the oldest bar is
// at or before T. Each answer at least halves the gap, so a 1970-9999 span ends
// within about 40 requests. A last two-bar page at the oldest bar must hold
// only that bar, which catches a false empty answer during the search. pace
// runs before every candle request.
func (c *Client) CandleHistoryDepth(ctx context.Context, symbol, interval string, pace func(context.Context) error) (CandleHistoryDepth, error) {
	if c == nil || pace == nil {
		return CandleHistoryDepth{}, &TossError{Kind: "invalid_config"}
	}
	if err := ValidateCandleHistoryRequest(symbol, interval); err != nil {
		return CandleHistoryDepth{}, err
	}
	depth := CandleHistoryDepth{Symbol: symbol, Interval: interval}
	probe := func(before *time.Time, count int) ([]CandleHistoryEnd, error) {
		if err := pace(ctx); err != nil {
			return nil, err
		}
		depth.Requests++
		query := url.Values{"symbol": {symbol}, "interval": {interval}, "count": {strconv.Itoa(count)}, "adjusted": {"true"}}
		if before != nil {
			query.Set("before", before.In(tossMarketLocation).Format(time.RFC3339))
		}
		var page tossCandlePage
		if err := c.get(ctx, "candle_history", tossCandlesPath, query, nil, &page); err != nil {
			return nil, err
		}
		if page.Candles == nil || len(page.Candles) > count {
			return nil, &TossError{Kind: "invalid_response", Operation: "candle_history"}
		}
		bars := make([]CandleHistoryEnd, 0, len(page.Candles))
		for _, row := range page.Candles {
			at, ok := tossTimestamp(row.Timestamp)
			if !ok || row.Currency != "KRW" && row.Currency != "USD" || before != nil && at.After(*before) ||
				depth.Newest.Currency != "" && row.Currency != depth.Newest.Currency {
				return nil, &TossError{Kind: "invalid_candle", Operation: "candle_history"}
			}
			bars = append(bars, CandleHistoryEnd{ProviderTime: row.Timestamp, At: at.UTC(), Currency: row.Currency})
		}
		return bars, nil
	}

	newest, err := probe(nil, 1)
	if err != nil {
		return CandleHistoryDepth{}, err
	}
	if len(newest) == 0 {
		return CandleHistoryDepth{}, &TossError{Kind: "not_found", Operation: "candle_history"}
	}
	depth.Newest, depth.Oldest = newest[0], newest[0]
	low := CandleHistoryFloor
	atFloor, err := probe(&low, 1)
	if err != nil {
		return CandleHistoryDepth{}, err
	}
	if len(atFloor) == 1 {
		depth.Oldest, depth.OldestAtFloor = atFloor[0], true
		return depth, nil
	}
	// Invariant: no bar at or before low, and depth.Oldest is a served bar.
	// Timestamps are whole seconds, so a one-second gap leaves no earlier bar.
	for depth.Oldest.At.Unix()-low.Unix() > 1 {
		mid := time.Unix(low.Unix()+(depth.Oldest.At.Unix()-low.Unix())/2, 0)
		bars, err := probe(&mid, 1)
		if err != nil {
			return CandleHistoryDepth{}, err
		}
		if len(bars) == 0 {
			low = mid
			continue
		}
		if !bars[0].At.After(low) {
			return CandleHistoryDepth{}, &TossError{Kind: "inconsistent_history", Operation: "candle_history"}
		}
		depth.Oldest = bars[0]
	}
	last, err := probe(&depth.Oldest.At, 2)
	if err != nil {
		return CandleHistoryDepth{}, err
	}
	if len(last) != 1 || !last[0].At.Equal(depth.Oldest.At) {
		return CandleHistoryDepth{}, &TossError{Kind: "inconsistent_history", Operation: "candle_history"}
	}
	return depth, nil
}
