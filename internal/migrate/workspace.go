package migrate

//lint:file-ignore ST1005 workspace archive errors keep the JS command's messages (src/host/workspace-archive.js)

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/nodecompat"
	"github.com/renjiegod/godbot/internal/store"
)

// `godbot workspace backup|restore|recover|rollback`: Godbot 0.2.71's
// workspaceCommand (src/host/workspace-archive.js) over a Go home. --home names the
// Godbot home (GODBOT_HOME); the bundle is the JS one (ArchiveFormat), so a JS
// profile's backup restores here and this backup restores into a JS profile.
//
// What a restore replaces is what the JS restore replaced: the team state, the
// records and board, the usage ledger and execution history, the Bot sessions of
// the old team, the team directory's trees (memory, ledger, skills, the work
// folder, …) and its settings documents. The home's model configuration,
// credentials, vault and the profile's settings (provider accounts, phone,
// sandbox) stay, as the dsh profile's did. Every replaced file is renamed aside
// and listed in .godbot-restore.json, so `rollback` puts the home back and
// `recover` finishes or undoes an interrupted restore.

// managed are the team directory's entries a bundle carries (donorFiles).
var managed = map[string]bool{"memory": true, "ledger": true, "handoff-results": true, "avatars": true, "workspace": true,
	"group-lines": true, "group-logs": true, "skills": true, "usage.sqlite": true, "execution.sqlite": true}

// managedTrees are the managed entries that are folders of the home.
var managedTrees = []string{"avatars", "group-lines", "group-logs", "handoff-results", "ledger", "memory", "skills", "workspace"}

// teamTrees are the other folders the team directory held (the import copies them
// into the home): a restore sets them aside, as the JS restore replaced the whole
// team directory.
var teamTrees = map[string]bool{"learning": true, "browser-profiles": true, "side": true, "btw": true, "im": true}

// teamSettings are the settings documents that were files of the team directory.
var teamSettings = []string{"inflight", "ocr", "secrets", "update-settings", "update"}

// credentialCollections never leave the machine.
var credentialCollections = map[string]bool{"automationGrants": true, "automationHooks": true, "automationSettings": true,
	"humanInvites": true, "humanSessions": true}

const journalName = ".godbot-restore.json"

var profileName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

var workspaceOptions = map[string]nodecompat.Option{
	"home": {String: true}, "profile": {String: true, Default: ptr("web")}, "state-dir": {String: true},
	"file": {String: true}, "password-file": {String: true}, "map": {String: true, Multiple: true},
}

func ptr(s string) *string { return &s }

// WorkspaceCommand runs `godbot workspace <verb> …` and returns the JSON result.
func WorkspaceCommand(argv []string) (any, error) {
	verb := ""
	if len(argv) > 0 {
		verb = argv[0]
	}
	switch verb {
	case "backup", "restore", "recover", "rollback":
	default:
		return nil, errors.New("Use workspace backup|restore|recover|rollback --home GODBOT_HOME [--profile web] [--file ARCHIVE --password-file FILE] [--map OLD=NEW]")
	}
	v, _, err := nodecompat.ParseArgs(argv[1:], workspaceOptions, false)
	if err != nil {
		return nil, err
	}
	homeArg, _ := v.Str("home")
	profile, _ := v.Str("profile")
	if homeArg == "" || !filepath.IsAbs(homeArg) || !profileName.MatchString(profile) {
		return nil, errors.New("Supply an absolute --home and a valid profile")
	}
	home, err := nodecompat.Realpath(homeArg)
	if err != nil {
		return nil, err
	}
	if stateDir, ok := v.Str("state-dir"); ok {
		if home, err = nodecompat.Realpath(stateDir); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(home, store.MainDB)); err != nil {
		return nil, errors.New("Initialize this Godbot home before using workspace backup/restore")
	}
	release, err := lockHome(filepath.Join(home, "godbot.lock"))
	if err != nil {
		return nil, errors.New("Stop this Godbot Host before backup or restore")
	}
	defer release()
	ctx := context.Background()
	recovered, err := checkJournal(ctx, home, verb == "rollback")
	if err != nil {
		return nil, err
	}
	if verb == "recover" || verb == "rollback" {
		if recovered == "" {
			recovered = "clean"
		}
		return jsvalue.Obj("state", recovered), nil
	}
	file, hasFile := v.Str("file")
	passwordFile, hasPassword := v.Str("password-file")
	if !hasFile || file == "" || !hasPassword || passwordFile == "" {
		return nil, errors.New("Provide --file and --password-file")
	}
	passwordPath, _ := filepath.Abs(passwordFile)
	secret, err := regular(passwordPath)
	if err != nil {
		return nil, err
	}
	// .toString().replace(/\r?\n$/, ''): one line end goes.
	password := strings.ToValidUTF8(string(secret), "\ufffd")
	if strings.HasSuffix(password, "\r\n") {
		password = password[:len(password)-2]
	} else if strings.HasSuffix(password, "\n") {
		password = password[:len(password)-1]
	}
	if password == "" {
		return nil, errors.New("Backup password is empty")
	}
	out, _ := filepath.Abs(file)
	if verb == "backup" {
		return backupHome(ctx, home, profile, out, password)
	}
	var mappings []pathPair
	for _, item := range v.Lists["map"] {
		i := strings.Index(item, "=")
		if i < 1 || !filepath.IsAbs(item[:i]) || !filepath.IsAbs(item[i+1:]) {
			return nil, errors.New("Each --map must specify two absolute paths FROM=TO")
		}
		to, err := nodecompat.Realpath(item[i+1:])
		if err != nil {
			return nil, err
		}
		mappings = append(mappings, pathPair{filepath.Clean(item[:i]), to})
	}
	return restoreHome(ctx, home, out, password, mappings)
}

