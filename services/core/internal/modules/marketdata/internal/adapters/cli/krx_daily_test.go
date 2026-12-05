package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"omni-folio/services/core/internal/modules/marketdata/internal/adapters/history"
)

const syntheticKRXKey = "synthetic-krx-auth-key-never-print"

// krxRun is one fake KRX environment: a clock, a pacing wait that only moves
// the clock, and a transport answering each basDd through answer.
type krxRun struct {
	t        *testing.T
	clock    time.Time
	answer   func(basDd string) (int, string)
	requests []string
	starts   []time.Time
	reads    int
}

func newKRXRun(t *testing.T, at time.Time, answer func(string) (int, string)) *krxRun {
	return &krxRun{t: t, clock: at, answer: answer}
}

func (r *krxRun) config() Config {
	return Config{
		ReadKRXSecret: func(context.Context) ([]byte, error) {
			r.reads++
			return []byte(`{"schema_version":"krx-openapi.v1","auth_key":"` + syntheticKRXKey + `"}`), nil
		},
		Transport: kiwoomRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Host != "data-dbg.krx.co.kr" || request.Header["AUTH_KEY"][0] != syntheticKRXKey {
				r.t.Fatalf("unexpected request %s", request.URL)
			}
			basDd := request.URL.Query().Get("basDd")
			r.requests = append(r.requests, basDd)
			r.starts = append(r.starts, r.clock)
			status, body := r.answer(basDd)
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
		Now: func() time.Time { r.clock = r.clock.Add(time.Millisecond); return r.clock },
		Wait: func(ctx context.Context, delay time.Duration) error {
			r.clock = r.clock.Add(delay)
			return ctx.Err()
		},
	}
}

func (r *krxRun) run(args ...string) (map[string]any, string, error) {
	r.t.Helper()
	var out bytes.Buffer
	err := Run(context.Background(), "krx-daily-collect", args, r.config(), &out)
	var summary map[string]any
	if out.Len() > 0 && json.Unmarshal(out.Bytes(), &summary) != nil {
		r.t.Fatalf("stdout is not one JSON summary: %q", out.String())
	}
	if strings.Contains(out.String(), syntheticKRXKey) || err != nil && strings.Contains(err.Error(), syntheticKRXKey) {
		r.t.Fatal("KRX key reached stdout or the error")
	}
	return summary, out.String(), err
}

func rowsFor(basDd string) string {
	return `{"OutBlock_1":[{"BAS_DD":"` + basDd + `","ISU_CD":"005930","ISU_NM":"삼성전자","TDD_CLSPRC":"49,000"}]}`
}

func withRows(basDd string) (int, string) { return http.StatusOK, rowsFor(basDd) }

func krxStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func observationPath(store, basDd string) string {
	return filepath.Join(store, "krx", "stk_bydd_trd", basDd[:4], basDd+".json")
}

// runDate is 10:00 KST on Tuesday 2026-12-08.
var runDate = time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)

func assertSummary(t *testing.T, summary map[string]any, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if got, ok := summary[key]; !ok || !reflect.DeepEqual(got, value) {
			t.Fatalf("summary[%s] = %v want %v (summary %v)", key, got, value, summary)
		}
	}
}

