package application

import (
	"context"
	"errors"
	"time"
)

const (
	// DailyCallLimit stops new requests once the KST day's ledger holds this
	// many lines, below the provider's 10,000 calls per key per day.
	DailyCallLimit = 9500
	// Empty answers this many days before the run date may be closed days;
	// newer ones may only be unpublished yet.
	emptyAnswerSettleDays = 14
	// The longest KRX closure since 2010 is six weekdays (2017-10-02..10-09).
	maxClosedWeekdays = 6
)

// DailyObservation is one checked provider answer for a dataset and basDd.
type DailyObservation struct {
	Dataset, BasDd, Host, Path string
	Body                       []byte
	Rows                       int
	FetchStartedAt, FetchedAt  time.Time
}

type DailyStore interface {
	Exists(ctx context.Context, dataset, basDd string) (bool, error)
	Save(ctx context.Context, observation DailyObservation) error
}

// CallLedger counts requests per KST day. Reserve must be durable before the
// request is sent so crashes and errors over-count.
type CallLedger interface {
	Calls(ctx context.Context) (int, error)
	Reserve(ctx context.Context, dataset, basDd string) error
}

type DailyFetch func(ctx context.Context, dataset, basDd string) (DailyObservation, error)

// FailureKind lets a port name a classified failure without provider text.
type FailureKind interface{ FailureKind() string }

// DailyPlan is a validated collection request; build it with PlanDaily.
type DailyPlan struct {
	dataset         string
	from, to, today time.Time
	maxCalls        int
}

// PlanDaily takes calendar dates as UTC midnights. The range must start on or
// after floor and end before today, the run date in KST.
func PlanDaily(dataset string, from, to, floor, today time.Time, maxCalls int) (DailyPlan, error) {
	switch {
	case from.Before(floor):
		return DailyPlan{}, errors.New("krx daily range starts before the dataset floor " + floor.Format("20060102"))
	case !to.Before(today):
		return DailyPlan{}, errors.New("krx daily range must end before the run date " + today.Format("20060102") + " KST")
	case to.Before(from):
		return DailyPlan{}, errors.New("krx daily range ends before it starts")
	case maxCalls < 1:
		return DailyPlan{}, errors.New("krx daily -max-calls must be positive")
	}
	return DailyPlan{dataset: dataset, from: from, to: to, today: today, maxCalls: maxCalls}, nil
}

type DailyStop string

const (
	StopComplete   DailyStop = "complete"
	StopRunLimit   DailyStop = "run_limit"
	StopDailyLimit DailyStop = "daily_limit"
	StopFailed     DailyStop = "failed"
)

type DailySummary struct {
	Dataset, From, To           string
	StoredWithRows, StoredEmpty int
	Skipped, Pending            int
	Calls, LedgerCalls          int
	Stop                        DailyStop
	FailedBasDd, FailureKind    string
}

// CollectDaily asks for each weekday in the plan, oldest first, that has no
// observation yet. A settled empty answer is stored as a closed day only after
// a later weekday in the same run answers with rows; until then it counts as
// pending. It returns an error only with StopFailed or when ctx ends.
func CollectDaily(ctx context.Context, plan DailyPlan, store DailyStore, ledger CallLedger, fetch DailyFetch) (DailySummary, error) {
	summary := DailySummary{Dataset: plan.dataset, From: plan.from.Format("20060102"), To: plan.to.Format("20060102"), Stop: StopComplete}
	fail := func(basDd, kind string, err error) (DailySummary, error) {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		var classified FailureKind
		if errors.As(err, &classified) {
			kind = classified.FailureKind()
		}
		summary.Stop, summary.FailedBasDd, summary.FailureKind = StopFailed, basDd, kind
		if calls, ledgerErr := ledger.Calls(ctx); ledgerErr == nil {
			summary.LedgerCalls = calls
		}
		return summary, err
	}
	settled := plan.today.AddDate(0, 0, -emptyAnswerSettleDays)
	var closed []DailyObservation
	for day := plan.from; !day.After(plan.to); day = day.AddDate(0, 0, 1) {
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		basDd := day.Format("20060102")
		exists, err := store.Exists(ctx, plan.dataset, basDd)
		if err != nil {
			return fail(basDd, "store_error", err)
		}
		if exists {
			summary.Skipped++
			continue
		}
		if summary.Calls >= plan.maxCalls {
			summary.Stop = StopRunLimit
			break
		}
		calls, err := ledger.Calls(ctx)
		if err != nil {
			return fail(basDd, "ledger_error", err)
		}
		if calls >= DailyCallLimit {
			summary.Stop = StopDailyLimit
			break
		}
		if err := ledger.Reserve(ctx, plan.dataset, basDd); err != nil {
			return fail(basDd, "ledger_error", err)
		}
		summary.Calls++
		observation, err := fetch(ctx, plan.dataset, basDd)
		if err != nil {
			return fail(basDd, "provider_error", err)
		}
		// Round(0) compares the wall clock that the observation file records.
		if observation.FetchedAt.Round(0).Before(observation.FetchStartedAt.Round(0)) {
			return fail(basDd, "clock_moved_backwards", errors.New("krx daily fetch finished before it started"))
		}
		if observation.Rows == 0 {
			if day.After(settled) {
				summary.Pending++
				continue
			}
			if closed = append(closed, observation); len(closed) > maxClosedWeekdays {
				return fail(basDd, "implausible_empty_run", errors.New("krx answered more consecutive empty weekdays than any closure since 2010"))
			}
			continue
		}
		for _, empty := range append(closed, observation) {
			if err := store.Save(ctx, empty); err != nil {
				return fail(empty.BasDd, "store_error", err)
			}
		}
		summary.StoredEmpty += len(closed)
		summary.StoredWithRows++
		closed = closed[:0]
	}
	summary.Pending += len(closed)
	calls, err := ledger.Calls(ctx)
	if err != nil {
		return fail("", "ledger_error", err)
	}
	summary.LedgerCalls = calls
	return summary, nil
}
