// Package history keeps immutable market-history observation files and the
// per-day call ledger under one locked private store directory.
package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf8"

	privatefile "omni-folio/services/core/internal/files/private"
	"omni-folio/services/core/internal/modules/marketdata/internal/application"
)

// Research readers share this per-file input limit.
const maxObservationBytes = 1 << 20

const observationTime = "2006-01-02T15:04:05.000Z07:00"

var kst = time.FixedZone("Asia/Seoul", 9*60*60)

type failure string

func (f failure) Error() string       { return "market history " + string(f) }
func (f failure) FailureKind() string { return string(f) }

// Store is single-writer: Open holds an exclusive flock on the directory inode
// until Close, so no lock file survives a crash.
type Store struct {
	root        *os.File
	now         func() time.Time
	ledgerDay   string
	ledgerCalls int
	ledgerTorn  bool
}

func Open(dir string, now func() time.Time) (*Store, error) {
	if now == nil {
		return nil, errors.New("market history store clock is required")
	}
	root, err := lockStoreDirectory(dir)
	if err != nil {
		return nil, err
	}
	return &Store{root: root, now: now}, nil
}

func (s *Store) Close() error { return s.root.Close() }

func (s *Store) observationPath(dataset, basDd string) string {
	return filepath.Join(s.root.Name(), "krx", dataset, basDd[:4], basDd+".json")
}

// Exists reports whether basDd already has an observation. Anything other
// than a regular file at that path is an error, never a silent skip.
func (s *Store) Exists(_ context.Context, dataset, basDd string) (bool, error) {
	info, err := os.Lstat(s.observationPath(dataset, basDd))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("market history observation path is not a regular file")
	}
	return true, nil
}

type observationQuery struct {
	BasDd string `json:"basDd"`
}

type observationRequest struct {
	Host  string           `json:"host"`
	Path  string           `json:"path"`
	Query observationQuery `json:"query"`
}

type observation struct {
	SchemaVersion  string             `json:"schema_version"`
	Provider       string             `json:"provider"`
	Dataset        string             `json:"dataset"`
	Request        observationRequest `json:"request"`
	FetchStartedAt string             `json:"fetch_started_at"`
	FetchedAt      string             `json:"fetched_at"`
	BodySHA256     string             `json:"body_sha256"`
	Body           string             `json:"body"`
}

// Save publishes a new observation file and never replaces an existing one.
func (s *Store) Save(ctx context.Context, o application.DailyObservation) error {
	if !utf8.Valid(o.Body) {
		return failure("invalid_body")
	}
	sum := sha256.Sum256(o.Body)
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(observation{
		SchemaVersion: "market-history-observation.v1", Provider: "krx", Dataset: o.Dataset,
		Request:        observationRequest{Host: o.Host, Path: o.Path, Query: observationQuery{BasDd: o.BasDd}},
		FetchStartedAt: o.FetchStartedAt.UTC().Format(observationTime), FetchedAt: o.FetchedAt.UTC().Format(observationTime),
		BodySHA256: hex.EncodeToString(sum[:]), Body: string(o.Body),
	}); err != nil {
		return err
	}
	if raw.Len() > maxObservationBytes {
		return failure("observation_too_large")
	}
	path := s.observationPath(o.Dataset, o.BasDd)
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	parent, target, err := privatefile.Target(path)
	if err != nil {
		return err
	}
	_, err = privatefile.Publish(ctx, parent, target, ".omni-krx-observation-*", func(w io.Writer) error {
		_, err := w.Write(raw.Bytes())
		return err
	})
	return err
}

func (s *Store) ledgerPath(day string) string {
	return filepath.Join(s.root.Name(), "krx", "calls", day+".jsonl")
}

// Calls returns the line count of the current KST day's ledger. The store
// lock makes this process the only writer, so each day is read once.
func (s *Store) Calls(context.Context) (int, error) {
	return s.loadLedger(s.now().In(kst).Format("20060102"))
}