func assertNoKeyInStore(t *testing.T, store string) {
	t.Helper()
	err := filepath.WalkDir(store, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil && bytes.Contains(raw, []byte(syntheticKRXKey)) {
			t.Fatalf("%s contains the KRX key", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestKRXDailyCollectStoresWeekdaysOldestFirstAndResumes(t *testing.T) {
	store := krxStore(t)
	run := newKRXRun(t, runDate, withRows)
	summary, _, err := run.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20200410", "-to", "20200414")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(run.requests, []string{"20200410", "20200413", "20200414"}) {
		t.Fatalf("requests = %v", run.requests)
	}
	assertSummary(t, summary, map[string]any{
		"schema_version": "krx-daily-collect.v1", "dataset": "stk_bydd_trd", "from": "20200410", "to": "20200414",
		"stored_with_rows": 3.0, "stored_empty": 0.0, "skipped_existing": 0.0, "pending": 0.0, "calls": 3.0, "ledger_calls_today": 3.0,
		"stop_reason": "complete",
	})
	if _, ok := summary["failed_bas_dd"]; ok {
		t.Fatalf("complete run reported a failure: %v", summary)
	}
	for i := 1; i < len(run.starts); i++ {
		if gap := run.starts[i].Sub(run.starts[i-1]); gap < 200*time.Millisecond {
			t.Fatalf("request %d started %s after the previous one", i, gap)
		}
	}
	for _, basDd := range run.requests {
		var observation struct {
			Body string `json:"body"`
		}
		raw, err := os.ReadFile(observationPath(store, basDd))
		if err != nil || json.Unmarshal(raw, &observation) != nil || observation.Body != rowsFor(basDd) {
			t.Fatalf("%s observation = %s, %v", basDd, raw, err)
		}
	}
	assertNoKeyInStore(t, store)

	resumed := newKRXRun(t, runDate, withRows)
	summary, _, err = resumed.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20200410", "-to", "20200415")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resumed.requests, []string{"20200415"}) {
		t.Fatalf("resume requested %v", resumed.requests)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 1.0, "skipped_existing": 3.0, "calls": 1.0, "ledger_calls_today": 4.0, "stop_reason": "complete"})

	weekend := newKRXRun(t, runDate, withRows)
	summary, _, err = weekend.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20200411", "-to", "20200412")
	if err != nil || len(weekend.requests) != 0 {
		t.Fatalf("weekend run requested %v, %v", weekend.requests, err)
	}
	assertSummary(t, summary, map[string]any{"calls": 0.0, "skipped_existing": 0.0, "ledger_calls_today": 4.0, "stop_reason": "complete"})
}

func TestKRXDailyCollectStoresEmptyDaysOnlyBeforeLaterRows(t *testing.T) {
	store := krxStore(t)
	emptyOn := func(days ...string) func(string) (int, string) {
		return func(basDd string) (int, string) {
			for _, day := range days {
				if day == basDd {
					return http.StatusOK, `{"OutBlock_1":[]}`
				}
			}
			return withRows(basDd)
		}
	}
	// 2026-11-24 is exactly 14 days before the run date; 2026-11-25 is 13.
	trailing := newKRXRun(t, runDate, emptyOn("20261123", "20261124"))
	summary, _, err := trailing.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20261123", "-to", "20261124")
	if err != nil {
		t.Fatal(err)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 0.0, "stored_empty": 0.0, "pending": 2.0, "calls": 2.0, "stop_reason": "complete"})
	if entries, _ := os.ReadDir(filepath.Join(store, "krx", "stk_bydd_trd")); len(entries) != 0 {
		t.Fatal("empty days without a later trading day were stored")
	}

	confirmed := newKRXRun(t, runDate, emptyOn("20261123", "20261124", "20261125"))
	summary, _, err = confirmed.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20261123", "-to", "20261126")
	if err != nil {
		t.Fatal(err)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 1.0, "stored_empty": 2.0, "pending": 1.0, "calls": 4.0})
	for basDd, stored := range map[string]bool{"20261123": true, "20261124": true, "20261125": false, "20261126": true} {
		if _, err := os.Stat(observationPath(store, basDd)); (err == nil) != stored {
			t.Fatalf("%s stored=%v, stat err %v", basDd, stored, err)
		}
	}

	again := newKRXRun(t, runDate, emptyOn("20261125"))
	summary, _, err = again.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20261123", "-to", "20261126")
	if err != nil || !reflect.DeepEqual(again.requests, []string{"20261125"}) {
		t.Fatalf("pending day was not asked again: %v, %v", again.requests, err)
	}
	assertSummary(t, summary, map[string]any{"skipped_existing": 3.0, "pending": 1.0, "calls": 1.0})

	longest := krxStore(t)
	sixDays := newKRXRun(t, runDate, emptyOn("20200401", "20200402", "20200403", "20200406", "20200407", "20200408"))
	summary, _, err = sixDays.run("-store", longest, "-dataset", "stk_bydd_trd", "-from", "20200401", "-to", "20200410")
	if err != nil {
		t.Fatal(err)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 2.0, "stored_empty": 6.0, "stop_reason": "complete"})

	implausible := krxStore(t)
	sevenDays := newKRXRun(t, runDate, emptyOn("20200401", "20200402", "20200403", "20200406", "20200407", "20200408", "20200409"))
	summary, _, err = sevenDays.run("-store", implausible, "-dataset", "stk_bydd_trd", "-from", "20200401", "-to", "20200410")
	if err == nil || len(sevenDays.requests) != 7 {
		t.Fatalf("seven empty weekdays: requests=%v err=%v", sevenDays.requests, err)
	}
	assertSummary(t, summary, map[string]any{"stop_reason": "failed", "failed_bas_dd": "20200409", "failure_kind": "implausible_empty_run", "stored_empty": 0.0})
	if entries, _ := os.ReadDir(filepath.Join(implausible, "krx", "stk_bydd_trd")); len(entries) != 0 {
		t.Fatal("an implausible empty run was stored")
	}
}

