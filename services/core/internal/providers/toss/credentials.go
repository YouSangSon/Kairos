package toss

import (
	"bytes"
	"context"
	"encoding/base64"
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
	tossKeychainService = "com.omni-folio.toss.readonly.v1"
	tossSecretLimit     = 8192
)

// ReadSecret returns the raw Keychain record. Callers decode it with
// DecodeCredentials and clear both the raw bytes and the alias key.
func ReadSecret(ctx context.Context) ([]byte, error) {
	return readTossKeychain(ctx, runtime.GOOS, exec.CommandContext)
}

func readTossKeychain(ctx context.Context, goos string, command keychain.Command) ([]byte, error) {
	raw, err := keychain.Read(ctx, goos, command, tossKeychainService, "credentials", tossSecretLimit, tossCallTimeout)
	switch {
	case errors.Is(err, keychain.ErrUnsupportedPlatform):
		return nil, &TossError{Kind: "keychain_unsupported"}
	case errors.Is(err, keychain.ErrUnavailable):
		return nil, &TossError{Kind: "keychain_unavailable"}
	}
	return raw, err
}

// DecodeCredentials accepts exactly one JSON object with the four documented
// fields and returns a Config without a transport. The alias key must be the
// canonical standard Base64 form of 32 bytes.
func DecodeCredentials(raw []byte) (Config, error) {
	invalid := &TossError{Kind: "invalid_credentials"}
	if len(raw) == 0 || len(raw) > tossSecretLimit || !utf8.Valid(raw) {
		return Config{}, invalid
	}
	var schema, clientID, clientSecret, alias string
	fields := map[string]*string{"schema_version": &schema, "client_id": &clientID, "client_secret": &clientSecret, "alias_key_base64": &alias}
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
		schema != "toss-read.v1" || !validTossKey(clientID) || !validTossKey(clientSecret) {
		return Config{}, invalid
	}
	aliasKey, err := base64.StdEncoding.Strict().DecodeString(alias)
	if err != nil || len(aliasKey) != 32 || base64.StdEncoding.EncodeToString(aliasKey) != alias {
		clear(aliasKey)
		return Config{}, invalid
	}
	return Config{ClientID: clientID, ClientSecret: clientSecret, AliasKey: aliasKey}, nil
}

func validTossKey(value string) bool {
	return len(value) <= 1024 && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}
