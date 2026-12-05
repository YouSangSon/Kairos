package krx

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

const syntheticAuthKey = "synthetic-krx-auth-key-never-print"

func krxSecretRecord(fields ...string) []byte {
	return []byte("{" + strings.Join(fields, ",") + "}")
}

var validKRXRecord = krxSecretRecord(`"schema_version":"krx-openapi.v1"`, `"auth_key":"`+syntheticAuthKey+`"`)

func TestKRXDecodeCredentialsAcceptsTheDocumentedRecord(t *testing.T) {
	config, err := DecodeCredentials(validKRXRecord)
	if err != nil {
		t.Fatal(err)
	}
	if config.AuthKey != syntheticAuthKey || config.Transport != nil || config.Now != nil {
		t.Fatalf("decoded config = %+v", config)
	}
	if _, err := NewClient(config); err != nil {
		t.Fatalf("decoded config does not build a client: %v", err)
	}
}

func TestKRXDecodeCredentialsRejectsMalformedRecords(t *testing.T) {
	schema := `"schema_version":"krx-openapi.v1"`
	cases := map[string][]byte{
		"empty":             {},
		"oversized":         append(append([]byte(nil), validKRXRecord...), bytes.Repeat([]byte(" "), krxSecretLimit)...),
		"invalid utf8":      append([]byte(`{"auth_key":"`), 0xff, '"', '}'),
		"not an object":     []byte(`["krx-openapi.v1"]`),
		"missing key":       krxSecretRecord(schema),
		"missing schema":    krxSecretRecord(`"auth_key":"` + syntheticAuthKey + `"`),
		"unknown field":     krxSecretRecord(schema, `"auth_key":"`+syntheticAuthKey+`"`, `"account":"1"`),
		"duplicate field":   krxSecretRecord(schema, `"auth_key":"`+syntheticAuthKey+`"`, `"auth_key":"other"`),
		"trailing value":    append(append([]byte(nil), validKRXRecord...), []byte(` {}`)...),
		"wrong schema":      krxSecretRecord(`"schema_version":"krx-openapi.v2"`, `"auth_key":"`+syntheticAuthKey+`"`),
		"number key":        krxSecretRecord(schema, `"auth_key":123`),
		"null key":          krxSecretRecord(schema, `"auth_key":null`),
		"blank key":         krxSecretRecord(schema, `"auth_key":"   "`),
		"control in key":    krxSecretRecord(schema, `"auth_key":"`+syntheticAuthKey+`\n"`),
		"key over 1024":     krxSecretRecord(schema, `"auth_key":"`+strings.Repeat("k", 1025)+`"`),
		"unterminated JSON": validKRXRecord[:len(validKRXRecord)-1],
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			config, err := DecodeCredentials(raw)
			assertKRXErrorKind(t, err, "invalid_credentials")
			if config.AuthKey != "" || strings.Contains(err.Error(), syntheticAuthKey) {
				t.Fatalf("rejected record leaked values: %+v %v", config, err)
			}
		})
	}
	if _, err := DecodeCredentials(krxSecretRecord(schema, `"auth_key":"`+strings.Repeat("k", 1024)+`"`)); err != nil {
		t.Fatalf("1024-byte key rejected: %v", err)
	}
}

func TestKRXKeychainReadsOnlyTheFixedItem(t *testing.T) {
	var child *exec.Cmd
	raw, err := readKRXKeychain(context.Background(), "darwin", func(ctx context.Context, path string, args ...string) *exec.Cmd {
		if path != "/usr/bin/security" || !reflect.DeepEqual(args, []string{"find-generic-password", "-s", "com.omni-folio.krx.openapi.v1", "-a", "credentials", "-w"}) {
			t.Fatal("KRX Keychain invocation changed or included secret arguments")
		}
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKRXKeychainSubprocessHelper$")
		child.Env = append(os.Environ(), "OMNI_KRX_SECRET_HELPER=valid")
		return child
	})
	if err != nil || child == nil || child.ProcessState == nil || !bytes.Equal(raw, validKRXRecord) {
		t.Fatalf("synthetic KRX Keychain record = %q, %v", raw, err)
	}
	_, err = readKRXKeychain(context.Background(), "darwin", func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKRXKeychainSubprocessHelper$")
		child.Env = append(os.Environ(), "OMNI_KRX_SECRET_HELPER=failure")
		return child
	})
	assertKRXErrorKind(t, err, "keychain_unavailable")
	assertNoLeak(t, err.Error(), syntheticAuthKey)
	called := false
	_, err = readKRXKeychain(context.Background(), "linux", func(context.Context, string, ...string) *exec.Cmd { called = true; return nil })
	assertKRXErrorKind(t, err, "keychain_unsupported")
	if called {
		t.Fatal("unsupported OS started a subprocess")
	}
}

func TestKRXKeychainSubprocessHelper(t *testing.T) {
	switch os.Getenv("OMNI_KRX_SECRET_HELPER") {
	case "valid":
		os.Stdout.Write(validKRXRecord)
		os.Exit(0)
	case "failure":
		os.Stderr.WriteString("synthetic-private-stderr " + syntheticAuthKey)
		os.Exit(1)
	}
}
