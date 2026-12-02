package sandbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// This probe runs on the pinned instance. No command or environment from the
// request or account launcher is executed. UID and machine ID are verified
// before querying the same user manager where the frozen host ran provider units.
const limaIdleProbe = `import os, pathlib, subprocess, sys
uid, machine = sys.argv[1:]
if str(os.getuid()) != uid or pathlib.Path('/etc/machine-id').read_text().strip() != machine:
    sys.exit(1)
path = '/run/user/' + uid
if not pathlib.Path(path + '/bus').is_socket():
    sys.exit(1)
environment = {'PATH': '/usr/bin:/bin', 'LANG': 'C', 'XDG_RUNTIME_DIR': path,
               'DBUS_SESSION_BUS_ADDRESS': 'unix:path=' + path + '/bus'}
units = subprocess.check_output(['/usr/bin/systemctl', '--user', 'list-units', '--no-legend', '--plain',
                                 '--no-pager', '--state=running,activating,deactivating',
                                 'godbot-agent-*.service'], env=environment, timeout=8)
print('busy' if units.strip() else 'idle')
`

// ManageLima starts or gracefully stops an existing instance registered to the
// current profile. It neither adopts older registrations nor provisions VMs.
func ManageLima(ctx context.Context, userHome, profileHome, id, action string, changed func()) error {
	if !Reserved(id) || action != "start" && action != "stop" {
		return errors.New("choose a registered Godbot Lima instance")
	}
	registry, err := Registry()
	if err != nil {
		return errors.New("the sandbox registry is unavailable")
	}
	account, err := Read(id)
	if err != nil {
		return errors.New("the registered Lima account is unavailable")
	}
	return hostLimaProbe().manage(ctx, userHome, profileHome, registry, account, action, changed)
}

type limaLifecycle struct {
	db                    *sql.DB
	home, registry, token string
	account               Account
	action                string
	startRetry            bool
}

func (p limaProbe) manage(ctx context.Context, userHome, profileHome, registry string, account Account, action string, changed func()) error {
	if action == "start" && (p.platform != "darwin" || p.arch != "arm64") {
		return errors.New("starting registered Lima instances is currently available on Apple Silicon")
	}
	home, environment, err := limaHomeEnvironment(userHome)
	if err != nil {
		return err
	}
	if !canonicalPath(registry) || !Reserved(account.ID) || !registeredLimaAccount(home, account) ||
		!machinePattern.MatchString(account.MachineID) || account.UID < 1 ||
		!safeLimaWorkspace(home, profileHome, registry, account) {
		return errors.New("the registered Lima workspace cannot be verified")
	}
	instance := filepath.Join(home, account.ID)
	binary := bundledLima(home)
	if binary == "" || account.Start[2] != binary || !ownedLimaPath(instance, true) ||
		!ownedLimaPath(filepath.Join(instance, "lima.yaml"), false) {
		return errors.New("the recorded Lima instance or runtime is unavailable")
	}
	preflight, cancel := context.WithTimeout(ctx, 4*time.Second)
	issue := p.prerequisites(preflight, environment)
	cancel()
	if issue != "" {
		return errors.New("this host does not meet the Lima requirements")
	}
	expectedVM, filesystem := "vz", "virtiofs"
	if p.platform == "linux" {
		expectedVM, filesystem = "qemu", "9p"
	}
	if account.Workspaces[0].Filesystem != filesystem {
		return errors.New("the registered Lima backend does not match this host")
	}
	db, err := openLimaControl(home, true)
	if err != nil {
		return err
	}
	defer db.Close()
	op := limaLifecycle{db: db, home: home, registry: registry, token: uuid.NewString(), account: account, action: action}
	if err := op.update(ctx, "claim"); err != nil {
		return err
	}
	if changed != nil {
		changed()
	}
	var operationErr error
	if action == "start" {
		operationErr = p.performStart(ctx, &op, binary, environment)
	} else {
		operationErr = p.performStop(ctx, &op, binary, environment, expectedVM)
	}
	finalize, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	phase := "complete"
	if operationErr != nil {
		phase = "failed"
	}
	if err := op.update(finalize, phase); err != nil {
		return errors.New("could not record the Lima operation result; inspect the runtime before retrying")
	}
	if changed != nil {
		changed()
	}
	return operationErr
}

