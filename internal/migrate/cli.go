package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/secrets"
)

// DiscardVault records item names and drops their values: for a dry run over real
// data, where no secret may be written anywhere. With Path set, the names (only)
// persist there, so a resumed dry run still knows which items it put.
type DiscardVault struct {
	Path  string
	mu    sync.Mutex
	items map[string]bool
}

func (v *DiscardVault) load() {
	if v.items != nil {
		return
	}
	v.items = map[string]bool{}
	if v.Path == "" {
		return
	}
	if data, err := os.ReadFile(v.Path); err == nil {
		var names []string
		if json.Unmarshal(data, &names) == nil {
			for _, name := range names {
				v.items[name] = true
			}
		}
	}
}

func (v *DiscardVault) Put(item, _ string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.load()
	v.items[item] = true
	if v.Path == "" {
		return nil
	}
	names := make([]string, 0, len(v.items))
	for name := range v.items {
		names = append(names, name)
	}
	sort.Strings(names)
	data, _ := json.Marshal(names)
	return os.WriteFile(v.Path, data, 0o600)
}

func (v *DiscardVault) Has(item string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.load()
	return v.items[item], nil
}

const usage = `Usage:
  godbot migrate discover [--dsh-home DIR] [--share-home DIR]
  godbot migrate snapshot --out DIR [--profile web] [--dsh-home DIR] [--share-home DIR] [--allow-running]
  godbot migrate import --migration DIR --home DIR VAULT
  godbot migrate verify --migration DIR --home DIR VAULT [--seed N]
  godbot migrate check --migration DIR --home DIR [--seed N]
  godbot migrate preview --out DIR --dsh-home DIR --share-home DIR [--profile web]

VAULT is --runtime-vault (the encrypted vault used by godbot serve),
--vault-file FILE (an isolated test file), or --keychain SERVICE (a legacy
macOS login-keychain layout). check imports and verifies with values discarded.
Reports are JSON on stdout; they carry no secret values or message text.
Exit codes: 0 done, 1 blocking findings, 2 usage or I/O error.`

// Main runs `godbot migrate`.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet("migrate "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	home, _ := os.UserHomeDir()
	dshHome := flags.String("dsh-home", envOr("DSH_HOME", filepath.Join(home, ".dsh")), "")
	shareHome := flags.String("share-home", filepath.Join(home, ".local", "share", "dsh-godbot"), "")
	profile := flags.String("profile", "web", "")
	out := flags.String("out", "", "")
	allowRunning := flags.Bool("allow-running", false, "")
	migration := flags.String("migration", "", "")
	target := flags.String("home", "", "")
	vaultFile := flags.String("vault-file", "", "")
	keychain := flags.String("keychain", "", "")
	runtimeVault := flags.Bool("runtime-vault", false, "")
	seed := flags.Uint64("seed", uint64(time.Now().UnixNano()), "")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	ctx := context.Background()
	fail := func(err error) int {
		fmt.Fprintln(stderr, "godbot migrate "+command+": "+err.Error())
		return 2
	}
	vault := func() (Vault, error) {
		switch {
		case *vaultFile != "" && *keychain != "", *runtimeVault && (*vaultFile != "" || *keychain != ""):
			return nil, errors.New("choose one of --runtime-vault, --vault-file, and --keychain")
		case *runtimeVault:
			return secrets.RuntimeVault(*target), nil
		case *vaultFile != "":
			return &FileVault{Path: *vaultFile}, nil
		case *keychain != "":
			return KeychainVault{Service: *keychain}, nil
		}
		return nil, errors.New("a vault is required: --runtime-vault, --vault-file FILE, or --keychain SERVICE")
	}
	switch command {
	case "discover":
		profiles, err := Discover(*dshHome, *shareHome)
		if err != nil {
			return fail(err)
		}
		return emit(stdout, map[string]any{"dshHome": *dshHome, "profiles": profiles}, 0)
	case "snapshot":
		if *out == "" {
			return fail(errors.New("--out is required"))
		}
		src := Source{DshHome: *dshHome, ShareHome: *shareHome, Profile: *profile}
		teamDir, _, err := src.TeamDir()
		if err != nil {
			return fail(err)
		}
		if reasons := hostRunning(teamDir); len(reasons) > 0 && !*allowRunning {
			return fail(fmt.Errorf("the JS host looks alive (%v); stop it, or pass --allow-running to copy a moving source", reasons))
		}
		started := time.Now()
		manifest, err := Snapshot(src, *out)
		if err != nil {
			return fail(err)
		}
		var bytes int64
		for _, file := range manifest.Files {
			bytes += file.Bytes
		}
		return emit(stdout, map[string]any{"files": len(manifest.Files), "bytes": bytes, "folded": len(manifest.Folded),
			"hostRunning": manifest.HostRunning, "elapsed": time.Since(started).Round(time.Millisecond).String()}, 0)
	case "import", "verify", "check":
		if *migration == "" || *target == "" {
			return fail(errors.New("--migration and --home are required"))
		}
		var v Vault
		if command == "check" {
			// Item names only, beside the snapshot: a resumed check still knows them.
			v = &DiscardVault{Path: filepath.Join(*migration, "check-vault-names.json")}
		} else {
			var err error
			if v, err = vault(); err != nil {
				return fail(err)
			}
		}
		result := map[string]any{}
		if command != "verify" {
			started := time.Now()
			report, err := Import(ctx, *migration, *target, Options{Vault: v})
			if report != nil {
				result["import"] = report
				result["importElapsed"] = time.Since(started).Round(time.Millisecond).String()
			}
			if err != nil {
				emit(stdout, result, 0)
				return fail(err)
			}
		}
		if command != "import" {
			started := time.Now()
			verification, err := Verify(ctx, *migration, *target, v, *seed)
			if err != nil {
				return fail(err)
			}
			result["verify"] = verification
			result["verifyElapsed"] = time.Since(started).Round(time.Millisecond).String()
			result["seed"] = *seed
			if len(verification.Blocking) > 0 {
				return emit(stdout, result, 1)
			}
		}
		return emit(stdout, result, 0)
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func emit(w io.Writer, value any, code int) int {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return 2
	}
	fmt.Fprintln(w, string(data))
	return code
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