func TestKRXDailyCollectRejectsInputsBeforeReadingTheKeychain(t *testing.T) {
	store := krxStore(t)
	shared := krxStore(t)
	if err := os.Chmod(shared, 0o750); err != nil {
		t.Fatal(err)
	}
	locked := krxStore(t)
	holder, err := history.Open(locked, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	valid := func(overrides ...string) []string {
		args := map[string]string{"-store": store, "-dataset": "stk_bydd_trd", "-from": "20200413", "-to": "20200414"}
		for i := 0; i < len(overrides); i += 2 {
			args[overrides[i]] = overrides[i+1]
		}
		var list []string
		for _, flag := range []string{"-store", "-dataset", "-from", "-to", "-max-calls"} {
			if value, ok := args[flag]; ok {
				list = append(list, flag, value)
			}
		}
		return list
	}
	for name, args := range map[string][]string{
		"before floor":         valid("-from", "20091231"),
		"before konex floor":   valid("-dataset", "knx_bydd_trd", "-from", "20130628"),
		"run date":             valid("-to", "20261208"),
		"future":               valid("-to", "20261209"),
		"reversed":             valid("-from", "20200415"),
		"dashed date":          valid("-from", "2020-04-13"),
		"impossible date":      valid("-to", "20200231"),
		"short date":           valid("-to", "2020041"),
		"unknown dataset":      valid("-dataset", "stk_bydd_trd2"),
		"path dataset":         valid("-dataset", "../calls"),
		"zero max calls":       valid("-max-calls", "0"),
		"negative max calls":   valid("-max-calls", "-1"),
		"text max calls":       valid("-max-calls", "many"),
		"missing store":        valid("-store", ""),
		"shared store":         valid("-store", shared),
		"absent store":         valid("-store", filepath.Join(t.TempDir(), "absent")),
		"store in use":         valid("-store", locked),
		"extra argument":       append(valid(), "extra"),
		"unknown flag":         append(valid(), "-provider", "krx"),
		"missing dataset flag": {"-store", store, "-from", "20200413", "-to", "20200414"},
	} {
		t.Run(name, func(t *testing.T) {
			run := newKRXRun(t, runDate, withRows)
			summary, _, err := run.run(args...)
			if err == nil || summary != nil || run.reads != 0 || len(run.requests) != 0 {
				t.Fatalf("err=%v summary=%v reads=%d requests=%v", err, summary, run.reads, run.requests)
			}
		})
	}
	for _, args := range [][]string{
		{"-store", store, "-dataset", "stk_bydd_trd", "-from", "20100104", "-to", "20100104"},
		{"-store", store, "-dataset", "knx_bydd_trd", "-from", "20130701", "-to", "20130701"},
		{"-store", store, "-dataset", "stk_bydd_trd", "-from", "20261207", "-to", "20261207"},
	} {
		run := newKRXRun(t, runDate, withRows)
		if _, _, err := run.run(args...); err != nil || len(run.requests) != 1 {
			t.Fatalf("boundary %v: requests=%v err=%v", args, run.requests, err)
		}
	}
	// 00:30 KST on 2026-12-08 is still 2026-12-07 in UTC; the run date is the KST one.
	afterKSTMidnight := newKRXRun(t, time.Date(2026, 12, 7, 15, 30, 0, 0, time.UTC), withRows)
	if _, _, err := afterKSTMidnight.run("-store", krxStore(t), "-dataset", "stk_bydd_trd", "-from", "20261207", "-to", "20261207"); err != nil || len(afterKSTMidnight.requests) != 1 {
		t.Fatalf("KST run date: requests=%v err=%v", afterKSTMidnight.requests, err)
	}
	for name, drop := range map[string]func(*Config){
		"transport": func(c *Config) { c.Transport = nil },
		"clock":     func(c *Config) { c.Now = nil },
		"wait":      func(c *Config) { c.Wait = nil },
	} {
		run := newKRXRun(t, runDate, withRows)
		config := run.config()
		drop(&config)
		if err := Run(context.Background(), "krx-daily-collect", valid(), config, io.Discard); err == nil || run.reads != 0 {
			t.Fatalf("missing %s: err=%v reads=%d", name, err, run.reads)
		}
	}
	if entries, _ := os.ReadDir(shared); len(entries) != 0 {
		t.Fatal("refused store was written")
	}
}

func TestKRXDailyCollectHidesKeychainFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		record []byte
		err    error
		want   string
	}{
		"read failure":   {err: errors.New("security: " + syntheticKRXKey), want: "krx Keychain record is unavailable"},
		"invalid record": {record: []byte(`{"schema_version":"krx-openapi.v1","auth_key":"` + syntheticKRXKey + `","extra":1}`), want: "krx invalid_credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			store := krxStore(t)
			run := newKRXRun(t, runDate, withRows)
			config := run.config()
			config.ReadKRXSecret = func(context.Context) ([]byte, error) { return tc.record, tc.err }
			var out bytes.Buffer
			err := Run(context.Background(), "krx-daily-collect", []string{"-store", store, "-dataset", "stk_bydd_trd", "-from", "20200413", "-to", "20200414"}, config, &out)
			if err == nil || err.Error() != tc.want || out.Len() != 0 || len(run.requests) != 0 {
				t.Fatalf("err=%v stdout=%q requests=%v", err, out.String(), run.requests)
			}
		})
	}
}

