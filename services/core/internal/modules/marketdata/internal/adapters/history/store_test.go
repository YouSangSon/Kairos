package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omni-folio/services/core/internal/modules/marketdata/internal/application"
)

func privateStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openStore(t *testing.T, dir string, now func() time.Time) *Store {
	t.Helper()
	store, err := Open(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func fixedClock(at time.Time) func() time.Time { return func() time.Time { return at } }

func sampleObservation(basDd, body string) application.DailyObservation {
	return application.DailyObservation{
		Dataset: "stk_bydd_trd", BasDd: basDd, Host: "data-dbg.krx.co.kr", Path: "/svc/apis/sto/stk_bydd_trd", Body: []byte(body), Rows: 1,
		FetchStartedAt: time.Date(2026, 12, 5, 10, 0, 0, 123_456_789, time.FixedZone("KST", 9*60*60)),
		FetchedAt:      time.Date(2026, 12, 5, 1, 0, 0, 456_000_000, time.UTC),
	}
}

func assertFailureKind(t *testing.T, err error, kind string) {
	t.Helper()
	var classified application.FailureKind
	if !errors.As(err, &classified) || classified.FailureKind() != kind {
		t.Fatalf("error=%v want kind %s", err, kind)
	}
}

func TestStoreWritesTheObservationFormatWithExactBody(t *testing.T) {
	dir := privateStore(t)
	store := openStore(t, dir, fixedClock(time.Now()))
	body := "{\"OutBlock_1\":[{\"BAS_DD\":\"20200414\",\"ISU_NM\":\"삼성전자 <우> & Co\",\"NOTE\":\"line\\nbreak\"}]}"
	if err := store.Save(context.Background(), sampleObservation("20200414", body)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "krx", "stk_bydd_trd", "2020", "20200414.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	want := `{"schema_version":"market-history-observation.v1","provider":"krx","dataset":"stk_bydd_trd",` +
		`"request":{"host":"data-dbg.krx.co.kr","path":"/svc/apis/sto/stk_bydd_trd","query":{"basDd":"20200414"}},` +
		`"fetch_started_at":"2026-12-05T01:00:00.123Z","fetched_at":"2026-12-05T01:00:00.456Z",` +
		`"body_sha256":"` + hex.EncodeToString(sum[:]) + `",` +
		`"body":"{\"OutBlock_1\":[{\"BAS_DD\":\"20200414\",\"ISU_NM\":\"삼성전자 <우> & Co\",\"NOTE\":\"line\\nbreak\"}]}"}` + "\n"
	if string(raw) != want {
		t.Fatalf("observation file\n got %s\nwant %s", raw, want)
	}
	var decoded struct {
		Body       string `json:"body"`
		BodySHA256 string `json:"body_sha256"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Body != body {
		t.Fatalf("body round trip = %q, %v", decoded.Body, err)
	}
	if got := sha256.Sum256([]byte(decoded.Body)); hex.EncodeToString(got[:]) != decoded.BodySHA256 {
		t.Fatal("body_sha256 does not match the stored body bytes")
	}
	for _, check := range []struct {
		path string
		mode os.FileMode
	}{{path, 0o600}, {filepath.Dir(path), os.ModeDir | 0o700}, {filepath.Join(dir, "krx"), os.ModeDir | 0o700}} {
		if info, err := os.Lstat(check.path); err != nil || info.Mode() != check.mode {
			t.Fatalf("%s mode = %v, %v", check.path, info, err)
		}
	}
	if exists, err := store.Exists(context.Background(), "stk_bydd_trd", "20200414"); err != nil || !exists {
		t.Fatalf("saved observation exists = %t, %v", exists, err)
	}
	if exists, err := store.Exists(context.Background(), "stk_bydd_trd", "20200415"); err != nil || exists {
		t.Fatalf("missing observation exists = %t, %v", exists, err)
	}
}

func TestStoreNeverOverwritesOrStoresUnsafeBodies(t *testing.T) {
	dir := privateStore(t)
	store := openStore(t, dir, fixedClock(time.Now()))
	first := `{"OutBlock_1":[{"BAS_DD":"20200414","V":"first"}]}`
	if err := store.Save(context.Background(), sampleObservation("20200414", first)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "krx", "stk_bydd_trd", "2020", "20200414.json")
	before, _ := os.ReadFile(path)
	if err := store.Save(context.Background(), sampleObservation("20200414", `{"OutBlock_1":[{"BAS_DD":"20200414","V":"second"}]}`)); err == nil {
		t.Fatal("second observation replaced the first")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("existing observation changed")
	}

	err := store.Save(context.Background(), sampleObservation("20200415", "{\"OutBlock_1\":[{\"V\":\"\xff\"}]}"))
	assertFailureKind(t, err, "invalid_body")

	// Size the body so the whole file lands exactly on the 1 MiB limit, then one byte over.
	probe := filepath.Join(dir, "krx", "stk_bydd_trd", "2020", "20200416.json")
	if err := store.Save(context.Background(), sampleObservation("20200416", "a")); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(probe)
	overhead := int(info.Size()) - 1
	if err := store.Save(context.Background(), sampleObservation("20200417", strings.Repeat("a", maxObservationBytes-overhead))); err != nil {
		t.Fatalf("observation at the limit rejected: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "krx", "stk_bydd_trd", "2020", "20200417.json")); err != nil || info.Size() != maxObservationBytes {
		t.Fatalf("limit-sized observation = %v, %v", info, err)
	}
	err = store.Save(context.Background(), sampleObservation("20200420", strings.Repeat("a", maxObservationBytes-overhead+1)))
	assertFailureKind(t, err, "observation_too_large")
	entries, _ := os.ReadDir(filepath.Dir(probe))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != "20200414.json,20200416.json,20200417.json" {
		t.Fatalf("store entries after rejections = %v", names)
	}

	if err := os.Mkdir(filepath.Join(dir, "krx", "stk_bydd_trd", "2020", "20200421.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Exists(context.Background(), "stk_bydd_trd", "20200421"); err == nil {
		t.Fatal("a directory at an observation path counted as stored")
	}
}

func TestStoreRootMustBeAnOwnedPrivateDirectoryWithOneOpener(t *testing.T) {
	dir := privateStore(t)
	first := openStore(t, dir, fixedClock(time.Now()))
	if _, err := Open(dir, fixedClock(time.Now())); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second opener = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	openStore(t, dir, fixedClock(time.Now()))

	shared := privateStore(t)
	if err := os.Chmod(shared, 0o750); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(privateStore(t), alias); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	nested := filepath.Join(parent, "store")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"shared mode": shared, "symlink": alias, "shared ancestor": nested, "missing": filepath.Join(t.TempDir(), "missing"), "empty": ""} {
		if store, err := Open(path, fixedClock(time.Now())); err == nil {
			store.Close()
			t.Fatalf("%s store accepted", name)
		}
	}
}

func TestStoreCallLedgerCountsPerKSTDayAcrossOpens(t *testing.T) {
	dir := privateStore(t)
	now := time.Date(2026, 12, 5, 14, 59, 59, 0, time.UTC) // 23:59:59 KST
	clock := func() time.Time { return now }
	store := openStore(t, dir, clock)
	if calls, err := store.Calls(context.Background()); err != nil || calls != 0 {
		t.Fatalf("empty ledger = %d, %v", calls, err)
	}
	for _, basDd := range []string{"20200410", "20200413"} {
		if err := store.Reserve(context.Background(), "stk_bydd_trd", basDd); err != nil {
			t.Fatal(err)
		}
	}
	if calls, err := store.Calls(context.Background()); err != nil || calls != 2 {
		t.Fatalf("ledger after two reservations = %d, %v", calls, err)
	}
	now = now.Add(time.Second) // 00:00:00 KST the next day
	if calls, err := store.Calls(context.Background()); err != nil || calls != 0 {
		t.Fatalf("next KST day ledger = %d, %v", calls, err)
	}
	if err := store.Reserve(context.Background(), "kospi_dd_trd", "20200414"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "krx", "calls", "20261205.jsonl"))
	want := `{"dataset":"stk_bydd_trd","basDd":"20200410","at":"2026-12-05T14:59:59.000Z"}` + "\n" +
		`{"dataset":"stk_bydd_trd","basDd":"20200413","at":"2026-12-05T14:59:59.000Z"}` + "\n"
	if err != nil || string(raw) != want {
		t.Fatalf("ledger file = %q, %v", raw, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "krx", "calls", "20261206.jsonl")); err != nil || info.Mode() != 0o600 {
		t.Fatalf("next-day ledger = %v, %v", info, err)
	}

	reopened := openStore(t, dir, clock)
	if calls, err := reopened.Calls(context.Background()); err != nil || calls != 1 {
		t.Fatalf("reopened next-day ledger = %d, %v", calls, err)
	}
}

func TestStoreCallLedgerCountsATornLineAsACall(t *testing.T) {
	dir := privateStore(t)
	if err := os.MkdirAll(filepath.Join(dir, "krx", "calls"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "krx", "calls", "20261205.jsonl")
	if err := os.WriteFile(path, []byte(`{"dataset":"stk_bydd_trd","basDd":"20200410","at":"x"}`+"\n"+`{"dataset":"stk_by`), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := fixedClock(time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC))
	store := openStore(t, dir, clock)
	if calls, err := store.Calls(context.Background()); err != nil || calls != 2 {
		t.Fatalf("torn ledger = %d, %v", calls, err)
	}
	if err := store.Reserve(context.Background(), "stk_bydd_trd", "20200413"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir, clock)
	if calls, err := reopened.Calls(context.Background()); err != nil || calls != 3 {
		t.Fatalf("ledger after appending to a torn line = %d, %v", calls, err)
	}
}

func TestStoreRefusesSymlinksOutOfTheStore(t *testing.T) {
	dir := privateStore(t)
	outside := privateStore(t)
	if err := os.Symlink(outside, filepath.Join(dir, "krx")); err != nil {
		t.Fatal(err)
	}
	store := openStore(t, dir, fixedClock(time.Now()))
	if err := store.Save(context.Background(), sampleObservation("20200414", `{"OutBlock_1":[]}`)); err == nil {
		t.Fatal("observation was written through a symlink")
	}
	if err := store.Reserve(context.Background(), "stk_bydd_trd", "20200414"); err == nil {
		t.Fatal("call ledger was written through a symlink")
	}
	if files, _ := filepath.Glob(filepath.Join(outside, "*", "*", "*")); len(files) != 0 {
		t.Fatalf("files written outside the store: %v", files)
	}
}
