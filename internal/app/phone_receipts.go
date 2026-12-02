package app

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	phoneReceiptPathEnv      = "GODBOT_TEST_PHONE_RECEIPTS"
	phoneReceiptEndpointsEnv = "GODBOT_TEST_PHONE_RECEIPT_ENDPOINTS"
)

var testEndpointName = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

type testPhoneReceipts struct {
	file      *os.File
	endpoints map[string]bool
	logger    *slog.Logger
	warnOnce  sync.Once
}

// openTestPhoneReceipts only recognizes the disposable E2E host layout. The
// explicit relay override pins the phone transport to a local test relay
// regardless of settings in the staged home. Nothing goes to the host logs.
func openTestPhoneReceipts(cfg serveConfig, logger *slog.Logger) (*testPhoneReceipts, error) {
	path := os.Getenv(phoneReceiptPathEnv)
	if path == "" || os.Getenv("GODBOT_TEST") != "1" {
		return nil, nil
	}
	if !cfg.noOpen || !cfg.writable || cfg.managedReady != nil || !testPhoneRelay(cfg.phoneRelay) {
		return nil, errors.New("test phone receipts require a foreground fixture host with an explicit loopback relay")
	}
	root := fixtureProfileDir(cfg.home)
	if root == "" || !filepath.IsAbs(path) || filepath.Ext(path) != ".jsonl" ||
		evalAbsolute(filepath.Dir(path)) != root {
		return nil, errors.New("test phone receipts require a new JSONL artifact in the isolated E2E host directory")
	}
	endpoints, err := testPhoneEndpoints(os.Getenv(phoneReceiptEndpointsEnv))
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	file, err := dir.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	return &testPhoneReceipts{file: file, endpoints: endpoints, logger: logger}, nil
}

func fixtureProfileDir(home string) string {
	root := evalAbsolute(os.Getenv("TMPDIR"))
	if root == "" || !strings.HasPrefix(filepath.Base(root), "host-") {
		return ""
	}
	scratch := filepath.Base(filepath.Dir(root))
	if !strings.HasPrefix(scratch, "godbot-e2e-") && !strings.HasPrefix(scratch, "godbot-phone-host-") {
		return ""
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return ""
	}
	if evalAbsolute(home) != filepath.Join(root, "dsh", "godbot", "web", "team-workspace") ||
		evalAbsolute(os.Getenv("HOME")) != filepath.Join(root, "account") {
		return ""
	}
	return root
}

func evalAbsolute(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	path, _ = filepath.EvalSymlinks(path)
	return path
}

func testPhoneRelay(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Path != "/v1/link" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	port, portErr := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && ip.IsLoopback() && ip.Zone() == "" && portErr == nil && port > 0
}

// The fixture supplies the frozen endpoint vocabulary. An arbitrary string
// provided as an endpoint by a phone is never written to the artifact.
func testPhoneEndpoints(raw string) (map[string]bool, error) {
	if raw == "" || len(raw) > 16<<10 {
		return nil, errors.New("test phone receipts require the fixture's endpoint allowlist")
	}
	endpoints := map[string]bool{}
	for _, name := range strings.Split(raw, ",") {
		if len(name) > 64 || !testEndpointName.MatchString(name) {
			return nil, errors.New("invalid test phone receipt endpoint allowlist")
		}
		endpoints[name] = true
	}
	return endpoints, nil
}

func (r *testPhoneReceipts) record(endpoint string, ok bool, code string) {
	if !r.endpoints[endpoint] {
		return
	}
	if ok {
		code = ""
	} else {
		switch code {
		case "bot/browser-off", "bot/busy", "bot/error", "bot/forbidden", "bot/internal", "bot/invalid",
			"bot/migration-busy", "bot/not-found", "bot/read-only", "bot/refused", "bot/stale", "bot/unavailable":
		default:
			code = "other"
		}
	}
	line, _ := json.Marshal(struct {
		Endpoint string `json:"endpoint"`
		OK       bool   `json:"ok"`
		Code     string `json:"code,omitempty"`
	}{endpoint, ok, code})
	// One Write per JSONL row keeps concurrent requests from mixing records.
	if _, err := r.file.Write(append(line, '\n')); err != nil {
		r.warnOnce.Do(func() { r.logger.Warn("could not write a test phone RPC receipt") })
	}
}