func safeLimaWorkspace(home, profileHome, registry string, account Account) bool {
	workspace := account.Workspaces[0].HostPath
	profile, err := filepath.EvalSymlinks(profileHome)
	if err != nil || !canonicalPath(profile) || !canonicalPath(workspace) {
		return false
	}
	registry, err = filepath.EvalSymlinks(registry)
	if err != nil || !canonicalPath(registry) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil || resolved != workspace {
		return false
	}
	info, err := os.Stat(workspace)
	if err != nil || !info.IsDir() {
		return false
	}
	within := func(parent, path string) bool {
		rel, err := filepath.Rel(parent, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if within(workspace, filepath.Dir(home)) || within(workspace, profile) || within(profile, workspace) ||
		within(workspace, registry) || within(registry, workspace) {
		return false
	}
	defaultWorkspace := filepath.Join(home, "_godbot", account.ID, "workspace")
	if workspace == defaultWorkspace {
		return ownedLimaPath(workspace, true)
	}
	return !within(home, workspace) && !within(workspace, home)
}

func (p limaProbe) status(ctx context.Context, binary, id, expectedVM string, environment []string) string {
	check, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	raw, err := p.run(check, binary, []string{"--tty=false", "list", "--json", id}, environment)
	views := map[string]LimaVM{}
	if err != nil || applyLimaStatus(views, []string{id}, raw, expectedVM) != nil {
		return ""
	}
	return views[id].RuntimeState
}

func (p limaProbe) performStop(ctx context.Context, op *limaLifecycle, binary string, environment []string, expectedVM string) error {
	id := op.account.ID
	before := p.status(ctx, binary, id, expectedVM, environment)
	switch before {
	case "Running":
		instance := filepath.Join(op.home, id)
		if !ownedLimaPath(filepath.Join(instance, "ssh.config"), false) {
			return errors.New("the registered Lima guest connection is unavailable")
		}
		check, cancel := context.WithTimeout(ctx, 12*time.Second)
		// Lima v2.3.0 refuses a stopped instance when --start=false. The
		// explicit flags also prevent interactive starts or environment copying.
		raw, err := p.run(check, binary, []string{"--tty=false", "shell", "--start=false", "--preserve-env=false",
			"--workdir=/", "--", id, "/usr/bin/python3", "-I", "-c", limaIdleProbe,
			strconv.Itoa(op.account.UID), op.account.MachineID}, environment)
		cancel()
		if err != nil || !bytes.Equal(bytes.TrimSpace(raw), []byte("idle")) {
			return errors.New("could not verify the registered Lima guest is idle")
		}
	case "Stopped":
	default:
		return errors.New("could not verify the registered Lima runtime state")
	}
	if err := op.update(ctx, "intent"); err != nil {
		return err
	}
	if before == "Running" {
		stop, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, err := p.run(stop, binary, []string{"--tty=false", "stop", id}, environment)
		cancel()
		if err != nil || p.status(ctx, binary, id, expectedVM, environment) != "Stopped" {
			return errors.New("could not verify the Lima instance stopped")
		}
	}
	return nil
}

// Each write takes the same BEGIN IMMEDIATE lock used by the frozen controller.
// Pending commands hold an operation row across processes, not the database lock.
func (op *limaLifecycle) update(ctx context.Context, phase string) error {
	tx, err := op.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("the Lima lifecycle database is busy")
	}
	defer tx.Rollback()
	id := op.account.ID
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT data FROM instances WHERE id = ? AND length(data) <= 131072", id).Scan(&raw); err != nil {
		return errors.New("the current profile has no recorded Lima registration")
	}
	var record limaRecord
	var document map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &record) != nil || json.Unmarshal([]byte(raw), &document) != nil ||
		!record.owns(op.home, op.registry, op.account) {
		return errors.New("the Lima registration does not belong to the current profile")
	}
	if phase == "claim" {
		if record.Operation != nil && (record.Operation.Action == "delete" || liveLimaPID(record.Operation.PID)) ||
			record.Failure != nil && record.Failure.Reason == "delete" {
			return errors.New("the Lima instance already has a pending lifecycle operation")
		}
		active, err := countLimaLeases(ctx, tx, id)
		if err != nil || active != 0 {
			return errors.New("the Lima sandbox has active or unverified leases")
		}
		op.startRetry = record.Failure != nil && record.Failure.Reason == "start" && record.Failure.StartIntent ||
			record.Operation != nil && record.Operation.Action == "start" && record.Operation.StartIntent
		document["operation"], _ = json.Marshal(limaOperation{Action: op.action, PID: os.Getpid(), Token: op.token})
		document["failure"] = json.RawMessage("null")
	} else {
		if record.Operation == nil || record.Operation.Action != op.action || record.Operation.PID != os.Getpid() ||
			record.Operation.Token != op.token {
			return errors.New("this request no longer owns the Lima operation")
		}
		if phase == "intent" {
			active, err := countLimaLeases(ctx, tx, id)
			if err != nil || active != 0 {
				return errors.New("the Lima sandbox has active or unverified leases")
			}
			if op.action == "stop" {
				document["stoppedByUser"] = json.RawMessage("true")
			} else {
				record.Operation.StartIntent = true
				document["operation"], _ = json.Marshal(record.Operation)
			}
		} else {
			document["operation"] = json.RawMessage("null")
			if phase == "failed" {
				document["failure"], _ = json.Marshal(map[string]any{
					"reason": op.action, "message": "Could not verify the sandbox " + op.action + ". Inspect the instance and try again.",
					"startIntent": record.Operation.StartIntent || op.startRetry,
				})
			} else if op.action == "start" {
				document["stoppedByUser"] = json.RawMessage("false")
			}
		}
	}
	document["updatedAt"], _ = json.Marshal(time.Now().UnixMilli())
	next, err := json.Marshal(document)
	if err != nil {
		return errors.New("could not encode Lima lifecycle state")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instances SET data = ? WHERE id = ?", string(next), id); err != nil {
		return errors.New("could not write the Lima lifecycle state")
	}
	if err := tx.Commit(); err != nil {
		return errors.New("could not commit the Lima lifecycle state")
	}
	return nil
}
