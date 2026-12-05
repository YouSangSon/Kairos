package marketdata

import (
	"context"
	"io"
	"net/http"
	"omni-folio/services/core/internal/modules/marketdata/construction"
	adapter "omni-folio/services/core/internal/modules/marketdata/internal/adapters/cli"
	sdk "omni-folio/services/core/internal/providers/kiwoom"
	"time"
)

type CLIConfig struct {
	Resources             construction.CLIResources
	CanonicalInstrumentID func(string) string
	ReadSecret            func(context.Context) ([]byte, error)
	ReadTossSecret        func(context.Context) ([]byte, error)
	ReadKRXSecret         func(context.Context) ([]byte, error)
	Transport             http.RoundTripper
	Now                   func() time.Time
	Pacer                 *sdk.MockReadPacer
	Wait                  func(context.Context, time.Duration) error
}

func RunCLI(ctx context.Context, command string, args []string, config CLIConfig, out io.Writer) error {
	return adapter.Run(ctx, command, args, adapter.Config{Resources: config.Resources, CanonicalInstrumentID: config.CanonicalInstrumentID, ReadSecret: config.ReadSecret, ReadTossSecret: config.ReadTossSecret, ReadKRXSecret: config.ReadKRXSecret, Transport: config.Transport, Now: config.Now, Pacer: config.Pacer, Wait: config.Wait}, out)
}
