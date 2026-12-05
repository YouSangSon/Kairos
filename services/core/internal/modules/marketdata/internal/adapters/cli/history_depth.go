package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"time"

	adapter "omni-folio/services/core/internal/modules/marketdata/internal/adapters/provider"
	sdk "omni-folio/services/core/internal/providers/kiwoom"
	"omni-folio/services/core/internal/providers/toss"
)

type historyDepthEnd struct {
	ProviderTime string `json:"provider_time"`
	At           string `json:"at"`
}

type historyDepthReport struct {
	SchemaVersion  string          `json:"schema_version"`
	Provider       string          `json:"provider"`
	Environment    string          `json:"environment"`
	Symbol         string          `json:"symbol"`
	Interval       string          `json:"interval"`
	AtBasis        string          `json:"at_basis"`
	Newest         historyDepthEnd `json:"newest"`
	Oldest         historyDepthEnd `json:"oldest"`
	OldestAtFloor  bool            `json:"oldest_at_search_floor"`
	SearchFloor    string          `json:"search_floor"`
	Requests       int             `json:"requests"`
	FetchStartedAt string          `json:"fetch_started_at"`
	FetchedAt      string          `json:"fetched_at"`
}

// runHistoryDepth asks one provider how far back its bars go. It only reads
// market data and prints the observation; nothing is stored.
func runHistoryDepth(ctx context.Context, args []string, out io.Writer, config Config) error {
	if ctx == nil {
		return errors.New("market history depth context is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	fs := flag.NewFlagSet("market-history-depth", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "toss or kiwoom-mock")
	symbol := fs.String("symbol", "", "provider symbol")
	interval := fs.String("interval", "", "1d or 1m")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *interval != "1d" && *interval != "1m" {
		return errors.New("market-history-depth requires -provider toss|kiwoom-mock, -symbol and -interval 1d|1m")
	}
	var depth adapter.HistoryDepth
	var err error
	switch *provider {
	case "toss":
		if err := toss.ValidateCandleHistoryRequest(*symbol, *interval); err != nil {
			return err
		}
		if config.Pacer == nil {
			return errors.New("market history depth pacing is unavailable")
		}
		depth, err = adapter.TossHistoryDepth(ctx, *symbol, *interval, adapter.TossConfig{ReadSecret: config.ReadTossSecret, Transport: config.Transport, Now: config.Now, Pace: config.Pacer.Wait})
	case "kiwoom-mock":
		if err := sdk.ValidateMockCandleRequest(*symbol, *interval); err != nil {
			return err
		}
		depth, err = adapter.KiwoomMockHistoryDepth(ctx, *symbol, *interval, adapter.Config{ReadSecret: config.ReadSecret, Transport: config.Transport, Now: config.Now, Pacer: config.Pacer})
	default:
		return errors.New("market-history-depth requires -provider toss|kiwoom-mock, -symbol and -interval 1d|1m")
	}
	if err != nil {
		return err
	}
	if depth.FetchedAt.Round(0).Before(depth.FetchStartedAt.Round(0)) {
		return errors.New("market history depth clock moved backwards")
	}
	end := func(value adapter.HistoryEnd) historyDepthEnd {
		return historyDepthEnd{ProviderTime: value.ProviderTime, At: value.At.Format(time.RFC3339)}
	}
	return json.NewEncoder(out).Encode(historyDepthReport{
		SchemaVersion: "market-history-depth.v1", Provider: depth.Provider, Environment: depth.Environment, Symbol: depth.Symbol,
		Interval: depth.Interval, AtBasis: depth.AtBasis, Newest: end(depth.Newest), Oldest: end(depth.Oldest),
		OldestAtFloor: depth.OldestAtFloor, SearchFloor: depth.SearchFloor.Format(time.RFC3339), Requests: depth.Requests,
		FetchStartedAt: depth.FetchStartedAt.Format(time.RFC3339Nano), FetchedAt: depth.FetchedAt.Format(time.RFC3339Nano),
	})
}
