package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/renjiegod/godbot/internal/migrate"
)

var previewProfile = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// migrationPreview runs a verified, read-only staged home on a new loopback
// port. The source host and installed services are outside this command.
func migrationPreview(args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("migrate preview", flag.ContinueOnError)
	flags.SetOutput(stderr)
	out := flags.String("out", "", "new directory for the snapshot and staged home")
	dshHome := flags.String("dsh-home", "", "source DSH home")
	shareHome := flags.String("share-home", "", "source Godbot share directory")
	profile := flags.String("profile", "web", "source DSH profile")
	closeWithInput := flags.Bool("close-with-stdin", false, "stop the preview when the parent closes stdin")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "godbot migrate preview:", err)
		return 2
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*out) || !filepath.IsAbs(*dshHome) || !filepath.IsAbs(*shareHome) || !previewProfile.MatchString(*profile) {
		return fail(errors.New("--out, --dsh-home and --share-home require absolute paths and --profile requires a profile name"))
	}
	// Resolve physical paths so a staging parent cannot be a symlink into the
	// source. Snapshot walks data trees and must never copy a snapshot of itself.
	parent, err := filepath.EvalSymlinks(filepath.Dir(*out))
	if err != nil {
		return fail(errors.New("the staging parent directory does not exist"))
	}
	staging := filepath.Join(parent, filepath.Base(*out))
	for _, source := range []string{*dshHome, *shareHome} {
		physical, err := filepath.EvalSymlinks(source)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(errors.New("the source directory could not be resolved"))
		}
		if physical == "" {
			physical = filepath.Clean(source)
		}
		rel, err := filepath.Rel(physical, staging)
		if err != nil || rel == "." || filepath.IsLocal(rel) {
			return fail(errors.New("the staging directory must be outside both source trees"))
		}
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return fail(errors.New("the staging directory could not be created as a new directory"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *closeWithInput {
		go func() {
			_, _ = io.Copy(io.Discard, stdin)
			stop()
		}()
	}
	source := migrate.Source{DshHome: *dshHome, ShareHome: *shareHome, Profile: *profile}
	team, _, err := source.TeamDir()
	if err != nil {
		return fail(errors.New("the source profile does not contain a Godbot workspace"))
	}
	if info, err := os.Lstat(filepath.Join(team, "migration-readings.json")); err != nil || !info.Mode().IsRegular() {
		return fail(errors.New("export migration readings from the source profile before previewing it"))
	}
	snapshot := filepath.Join(staging, "migration")
	if _, err := migrate.Snapshot(source, snapshot); err != nil {
		return fail(errors.New("the source snapshot failed"))
	}
	home := filepath.Join(staging, "home")
	vault := &migrate.DiscardVault{}
	if _, err := migrate.Import(ctx, snapshot, home, migrate.Options{Vault: vault}); err != nil {
		return fail(errors.New("the staged import failed"))
	}
	report, err := migrate.Verify(ctx, snapshot, home, vault, 1)
	if err != nil {
		return fail(errors.New("verification of the staged import could not complete"))
	}
	if report.Checks["bridgeReadings"] == 0 && len(report.Blocking) == 0 {
		report.Blocking = append(report.Blocking, "bridge-readings-missing")
	}
	if err := json.NewEncoder(stdout).Encode(map[string]any{"type": "migration-preview", "verification": report}); err != nil {
		return fail(err)
	}
	if len(report.Blocking) > 0 {
		return 1
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	if err := serve(ctx, serveConfig{home: home, listen: defaultListen, noOpen: true}, version, stdout, logger); err != nil && ctx.Err() == nil {
		return fail(errors.New("the read-only preview could not start"))
	}
	return 0
}