func (s *Store) loadLedger(day string) (int, error) {
	if day == s.ledgerDay {
		return s.ledgerCalls, nil
	}
	file, err := os.OpenFile(s.ledgerPath(day), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		s.ledgerDay, s.ledgerCalls, s.ledgerTorn = day, 0, false
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return 0, errors.Join(errors.New("market history call ledger is not a regular file"), err)
	}
	lines, last := 0, byte('\n')
	buffer := make([]byte, 32<<10)
	for {
		n, err := file.Read(buffer)
		lines += bytes.Count(buffer[:n], []byte{'\n'})
		if n > 0 {
			last = buffer[n-1]
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	// A torn last line was still a reserved request.
	torn := last != '\n'
	if torn {
		lines++
	}
	s.ledgerDay, s.ledgerCalls, s.ledgerTorn = day, lines, torn
	return lines, nil
}

type ledgerLine struct {
	Dataset string `json:"dataset"`
	BasDd   string `json:"basDd"`
	At      string `json:"at"`
}

// Reserve appends and fsyncs one line before the request it counts.
func (s *Store) Reserve(_ context.Context, dataset, basDd string) error {
	at := s.now()
	day := at.In(kst).Format("20060102")
	if _, err := s.loadLedger(day); err != nil {
		return err
	}
	line, err := json.Marshal(ledgerLine{Dataset: dataset, BasDd: basDd, At: at.UTC().Format(observationTime)})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if s.ledgerTorn {
		line = append([]byte{'\n'}, line...)
	}
	path := s.ledgerPath(day)
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("market history call ledger is not a regular file")
	}
	if err == nil {
		_, err = file.Write(line)
	}
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if info.Size() == 0 {
		// A new day file may also be the first krx/calls and krx entries.
		for _, name := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
			dir, err := os.Open(name)
			if err != nil {
				return err
			}
			if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
				return err
			}
		}
		if err := s.root.Sync(); err != nil {
			return err
		}
	}
	s.ledgerCalls, s.ledgerTorn = s.ledgerCalls+1, false
	return nil
}

// mkdir creates dir under the locked root and refuses a symlinked component,
// which would move writes out of the private store.
func (s *Store) mkdir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir {
		return errors.Join(errors.New("market history store path leaves the store directory"), err)
	}
	return nil
}

func lockStoreDirectory(dir string) (*os.File, error) {
	if dir == "" {
		return nil, errors.New("a private market history store directory is required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := checkStoreDirectory(dir, true)
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if canonical != dir {
		resolved, err := checkStoreDirectory(canonical, false)
		if err != nil {
			return nil, err
		}
		if !os.SameFile(info, resolved) {
			return nil, errors.New("market history store directory changed")
		}
	}
	root, err := os.OpenFile(canonical, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(errors.New("market history store directory changed"), err, root.Close())
	}
	if err := syscall.Flock(int(root.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(errors.New("market history store is in use by another run"), err, root.Close())
	}
	return root, nil
}

func checkStoreDirectory(dir string, allowSystemAliases bool) (os.FileInfo, error) {
	uid := uint32(os.Geteuid())
	var leaf os.FileInfo
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != uid && stat.Uid != 0) {
			return nil, errors.New("market history store directory requires trusted ownership")
		}
		mode := info.Mode()
		if path == dir {
			if stat.Uid != uid || mode != os.ModeDir|0o700 {
				return nil, errors.New("market history store requires an owned mode 0700 directory")
			}
			leaf = info
		} else if !(allowSystemAliases && stat.Uid == 0 && mode&os.ModeSymlink != 0) {
			rootSticky := stat.Uid == 0 && mode&os.ModeSticky != 0
			if !info.IsDir() || (mode.Perm()&0o022 != 0 && !rootSticky) {
				return nil, errors.New("market history store directory has an unsafe ancestor")
			}
		}
		if path == filepath.Dir(path) {
			return leaf, nil
		}
	}
}
