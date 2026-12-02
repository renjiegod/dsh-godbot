package app

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPhoneReceiptFixtureIsolation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "godbot-phone-host-fixture", "host-fixture")
	account := filepath.Join(root, "account")
	workspace := filepath.Join(root, "dsh", "godbot", "web", "team-workspace")
	for _, dir := range []string{account, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", root)
	t.Setenv("HOME", account)
	path := filepath.Join(root, "phone-receipts.jsonl")
	t.Setenv(phoneReceiptPathEnv, path)
	t.Setenv(phoneReceiptEndpointsEnv, "hello,phone-remove")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := serveConfig{home: workspace, noOpen: true, writable: true, phoneRelay: "ws://127.0.0.1:48821/v1/link"}

	t.Setenv("GODBOT_TEST", "")
	if receipt, err := openTestPhoneReceipts(cfg, logger); receipt != nil || err != nil {
		t.Fatalf("default serve tried to record receipts: %v", err)
	}
	t.Setenv("GODBOT_TEST", "1")
	outside := filepath.Join(filepath.Dir(root), "outside.jsonl")
	t.Run("out of profile", func(t *testing.T) {
		t.Setenv(phoneReceiptPathEnv, outside)
		if receipt, err := openTestPhoneReceipts(cfg, logger); receipt != nil || err == nil {
			t.Fatalf("outside artifact was accepted: %v", err)
		}
	})
	t.Run("non-fixture profile", func(t *testing.T) {
		user := cfg
		user.home = account
		if receipt, err := openTestPhoneReceipts(user, logger); receipt != nil || err == nil {
			t.Fatalf("non-fixture profile was accepted: %v", err)
		}
	})
	t.Run("implicit or external relay", func(t *testing.T) {
		for _, relay := range []string{"", "ws://example.invalid:4321/v1/link", "ws://127.0.0.1:0/v1/link", "ws://127.0.0.1:48821/v1/link?test=1"} {
			untrusted := cfg
			untrusted.phoneRelay = relay
			if receipt, err := openTestPhoneReceipts(untrusted, logger); receipt != nil || err == nil {
				t.Fatalf("relay %q was accepted: %v", relay, err)
			}
		}
	})
	t.Run("unknown or malformed endpoint names", func(t *testing.T) {
		t.Setenv(phoneReceiptEndpointsEnv, "hello,secret\n")
		if receipt, err := openTestPhoneReceipts(cfg, logger); receipt != nil || err == nil {
			t.Fatalf("malformed endpoint vocabulary was accepted: %v", err)
		}
	})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected startup left an artifact: %v", err)
	}
	receipt, err := openTestPhoneReceipts(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer receipt.file.Close()
	receipt.record("hello", true, "unexpected-success-text")
	receipt.record("phone-remove", false, "bot/refused")
	receipt.record("phone-remove", false, "secret-dynamic-error")
	receipt.record("private-custom-value", true, "")
	receipt.record("", false, "bot/invalid")
	rows, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`{"endpoint":"hello","ok":true}`,
		`{"endpoint":"phone-remove","ok":false,"code":"bot/refused"}`,
		`{"endpoint":"phone-remove","ok":false,"code":"other"}`,
		"",
	}, "\n")
	if string(rows) != want {
		t.Fatalf("receipt contains unexpected fields: %s", rows)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Mode().Perm() != 0o600 {
		t.Fatalf("receipt mode was %v", stat.Mode())
	}
	if reuse, err := openTestPhoneReceipts(cfg, logger); reuse != nil || err == nil {
		t.Fatalf("receipt was reused: %v", err)
	}
}
