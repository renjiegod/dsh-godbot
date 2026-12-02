package update

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

const usage = `Usage:
  godbot update check  [--bin PATH] [--prerelease]
  godbot update apply  [--version V] [--bin PATH] [--prerelease]
  godbot update rollback [--bin PATH]
  godbot update status [--bin PATH]
GODBOT_HOME holds versions/; GODBOT_UPDATE_API replaces the GitHub API.
Exit codes: 0 done, 1 refused or nothing to do, 2 usage or I/O error.`

// Main runs `godbot update`. After apply or rollback the caller restarts the service.
func Main(args []string, version string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	command := args[0]
	flags := flag.NewFlagSet("update "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	bin := flags.String("bin", "", "the fixed executable path to replace")
	want := flags.String("version", "", "install this version instead of the newest")
	prerelease := flags.Bool("prerelease", strings.Contains(version, "-"), "include prerelease versions")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	cfg, err := Config{Bin: *bin, Prerelease: *prerelease}.Defaults(version)
	if err != nil {
		fmt.Fprintln(stderr, "godbot update:", err)
		return 2
	}
	ctx := context.Background()
	print := func(v any) {
		data, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(stdout, string(data))
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "godbot update:", err)
		if errors.Is(err, ErrRefused) {
			return 1
		}
		return 2
	}
	switch command {
	case "status":
		print(cfg.ReadState())
		return 0
	case "check":
		cand, err := cfg.Find(ctx, "")
		if err != nil {
			return fail(err)
		}
		report := map[string]any{"current": cfg.ReadState().Current, "available": false}
		if cand != nil {
			report["latest"] = cand.Version
			report["available"] = Newer(cand.Version, cfg.ReadState().Current)
		}
		print(report)
		return 0
	case "apply":
		cand, err := cfg.Find(ctx, *want)
		if err != nil {
			return fail(err)
		}
		current := cfg.ReadState().Current
		if cand == nil || (*want == "" && !Newer(cand.Version, current)) {
			print(map[string]any{"current": current, "installed": false})
			return 1
		}
		staged, err := cfg.stage(ctx, *cand)
		if err != nil {
			return fail(err)
		}
		state, err := cfg.activateStaged(staged, *want == "")
		if err != nil {
			return fail(err)
		}
		print(map[string]any{"installed": true, "from": current, "to": state.Current, "bin": state.Bin})
		return 0
	case "rollback":
		before := cfg.ReadState().Current
		state, err := cfg.Rollback(ctx)
		if err != nil {
			return fail(err)
		}
		print(map[string]any{"from": before, "to": state.Current, "bin": state.Bin})
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}
