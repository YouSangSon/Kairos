package krx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"omni-folio/services/core/internal/providers/keychain"
	"os/exec"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	krxKeychainService = "com.omni-folio.krx.openapi.v1"
	krxSecretLimit     = 8192
)

// ReadSecret returns the raw Keychain record. Callers decode it with
// DecodeCredentials and clear the raw bytes.
func ReadSecret(ctx context.Context) ([]byte, error) {
	return readKRXKeychain(ctx, runtime.GOOS, exec.CommandContext)
}

func readKRXKeychain(ctx context.Context, goos string, command keychain.Command) ([]byte, error) {
	raw, err := keychain.Read(ctx, goos, command, krxKeychainService, "credentials", krxSecretLimit, krxCallTimeout)
	switch {
	case errors.Is(err, keychain.ErrUnsupportedPlatform):
		return nil, &Error{Kind: "keychain_unsupported"}
	case errors.Is(err, keychain.ErrUnavailable):
		return nil, &Error{Kind: "keychain_unavailable"}
	}
	return raw, err
}

// DecodeCredentials accepts exactly one JSON object with schema_version and
// auth_key and returns a Config without a transport.
func DecodeCredentials(raw []byte) (Config, error) {
	invalid := &Error{Kind: "invalid_credentials"}
	if len(raw) == 0 || len(raw) > krxSecretLimit || !utf8.Valid(raw) {
		return Config{}, invalid
	}
	var schema, authKey string
	fields := map[string]*string{"schema_version": &schema, "auth_key": &authKey}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return Config{}, invalid
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil || seen[key] || dec.Decode(fields[key]) != nil {
			return Config{}, invalid
		}
		seen[key] = true
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || dec.Decode(new(any)) != io.EOF ||
		schema != "krx-openapi.v1" || !validAuthKey(authKey) {
		return Config{}, invalid
	}
	return Config{AuthKey: authKey}, nil
}

func validAuthKey(value string) bool {
	return len(value) <= 1024 && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}
