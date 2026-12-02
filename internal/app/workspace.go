package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	_ "modernc.org/sqlite"
)

func openReadDB(ctx context.Context, home, name string) (*sql.DB, error) {
	path := filepath.Join(home, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", name)
	}
	location := url.URL{Scheme: "file", Path: path}
	params := url.Values{"mode": {"ro"}, "_pragma": {"query_only(ON)", "busy_timeout(3000)"}}
	location.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", location.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s read-only: %w", name, err)
	}
	return db, nil
}

func openWorkspace(ctx context.Context, home, version string, diagnostics *team.Diagnostics, publish func(string, any) error, phone team.PhoneLink) (*team.Service, func(), error) {
	dir, err := os.OpenRoot(home)
	if err != nil {
		return nil, nil, err
	}
	db, err := openReadDB(ctx, home, store.MainDB)
	if err != nil {
		dir.Close()
		return nil, nil, err
	}
	history, err := openReadDB(ctx, home, store.HistoryDB)
	if err != nil {
		if db != nil {
			db.Close()
		}
		dir.Close()
		return nil, nil, err
	}
	closeWorkspace := func() {
		if history != nil {
			history.Close()
		}
		if db != nil {
			db.Close()
		}
		dir.Close()
	}
	config := teamConfig(ctx, version, diagnostics, publish, phone)
	service := team.NewService(team.NewRepository(&store.Home{Dir: home, Main: db, History: history}, dir), config)
	if _, err := service.FeedHello(ctx); err != nil {
		closeWorkspace()
		return nil, nil, err
	}
	return service, closeWorkspace, nil
}

// teamConfig is the team service's configuration shared by both modes.
func teamConfig(ctx context.Context, version string, diagnostics *team.Diagnostics, publish func(string, any) error, phone team.PhoneLink) team.Config {
	config := team.Config{Context: ctx, Version: version, BuildID: buildID(version), ClientSHA256: httpapi.AssetsHash(), Publish: publish,
		External:           team.ExternalReads{RepoStarsURL: "https://api.github.com/repos/renjiegod/godbot"},
		DisableUpdateCheck: os.Getenv("GODBOT_UPDATE_CHECK") == "0",
		KeyPresent:         func(ref string) bool { return ref == "DEEPSEEK_API_KEY" && os.Getenv(ref) != "" },
		Diagnostics:        diagnostics, OS: team.NodeOS(runtime.GOOS, runtime.GOARCH, team.KernelRelease()),
		Phone: phone}
	if os.Getenv("GODBOT_TEST") == "1" {
		config.TestHooks = true
		config.BrowserViews = os.Getenv("GODBOT_TEST_BROWSER") == "1"
		config.External.RepoStarsURL = loopbackFixtureURL(os.Getenv("GODBOT_TEST_REPO_STARS_URL"))
		config.ResolvePath = fixtureWorkspace(os.Getenv("GODBOT_TEST_WORKSPACE_FROM"), os.Getenv("GODBOT_TEST_WORKSPACE_TO"))
		if clock := testEpochClock(); clock != nil {
			config.Now = clock
		}
		if ms, err := strconv.ParseInt(os.Getenv("GODBOT_TEST_CLOCK_MS"), 10, 64); err == nil && ms > 0 {
			config.Now = func() time.Time { return time.UnixMilli(ms) }
		}
	}
	return config
}

// testEpochClock is the e2e fixture clock (test/e2e/fixture-clock.mjs, which moved
// the JS host's Date.now): with GODBOT_TEST=1, GODBOT_E2E_EPOCH (milliseconds since
// the Unix epoch) makes the host's clock start at that instant and run on from it,
// so a case crosses UTC billing windows without touching the system clock. Nil
// outside the test seam.
func testEpochClock() func() time.Time {
	if os.Getenv("GODBOT_TEST") != "1" {
		return nil
	}
	ms, err := strconv.ParseFloat(os.Getenv("GODBOT_E2E_EPOCH"), 64)
	if err != nil || !(ms > 0) || ms > 8.64e15 {
		return nil
	}
	epoch := time.UnixMilli(int64(ms))
	installed := time.Now()
	return func() time.Time { return epoch.Add(time.Since(installed)) }
}

func loopbackFixtureURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Scheme != "http" {
		return ""
	}
	if _, err := loopbackAddress(u.Host); err != nil {
		return ""
	}
	return u.String()
}

func fixtureWorkspace(original, mirror string) func(string) string {
	if !filepath.IsAbs(original) || !filepath.IsAbs(mirror) {
		return nil
	}
	// On macOS the captured Session may call a temp directory /private/var
	// while the launcher records /var. The rest of the stored path stays exact.
	withoutAlias := func(path string) string {
		if runtime.GOOS == "darwin" && strings.HasPrefix(path, "/private/var/") {
			return strings.TrimPrefix(path, "/private")
		}
		return path
	}
	origin := withoutAlias(filepath.Clean(original))
	return func(location string) string {
		if !filepath.IsAbs(location) {
			return location
		}
		rel, err := filepath.Rel(origin, withoutAlias(filepath.Clean(location)))
		if err != nil || !filepath.IsLocal(rel) {
			return location
		}
		return filepath.Join(mirror, rel)
	}
}

var revision string

func buildID(fallback string) string {
	if revision != "" {
		return revision
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	return fallback
}
