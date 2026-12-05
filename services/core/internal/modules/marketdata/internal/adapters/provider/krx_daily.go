package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"omni-folio/services/core/internal/modules/marketdata/internal/application"
	"omni-folio/services/core/internal/providers/krx"
)

// krxRequestSpacing keeps request starts at least this far apart in-process.
const krxRequestSpacing = 200 * time.Millisecond

// KRXConfig reaches the KRX OPEN API. A nil ReadSecret reads the fixed
// Keychain item; Wait sleeps for the pacing delay or until ctx ends.
type KRXConfig struct {
	ReadSecret func(context.Context) ([]byte, error)
	Transport  http.RoundTripper
	Now        func() time.Time
	Wait       func(context.Context, time.Duration) error
}

type krxFailure struct{ err *krx.Error }

func (f krxFailure) Error() string       { return f.err.Error() }
func (f krxFailure) FailureKind() string { return f.err.Kind }

// KRXDaily reads the key once and returns a paced fetch for one goroutine.
func KRXDaily(ctx context.Context, config KRXConfig) (application.DailyFetch, error) {
	if config.Transport == nil || config.Now == nil || config.Wait == nil {
		return nil, errors.New("krx daily client is unavailable")
	}
	readSecret := config.ReadSecret
	if readSecret == nil {
		readSecret = krx.ReadSecret
	}
	raw, err := readSecret(ctx)
	if err != nil {
		clear(raw)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("krx Keychain record is unavailable")
	}
	credentials, err := krx.DecodeCredentials(raw)
	clear(raw)
	if err != nil {
		return nil, err
	}
	credentials.Transport, credentials.Now = config.Transport, config.Now
	client, err := krx.NewClient(credentials)
	if err != nil {
		return nil, err
	}
	var next time.Time
	return func(ctx context.Context, dataset, basDd string) (application.DailyObservation, error) {
		if delay := next.Sub(config.Now()); delay > 0 {
			if err := config.Wait(ctx, delay); err != nil {
				return application.DailyObservation{}, err
			}
		}
		next = config.Now().Add(krxRequestSpacing)
		daily, err := client.Daily(ctx, dataset, basDd)
		if err != nil {
			var classified *krx.Error
			if errors.As(err, &classified) {
				err = krxFailure{classified}
			}
			return application.DailyObservation{}, err
		}
		return application.DailyObservation{
			Dataset: dataset, BasDd: daily.BasDd, Host: daily.Host, Path: daily.Path, Body: daily.Body, Rows: daily.Rows,
			FetchStartedAt: daily.FetchStartedAt, FetchedAt: daily.FetchedAt,
		}, nil
	}, nil
}
