// Package keychain reads one fixed macOS generic-password item for a provider.
package keychain

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

var (
	ErrUnsupportedPlatform = errors.New("keychain requires macOS")
	ErrUnavailable         = errors.New("keychain record is unavailable")
)

// Command matches exec.CommandContext so tests can substitute the child.
type Command func(context.Context, string, ...string) *exec.Cmd

// Read runs /usr/bin/security for the fixed item and returns at most limit
// bytes. The secret never travels in arguments, stderr is discarded because it
// can echo item attributes, and the child is always joined before returning.
func Read(ctx context.Context, goos string, command Command, service, account string, limit int, timeout time.Duration) ([]byte, error) {
	if goos != "darwin" {
		return nil, ErrUnsupportedPlatform
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output := &boundedOutput{limit: limit, cancel: cancel}
	cmd := command(callCtx, "/usr/bin/security", "find-generic-password", "-s", service, "-a", account, "-w")
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = output, io.Discard, time.Second
	if err := cmd.Run(); err != nil {
		clear(output.raw)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	return output.raw, nil
}

type boundedOutput struct {
	raw    []byte
	limit  int
	cancel context.CancelFunc
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-len(w.raw) {
		w.cancel()
		return 0, errors.New("keychain record is too large")
	}
	w.raw = append(w.raw, p...)
	return len(p), nil
}
