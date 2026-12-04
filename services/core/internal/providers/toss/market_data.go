package toss

import (
	"context"
	"net/url"
	market "omni-folio/services/core/internal/modules/marketdata/contracts"
	"regexp"
	"slices"
	"strconv"
	"time"
)

const (
	tossCandlesPath    = "/api/v1/candles"
	tossCandlePageSize = 200
	// shortcut: no rate-limit pacing or 429 retry yet; 8 pages covers the
	// 500-bar cap at the documented page size. Add pacing before scheduling.
	tossMaxCandlePages = 8
	maxMarketDataRows  = 500
)

var (
	tossMarketLocation  = time.FixedZone("Asia/Seoul", 9*60*60)
	tossKRXStockPattern = regexp.MustCompile(`^[0-9]{6}$`)
)

type tossCandle struct {
	Timestamp string `json:"timestamp"`
	Open      string `json:"openPrice"`
	High      string `json:"highPrice"`
	Low       string `json:"lowPrice"`
	Close     string `json:"closePrice"`
	Volume    string `json:"volume"`
	Currency  string `json:"currency"`
}

type tossCandlePage struct {
	Candles    []tossCandle `json:"candles"`
	NextBefore *string      `json:"nextBefore"`
}

// Candles reads newest-first pages of adjusted candles for a KRX-listed code and
// returns at most the newest 500 bars in ascending order. Venue XKRX names the
// listing; whether Toss aggregates KRX-only or KRX+NXT trades is undocumented.
// Bar.At keeps the provider label in UTC: a 1m bar is labelled by its end time
// and a 1d bar by local midnight.
func (c *Client) Candles(ctx context.Context, symbol, interval string) (*market.MarketDataSeries, error) {
	if c == nil {
		return nil, &TossError{Kind: "invalid_config"}
	}
	if !tossKRXStockPattern.MatchString(symbol) {
		return nil, &TossError{Kind: "invalid_symbol", Operation: "candles"}
	}
	if interval != "1d" && interval != "1m" {
		return nil, &TossError{Kind: "unsupported_interval", Operation: "candles"}
	}
	bars := make(map[int64]market.MarketDataBar)
	var before *time.Time
	beforeRaw := ""
	for page := 0; ; page++ {
		if page == tossMaxCandlePages {
			return nil, &TossError{Kind: "too_many_pages", Operation: "candles"}
		}
		query := url.Values{"symbol": {symbol}, "interval": {interval}, "count": {strconv.Itoa(tossCandlePageSize)}, "adjusted": {"true"}}
		if before != nil {
			// The documented cursor contract is to send nextBefore back unchanged.
			query.Set("before", beforeRaw)
		}
		var result tossCandlePage
		if err := c.get(ctx, "candles", tossCandlesPath, query, nil, &result); err != nil {
			return nil, err
		}
		if result.Candles == nil {
			return nil, &TossError{Kind: "invalid_response", Operation: "candles"}
		}
		// The cursor is inclusive, so a bar already seen at the cursor must open
		// this page; otherwise bars between the pages may be missing.
		overlap := false
		if before != nil {
			_, overlap = bars[before.Unix()]
		}
		if overlap && len(result.Candles) == 0 {
			return nil, &TossError{Kind: "invalid_pagination", Operation: "candles"}
		}
		var oldest time.Time
		for index, row := range result.Candles {
			at, bar, ok := tossNormalizeCandle(row, interval)
			if !ok {
				return nil, &TossError{Kind: "invalid_candle", Operation: "candles"}
			}
			if index > 0 && !at.Before(oldest) || before != nil && at.After(*before) {
				return nil, &TossError{Kind: "invalid_candle_order", Operation: "candles"}
			}
			if index == 0 && overlap && !at.Equal(*before) {
				return nil, &TossError{Kind: "invalid_pagination", Operation: "candles"}
			}
			oldest = at
			if existing, duplicate := bars[at.Unix()]; duplicate {
				if existing != bar {
					return nil, &TossError{Kind: "conflicting_candle", Operation: "candles"}
				}
				continue
			}
			bars[at.Unix()] = bar
		}
		if result.NextBefore == nil {
			break
		}
		next, ok := tossTimestamp(*result.NextBefore)
		// The cursor is inclusive, so it must not pass the page's oldest bar and
		// must move strictly backwards or the walk would never end.
		if !ok || len(result.Candles) == 0 || next.After(oldest) || before != nil && !next.Before(*before) {
			return nil, &TossError{Kind: "invalid_pagination", Operation: "candles"}
		}
		if len(bars) >= maxMarketDataRows {
			break
		}
		before, beforeRaw = &next, *result.NextBefore
	}
	if len(bars) == 0 {
		return nil, market.ErrMarketDataNotFound
	}
	keys := make([]int64, 0, len(bars))
	for key := range bars {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	keys = keys[max(0, len(keys)-maxMarketDataRows):]
	series := make([]market.MarketDataBar, len(keys))
	for index, key := range keys {
		series[index] = bars[key]
	}
	return &market.MarketDataSeries{
		Symbol: symbol, Venue: "XKRX", Timezone: "Asia/Seoul", Interval: interval,
		PriceAdjustment: "provider_adjusted", Bars: series,
	}, nil
}

func tossNormalizeCandle(row tossCandle, interval string) (time.Time, market.MarketDataBar, bool) {
	at, ok := tossTimestamp(row.Timestamp)
	local := at.In(tossMarketLocation)
	if !ok || row.Currency != "KRW" || local.Second() != 0 || interval == "1d" && (local.Hour() != 0 || local.Minute() != 0) {
		return time.Time{}, market.MarketDataBar{}, false
	}
	open, openText, openOK := tossDecimal(row.Open)
	high, highText, highOK := tossDecimal(row.High)
	low, lowText, lowOK := tossDecimal(row.Low)
	closeValue, closeText, closeOK := tossDecimal(row.Close)
	volume, volumeText, volumeOK := tossDecimal(row.Volume)
	if !openOK || !highOK || !lowOK || !closeOK || !volumeOK ||
		open.Sign() <= 0 || high.Sign() <= 0 || low.Sign() <= 0 || closeValue.Sign() <= 0 || volume.Sign() < 0 ||
		low.Cmp(open) > 0 || low.Cmp(closeValue) > 0 || open.Cmp(high) > 0 || closeValue.Cmp(high) > 0 {
		return time.Time{}, market.MarketDataBar{}, false
	}
	return at, market.MarketDataBar{
		At: at.UTC().Format(time.RFC3339), Open: openText, High: highText, Low: lowText, Close: closeText, Volume: volumeText,
	}, true
}

// tossTimestamp requires an explicit offset and whole seconds; Go's RFC3339
// parser otherwise accepts fractional seconds.
func tossTimestamp(raw string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil || at.Nanosecond() != 0 {
		return time.Time{}, false
	}
	return at, true
}