func TestKRXDailyCollectStopsAtTheRunAndDailyLimits(t *testing.T) {
	store := krxStore(t)
	if err := os.MkdirAll(filepath.Join(store, "krx", "calls"), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := strings.Repeat(`{"dataset":"other","basDd":"20200101","at":"2026-12-08T00:00:00.000Z"}`+"\n", 9497)
	if err := os.WriteFile(filepath.Join(store, "krx", "calls", "20261208.jsonl"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-store", store, "-dataset", "stk_bydd_trd", "-from", "20200406", "-to", "20200410"}

	first := newKRXRun(t, runDate, withRows)
	summary, _, err := first.run(append(args, "-max-calls", "2")...)
	if err != nil || !reflect.DeepEqual(first.requests, []string{"20200406", "20200407"}) {
		t.Fatalf("run limit requests=%v err=%v", first.requests, err)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 2.0, "calls": 2.0, "ledger_calls_today": 9499.0, "stop_reason": "run_limit"})

	second := newKRXRun(t, runDate, withRows)
	summary, _, err = second.run(args...)
	if err != nil || !reflect.DeepEqual(second.requests, []string{"20200408"}) {
		t.Fatalf("daily limit requests=%v err=%v", second.requests, err)
	}
	assertSummary(t, summary, map[string]any{"stored_with_rows": 1.0, "skipped_existing": 2.0, "calls": 1.0, "ledger_calls_today": 9500.0, "stop_reason": "daily_limit"})

	third := newKRXRun(t, runDate, withRows)
	summary, _, err = third.run(args...)
	if err != nil || len(third.requests) != 0 {
		t.Fatalf("exhausted day requests=%v err=%v", third.requests, err)
	}
	assertSummary(t, summary, map[string]any{"calls": 0.0, "ledger_calls_today": 9500.0, "stop_reason": "daily_limit"})

	nextDay := newKRXRun(t, runDate.Add(24*time.Hour), withRows)
	summary, _, err = nextDay.run(args...)
	if err != nil || !reflect.DeepEqual(nextDay.requests, []string{"20200409", "20200410"}) {
		t.Fatalf("next day requests=%v err=%v", nextDay.requests, err)
	}
	assertSummary(t, summary, map[string]any{"calls": 2.0, "ledger_calls_today": 2.0, "stop_reason": "complete"})
	assertNoKeyInStore(t, store)
}

func TestKRXDailyCollectStopsAtTheFirstFailure(t *testing.T) {
	quoted := `{"OutBlock_1":[{"BAS_DD":"20200414","X":"` + strings.Repeat(`\"`, 300_000) + `"}]}`
	for _, test := range []struct {
		name, kind string
		failure    func(string) (int, string)
	}{
		{"unauthorized", "unauthorized", func(string) (int, string) {
			return http.StatusUnauthorized, `{"respMsg":"key ` + syntheticKRXKey + `"}`
		}},
		{"redirect", "http_error", func(string) (int, string) { return http.StatusFound, `` }},
		{"200 error body", "invalid_body", func(string) (int, string) {
			return http.StatusOK, `{"respCode":"401","respMsg":"` + syntheticKRXKey + `"}`
		}},
		{"BAS_DD mismatch", "invalid_body", func(string) (int, string) { return http.StatusOK, rowsFor("20200410") }},
		{"oversized response", "response_too_large", func(string) (int, string) {
			return http.StatusOK, `{"OutBlock_1":[{"BAS_DD":"20200414","X":"` + strings.Repeat("a", 1<<20) + `"}]}`
		}},
		{"oversized observation", "observation_too_large", func(string) (int, string) { return http.StatusOK, quoted }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := krxStore(t)
			run := newKRXRun(t, runDate, func(basDd string) (int, string) {
				if basDd == "20200414" {
					return test.failure(basDd)
				}
				return withRows(basDd)
			})
			summary, _, err := run.run("-store", store, "-dataset", "stk_bydd_trd", "-from", "20200413", "-to", "20200415")
			if err == nil || !strings.Contains(err.Error(), "20200414") {
				t.Fatalf("failure error = %v", err)
			}
			if !reflect.DeepEqual(run.requests, []string{"20200413", "20200414"}) {
				t.Fatalf("requests after failure = %v", run.requests)
			}
			assertSummary(t, summary, map[string]any{
				"stored_with_rows": 1.0, "calls": 2.0, "ledger_calls_today": 2.0,
				"stop_reason": "failed", "failed_bas_dd": "20200414", "failure_kind": test.kind,
			})
			if _, err := os.Stat(observationPath(store, "20200414")); !os.IsNotExist(err) {
				t.Fatalf("failed day stored: %v", err)
			}
			if entries, _ := os.ReadDir(filepath.Dir(observationPath(store, "20200413"))); len(entries) != 1 {
				t.Fatalf("store holds leftovers: %v", entries)
			}
			assertNoKeyInStore(t, store)
		})
	}
}

func TestKRXDailyCollectRejectsABackwardClock(t *testing.T) {
	store := krxStore(t)
	run := newKRXRun(t, runDate, withRows)
	config := run.config()
	config.Now = func() time.Time { run.clock = run.clock.Add(-time.Millisecond); return run.clock }
	var out bytes.Buffer
	err := Run(context.Background(), "krx-daily-collect", []string{"-store", store, "-dataset", "stk_bydd_trd", "-from", "20200413", "-to", "20200414"}, config, &out)
	var summary map[string]any
	if err == nil || json.Unmarshal(out.Bytes(), &summary) != nil {
		t.Fatalf("backward clock = %v, %q", err, out.String())
	}
	assertSummary(t, summary, map[string]any{"stop_reason": "failed", "failed_bas_dd": "20200413", "failure_kind": "clock_moved_backwards", "stored_with_rows": 0.0})
	if _, err := os.Stat(observationPath(store, "20200413")); !os.IsNotExist(err) {
		t.Fatalf("observation stored with a backward clock: %v", err)
	}
}
