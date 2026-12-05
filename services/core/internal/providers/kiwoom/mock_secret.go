package kiwoom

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

const kiwoomMockSecretLimit = 8192

type MockCredentials struct {
	SchemaVersion  string `json:"schema_version"`
	AppKey         string `json:"app_key"`
	SecretKey      string `json:"secret_key"`
	AliasKeyBase64 string `json:"alias_key_base64"`
	AccountNumber  string `json:"account_number"`
}

func DecodeMockCredentials(raw []byte) (*MockCredentials, []byte, error) {
	invalid := errors.New("kiwoom mock credential record is invalid")
	if len(raw) == 0 || len(raw) > kiwoomMockSecretLimit || !utf8.Valid(raw) {
		return nil, nil, invalid
	}
	var value MockCredentials
	fields := map[string]*string{
		"schema_version": &value.SchemaVersion, "app_key": &value.AppKey, "secret_key": &value.SecretKey,
		"alias_key_base64": &value.AliasKeyBase64, "account_number": &value.AccountNumber,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, nil, invalid
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil || seen[key] || dec.Decode(fields[key]) != nil {
			return nil, nil, invalid
		}
		seen[key] = true
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || len(seen) != len(fields) {
		return nil, nil, invalid
	}
	if dec.Decode(new(any)) != io.EOF || value.SchemaVersion != "kiwoom-mock-read.v1" ||
		!validKiwoomMockKey(value.AppKey) || !validKiwoomMockKey(value.SecretKey) || !kiwoomAccountPattern.MatchString(value.AccountNumber) {
		return nil, nil, invalid
	}
	aliasKey, err := base64.StdEncoding.Strict().DecodeString(value.AliasKeyBase64)
	if err != nil || len(aliasKey) != 32 || base64.StdEncoding.EncodeToString(aliasKey) != value.AliasKeyBase64 {
		clear(aliasKey)
		return nil, nil, invalid
	}
	return &value, aliasKey, nil
}

func validKiwoomMockKey(value string) bool {
	if len(value) == 0 || len(value) > 1024 || strings.TrimSpace(value) == "" {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

func ReadMockSecret(ctx context.Context) ([]byte, error) {
	return readKiwoomMockKeychain(ctx, runtime.GOOS, exec.CommandContext)
}

func readKiwoomMockKeychain(ctx context.Context, goos string, command keychain.Command) ([]byte, error) {
	raw, err := keychain.Read(ctx, goos, command, "com.omni-folio.kiwoom.mock.readonly.v1", "credentials", kiwoomMockSecretLimit, kiwoomCallTimeout)
	switch {
	case errors.Is(err, keychain.ErrUnsupportedPlatform):
		return nil, errors.New("kiwoom mock sync requires macOS Keychain")
	case errors.Is(err, keychain.ErrUnavailable):
		return nil, errors.New("kiwoom mock Keychain record is unavailable")
	}
	return raw, err
}
