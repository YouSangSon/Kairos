package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"omni-folio/services/core/internal/modules/marketdata/internal/adapters/history"
	adapter "omni-folio/services/core/internal/modules/marketdata/internal/adapters/provider"
	"omni-folio/services/core/internal/modules/marketdata/internal/application"
	"omni-folio/services/core/internal/providers/krx"
)

const krxDailyUsage = "krx-daily-collect requires -store DIR -dataset NAME -from YYYYMMDD -to YYYYMMDD [-max-calls N]"

var krxRunLocation = time.FixedZone("Asia/Seoul", 9*60*60)

type krxDailySummary struct {
	SchemaVersion  string `json:"schema_version"`
	Dataset        string `json:"dataset"`
	From           string `json:"from"`
	To             string `json:"to"`
	StoredWithRows int    `json:"stored_with_rows"`
	StoredEmpty    int    `json:"stored_empty"`
	Skipped        int    `json:"skipped_existing"`
	Pending        int    `json:"pending"`
	Calls          int    `json:"calls"`
	LedgerCalls    int    `json:"ledger_calls_today"`
	StopReason     string `json:"stop_reason"`
	FailedBasDd    string `json:"failed_bas_dd,omitempty"`
	FailureKind    string `json:"failure_kind,omitempty"`
}

// runKRXDailyCollect stores each missing weekday observation in the private
// store and prints one summary. It has no overall timeout; signals stop it.
func runKRXDailyCollect(ctx context.Context, args []string, out io.Writer, config Config) (err error) {
	if ctx == nil {
		return errors.New("krx daily collection context is required")
	}
	fs := flag.NewFlagSet("krx-daily-collect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	storeDir := fs.String("store", "", "private market history store directory")
	dataset := fs.String("dataset", "", "KRX OPEN API dataset ID")
	fromRaw := fs.String("from", "", "first basDd YYYYMMDD")
	toRaw := fs.String("to", "", "last basDd YYYYMMDD")
	maxCalls := fs.Int("max-calls", 1000, "requests allowed in this run")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return errors.New(krxDailyUsage)
	}
	from, fromErr := time.Parse("20060102", *fromRaw)
	to, toErr := time.Parse("20060102", *toRaw)
	if fromErr != nil || toErr != nil {
		return errors.New(krxDailyUsage)
	}
	floor, err := krx.DatasetFloor(*dataset)
	if err != nil {
		return err
	}
	// The provider adapter checks its own transport and wait before reading the Keychain.
	if config.Now == nil {
		return errors.New("krx daily collection runtime is unavailable")
	}
	now := config.Now().In(krxRunLocation)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	plan, err := application.PlanDaily(*dataset, from, to, floor, today, *maxCalls)
	if err != nil {
		return err
	}
	store, err := history.Open(*storeDir, config.Now)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	fetch, err := adapter.KRXDaily(ctx, adapter.KRXConfig{ReadSecret: config.ReadKRXSecret, Transport: config.Transport, Now: config.Now, Wait: config.Wait})
	if err != nil {
		return err
	}
	summary, collectErr := application.CollectDaily(ctx, plan, store, store, fetch)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := json.NewEncoder(out).Encode(krxDailySummary{
		SchemaVersion: "krx-daily-collect.v1", Dataset: summary.Dataset, From: summary.From, To: summary.To,
		StoredWithRows: summary.StoredWithRows, StoredEmpty: summary.StoredEmpty, Skipped: summary.Skipped, Pending: summary.Pending,
		Calls: summary.Calls, LedgerCalls: summary.LedgerCalls, StopReason: string(summary.Stop),
		FailedBasDd: summary.FailedBasDd, FailureKind: summary.FailureKind,
	}); err != nil {
		return err
	}
	if collectErr != nil {
		return fmt.Errorf("krx daily collection stopped at basDd %s: %w", summary.FailedBasDd, collectErr)
	}
	return nil
}