// regular reads a file that must be a regular file (not a link or a folder).
func regular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nodecompat.FSError(err, "lstat", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Backup member is not a regular file: %s", path)
	}
	return nodecompat.ReadFile(path)
}

// layout is how a Go home reads in the JS archive's terms: the team directory
// (the home itself), the profile folder and the DSH home. A home kept where a JS
// profile kept its team directory (<dsh>/godbot/<profile>/team-workspace, as the
// e2e driver lays one out) maps one to one; any other home stands for all three.
type layout struct {
	teamHome, teamDirectory, dir, dshHome string
}

func layoutOf(home string) layout {
	base := filepath.Base(home)
	if base != "team-workspace" && base != "ds-bot" {
		return layout{teamHome: home, teamDirectory: "team-workspace", dir: home, dshHome: home}
	}
	dir := filepath.Dir(home)
	dsh := dir
	if filepath.Base(filepath.Dir(dir)) == "godbot" {
		dsh = filepath.Dir(filepath.Dir(dir))
	}
	return layout{teamHome: home, teamDirectory: base, dir: dir, dshHome: dsh}
}

// ---------------------------------------------------------------------------
// The restore journal

type step struct {
	Target  string `json:"target"`
	Staged  string `json:"staged"`
	Old     string `json:"old"`
	Existed bool   `json:"existed"`
}

func stepsOf(v any) []step {
	var out []step
	list, _ := v.([]any)
	for _, item := range list {
		obj, _ := item.(*jsvalue.Object)
		if obj == nil {
			continue
		}
		existed, _ := obj.Get("existed")
		out = append(out, step{Target: obj.GetString("target"), Staged: obj.GetString("staged"), Old: obj.GetString("old"), Existed: existed == true})
	}
	return out
}

func stepsValue(steps []step) []any {
	out := make([]any, 0, len(steps))
	for _, s := range steps {
		out = append(out, jsvalue.Obj("target", s.Target, "staged", s.Staged, "old", s.Old, "existed", s.Existed))
	}
	return out
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// undo puts every step back: the old entry returns, a new one goes.
func undo(steps []step) {
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if exists(s.Old) {
			if exists(s.Target) {
				os.RemoveAll(s.Target)
			}
			os.Rename(s.Old, s.Target)
		} else if !s.Existed && !exists(s.Staged) && exists(s.Target) {
			os.RemoveAll(s.Target)
		}
		if exists(s.Staged) {
			os.RemoveAll(s.Staged)
		}
	}
}

// safeReplace writes a file through a fresh name and a rename.
func safeReplace(path string, data []byte) error {
	fresh := path + ".tmp-" + uuid.NewString()
	f, err := os.OpenFile(fresh, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(fresh)
		return werr
	}
	return os.Rename(fresh, path)
}

// checkJournal finishes what an interrupted restore left: an unfinished one (or
// any, for rollback) is undone. It returns "rolled-back", "complete" or "".
func checkJournal(ctx context.Context, home string, allowCompleted bool) (string, error) {
	file := filepath.Join(home, journalName)
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	parsed, err := jsvalue.Parse(data)
	if err != nil {
		return "", err
	}
	saved, _ := parsed.(*jsvalue.Object)
	if saved.GetString("status") == "complete" && !allowCompleted {
		return "complete", nil
	}
	if err := foldDatabases(ctx, home); err != nil {
		return "", err
	}
	undo(stepsOf(jsvalue.Val(saved.Get("steps"))))
	if previous, ok := saved.Get("previous"); ok && previous != nil {
		if err := safeReplace(file, jsvalue.Stringify(previous)); err != nil {
			return "", err
		}
	} else if err := os.Remove(file); err != nil {
		return "", err
	}
	return "rolled-back", nil
}

// foldDatabases checkpoints both databases into their main files and removes the
// WAL and shared-memory files, which follow the database's name: renaming another
// database into that name must not pick them up.
func foldDatabases(ctx context.Context, home string) error {
	for _, name := range []string{store.MainDB, store.HistoryDB} {
		if err := fold(ctx, filepath.Join(home, name)); err != nil {
			return err
		}
	}
	return nil
}

func fold(ctx context.Context, path string) error {
	if !exists(path) {
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var busy, logFrames, done int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &done); err != nil || busy != 0 {
		return errors.New("Stop active SQLite readers and writers before continuing the workspace operation")
	}
	// Back to a rollback journal: the file stands alone until a host opens it again.
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = DELETE"); err != nil {
		return errors.New("Stop active SQLite readers and writers before continuing the workspace operation")
	}
	db.Close()
	for _, sidecar := range []string{"-wal", "-shm"} {
		if info, err := os.Stat(path + sidecar); err == nil && (sidecar == "-shm" || info.Size() == 0) {
			os.Remove(path + sidecar)
		}
	}
	if exists(path + "-wal") {
		return errors.New("Stop active SQLite readers and writers before continuing the workspace operation")
	}
	return nil
}
