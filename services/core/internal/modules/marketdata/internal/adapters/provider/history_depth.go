package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	sdk "omni-folio/services/core/internal/providers/kiwoom"
	"omni-folio/services/core/internal/providers/toss"
)

// HistoryEnd is a boundary bar: the provider's raw label and its UTC instant.
type HistoryEnd struct {
	ProviderTime string
	At           time.Time
}

// HistoryDepth is what one depth probe observed. AtBasis says whether At came
// from an offset the provider sent or from the Asia/Seoul assumption.
type HistoryDepth struct {
	Provider, Environment, Symbol, Interval, AtBasis string
	Newest, Oldest                                   HistoryEnd
	OldestAtFloor                                    bool
	SearchFloor                                      time.Time
	Requests                                         int
	FetchStartedAt, FetchedAt                        time.Time
}

// TossConfig reaches Toss production market data. A nil ReadSecret reads the
// fixed Keychain item; Pace runs before every candle request.
type TossConfig struct {
	ReadSecret func(context.Context) ([]byte, error)
	Transport  http.RoundTripper
	Now        func() time.Time
	Pace       func(context.Context) error
}

var errHistoryDepth = errors.New("market history depth probe failed")

func TossHistoryDepth(ctx context.Context, symbol, interval string, config TossConfig) (HistoryDepth, error) {
	if config.Transport == nil || config.Now == nil || config.Pace == nil {
		return HistoryDepth{}, errHistoryDepth
	}
	readSecret := config.ReadSecret
	if readSecret == nil {
		readSecret = toss.ReadSecret
	}
	raw, err := readSecret(ctx)
	if err != nil {
		clear(raw)
		if ctx.Err() != nil {
			return HistoryDepth{}, ctx.Err()
		}
		return HistoryDepth{}, errors.New("toss Keychain record is unavailable")
	}
	credentials, err := toss.DecodeCredentials(raw)
	clear(raw)
	if err != nil {
		return HistoryDepth{}, err
	}
	defer clear(credentials.AliasKey)
	credentials.Transport, credentials.Now = config.Transport, config.Now
	client, err := toss.NewClient(credentials)
	if err != nil {
		return HistoryDepth{}, err
	}
	startedAt := config.Now().UTC()
	depth, err := client.CandleHistoryDepth(ctx, symbol, interval, config.Pace)
	if err != nil {
		if ctx.Err() != nil {
			return HistoryDepth{}, ctx.Err()
		}
		return HistoryDepth{}, err
	}
	return HistoryDepth{
		Provider: "toss", Environment: "production", Symbol: symbol, Interval: interval, AtBasis: "provider_offset",
		Newest: HistoryEnd{depth.Newest.ProviderTime, depth.Newest.At}, Oldest: HistoryEnd{depth.Oldest.ProviderTime, depth.Oldest.At},
		OldestAtFloor: depth.OldestAtFloor, SearchFloor: toss.CandleHistoryFloor, Requests: depth.Requests,
		FetchStartedAt: startedAt, FetchedAt: config.Now().UTC(),
	}, nil
}

func KiwoomMockHistoryDepth(ctx context.Context, symbol, interval string, config Config) (HistoryDepth, error) {
	readSecret := config.ReadSecret
	if readSecret == nil {
		readSecret = sdk.ReadMockSecret
	}
	raw, err := readSecret(ctx)
	if err != nil {
		clear(raw)
		if ctx.Err() != nil {
			return HistoryDepth{}, ctx.Err()
		}
		return HistoryDepth{}, errors.New("kiwoom mock Keychain record is unavailable")
	}
	credentials, aliasKey, err := sdk.DecodeMockCredentials(raw)
	clear(raw)
	if err != nil {
		return HistoryDepth{}, err
	}
	defer clear(aliasKey)
	client, err := sdk.NewMockCandles(sdk.MockCandlesConfig{AppKey: credentials.AppKey, SecretKey: credentials.SecretKey, AliasKey: aliasKey, Transport: config.Transport, Now: config.Now, Pacer: config.Pacer})
	if err != nil {
		return HistoryDepth{}, errHistoryDepth
	}
	defer client.Close()
	startedAt := config.Now().UTC()
	depth, err := client.HistoryDepth(ctx, symbol, interval)
	if err != nil {
		if ctx.Err() != nil {
			return HistoryDepth{}, ctx.Err()
		}
		return HistoryDepth{}, err
	}
	return HistoryDepth{
		Provider: "kiwoom", Environment: string(sdk.KiwoomMock), Symbol: symbol, Interval: interval, AtBasis: "assumed_asia_seoul",
		Newest: HistoryEnd{depth.Newest.ProviderTime, depth.Newest.At}, Oldest: HistoryEnd{depth.Oldest.ProviderTime, depth.Oldest.At},
		OldestAtFloor: depth.OldestAtFloor, SearchFloor: sdk.MockCandleHistoryFloor, Requests: depth.Requests,
		FetchStartedAt: startedAt, FetchedAt: config.Now().UTC(),
	}, nil
}
