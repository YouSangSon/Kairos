package toss

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

var syntheticTossAlias = base64.StdEncoding.EncodeToString(syntheticAliasKey)

func tossSecretRecord(fields map[string]string) []byte {
	var parts []string
	for _, key := range []string{"schema_version", "client_id", "client_secret", "alias_key_base64"} {
		if value, ok := fields[key]; ok {
			parts = append(parts, `"`+key+`":`+value)
		}
	}
	return []byte("{" + strings.Join(parts, ",") + "}")
}

func validTossSecretFields() map[string]string {
	return map[string]string{
		"schema_version": `"toss-read.v1"`, "client_id": `"` + syntheticClientID + `"`,
		"client_secret": `"` + syntheticClientSecret + `"`, "alias_key_base64": `"` + syntheticTossAlias + `"`,
	}
}

func TestTossDecodeCredentialsAcceptsTheDocumentedRecord(t *testing.T) {
	config, err := DecodeCredentials(tossSecretRecord(validTossSecretFields()))
	if err != nil {
		t.Fatal(err)
	}
	if config.ClientID != syntheticClientID || config.ClientSecret != syntheticClientSecret || !bytes.Equal(config.AliasKey, syntheticAliasKey) ||
		config.Transport != nil || config.Now != nil {
		t.Fatalf("decoded config = %+v", config)
	}
	if _, err := NewClient(config); err != nil {
		t.Fatalf("decoded config does not build a client: %v", err)
	}
}

func TestTossDecodeCredentialsRejectsMalformedRecords(t *testing.T) {
	with := func(key, value string) []byte {
		fields := validTossSecretFields()
		if value == "" {
			delete(fields, key)
		} else {
			fields[key] = value
		}
		return tossSecretRecord(fields)
	}
	valid := tossSecretRecord(validTossSecretFields())
	cases := map[string][]byte{
		"empty":               {},
		"oversized":           append(append([]byte(nil), valid...), bytes.Repeat([]byte(" "), tossSecretLimit)...),
		"invalid utf8":        append([]byte(`{"client_id":"`), 0xff, '"', '}'),
		"not an object":       []byte(`["toss-read.v1"]`),
		"missing secret":      with("client_secret", ""),
		"unknown field":       append(valid[:len(valid)-1], []byte(`,"account_number":"1"}`)...),
		"duplicate field":     append(valid[:len(valid)-1], []byte(`,"client_id":"other"}`)...),
		"trailing value":      append(append([]byte(nil), valid...), []byte(` {}`)...),
		"wrong schema":        with("schema_version", `"toss-read.v2"`),
		"number id":           with("client_id", `123`),
		"blank id":            with("client_id", `"   "`),
		"control in secret":   with("client_secret", `"secret\u0000"`),
		"long secret":         with("client_secret", `"`+strings.Repeat("s", 1025)+`"`),
		"short alias":         with("alias_key_base64", `"`+base64.StdEncoding.EncodeToString(make([]byte, 31))+`"`),
		"unpadded alias":      with("alias_key_base64", `"`+strings.TrimRight(syntheticTossAlias, "=")+`"`),
		"url alphabet alias":  with("alias_key_base64", `"`+base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{0xfb}, 32))+`"`),
		"non canonical alias": with("alias_key_base64", `"`+syntheticTossAlias[:len(syntheticTossAlias)-2]+`B=`+`"`),
		"null alias":          with("alias_key_base64", `null`),
		"wrapped alias":       with("alias_key_base64", `"`+syntheticTossAlias[:20]+`\n`+syntheticTossAlias[20:]+`"`),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			config, err := DecodeCredentials(raw)
			assertTossErrorKind(t, err, "invalid_credentials")
			if config.ClientSecret != "" || config.AliasKey != nil || strings.Contains(err.Error(), syntheticClientSecret) {
				t.Fatalf("rejected record leaked values: %+v %v", config, err)
			}
		})
	}
}

func TestTossKeychainReadsOnlyTheFixedItem(t *testing.T) {
	var child *exec.Cmd
	raw, err := readTossKeychain(context.Background(), "darwin", func(ctx context.Context, path string, args ...string) *exec.Cmd {
		if path != "/usr/bin/security" || !reflect.DeepEqual(args, []string{"find-generic-password", "-s", "com.omni-folio.toss.readonly.v1", "-a", "credentials", "-w"}) {
			t.Fatal("Toss Keychain invocation changed or included secret arguments")
		}
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTossKeychainSubprocessHelper$")
		child.Env = append(os.Environ(), "OMNI_TOSS_SECRET_HELPER=valid")
		return child
	})
	if err != nil || child == nil || child.ProcessState == nil || !bytes.Equal(raw, tossSecretRecord(validTossSecretFields())) {
		t.Fatalf("synthetic Toss Keychain record = %q, %v", raw, err)
	}
	_, err = readTossKeychain(context.Background(), "darwin", func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTossKeychainSubprocessHelper$")
		child.Env = append(os.Environ(), "OMNI_TOSS_SECRET_HELPER=failure")
		return child
	})
	assertTossErrorKind(t, err, "keychain_unavailable")
	called := false
	_, err = readTossKeychain(context.Background(), "linux", func(context.Context, string, ...string) *exec.Cmd { called = true; return nil })
	assertTossErrorKind(t, err, "keychain_unsupported")
	if called {
		t.Fatal("unsupported OS started a subprocess")
	}
}

func TestTossKeychainSubprocessHelper(t *testing.T) {
	switch os.Getenv("OMNI_TOSS_SECRET_HELPER") {
	case "valid":
		os.Stdout.Write(tossSecretRecord(validTossSecretFields()))
		os.Exit(0)
	case "failure":
		os.Stderr.WriteString("synthetic-private-stderr " + syntheticClientSecret)
		os.Exit(1)
	}
}
