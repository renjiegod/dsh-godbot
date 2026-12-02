package sandbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
	godbot "github.com/renjiegod/godbot"
)

// LimaScope identifies the host and profile directories used by the registered
// VM controller. External accounts continue to use their own launchers.
type LimaScope struct {
	UserHome, ProfileHome string
}

type limaUse struct {
	home, id, token string
}

func (s LimaScope) paths(account Account) (home, registry string, env []string, err error) {
	registry, err = Registry()
	if err != nil {
		return "", "", nil, errors.New("the sandbox registry is unavailable")
	}
	home, env, err = limaHomeEnvironment(s.UserHome)
	if err != nil {
		return "", "", nil, err
	}
	if !registeredLimaAccount(home, account) || !safeLimaWorkspace(home, s.ProfileHome, registry, account) {
		return "", "", nil, errors.New("the registered Lima workspace cannot be verified")
	}
	binary := bundledLima(home)
	if binary == "" || account.Start[2] != binary {
		return "", "", nil, errors.New("the recorded Lima runtime is unavailable")
	}
	if raw, err := ownedLimaFile(account.SSH[1], 16<<10); err != nil || !bytes.Equal(raw, []byte(godbot.SandboxSSHLauncher)) {
		return "", "", nil, errors.New("the managed Lima SSH launcher does not match Godbot")
	}
	return home, registry, env, nil
}

func validLimaUseRecord(ctx context.Context, tx *sql.Tx, home, registry string, account Account) (limaRecord, error) {
	var record limaRecord
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT data FROM instances WHERE id = ? AND length(data) <= 131072", account.ID).Scan(&raw); err != nil ||
		json.Unmarshal([]byte(raw), &record) != nil || !record.owns(home, registry, account) {
		return record, errors.New("the Lima registration does not belong to the current profile")
	}
	if record.Operation != nil && record.Operation.Action == "delete" || record.Failure != nil && record.Failure.Reason == "delete" {
		return record, errors.New("the Lima sandbox is being deleted")
	}
	return record, nil
}

// CheckBinding validates an existing managed registration before saving a Bot
// selection. Bindings for legitimately stopped instances may be saved.
func (s LimaScope) CheckBinding(ctx context.Context, account Account) error {
	if !Reserved(account.ID) {
		return nil
	}
	home, registry, _, err := s.paths(account)
	if err != nil {
		return err
	}
	db, err := openLimaControl(home, false)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = validLimaUseRecord(ctx, tx, home, registry, account)
	return err
}

func (s LimaScope) acquire(ctx context.Context, p limaProbe, account Account) (*limaUse, error) {
	if p.platform != "darwin" || p.arch != "arm64" || len(account.Workspaces) != 1 || account.Workspaces[0].Filesystem != "virtiofs" {
		return nil, errors.New("managed Lima execution is currently available for registered Apple Silicon instances")
	}
	home, registry, env, err := s.paths(account)
	if err != nil {
		return nil, err
	}
	use, err := claimLimaUse(ctx, home, registry, account)
	if err != nil {
		return nil, err
	}
	binary := account.Start[2]
	before, err := checkLimaStartFiles(home, binary, account)
	if err != nil {
		return nil, errors.Join(err, use.release())
	}
	if p.status(ctx, binary, account.ID, "vz", env) != "Running" {
		return nil, errors.Join(errors.New("start the managed Lima sandbox in settings first"), use.release())
	}
	if err := p.verifyStartGuest(ctx, home, binary, account, env); err != nil {
		return nil, errors.Join(err, use.release())
	}
	after, err := checkLimaStartFiles(home, binary, account)
	if err != nil || !before.same(after) {
		return nil, errors.Join(errors.New("the Lima instance changed while verifying its workspace"), use.release())
	}
	return use, nil
}

func claimLimaUse(ctx context.Context, home, registry string, account Account) (*limaUse, error) {
	db, err := openLimaControl(home, true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("the Lima lifecycle database is busy")
	}
	defer tx.Rollback()
	record, err := validLimaUseRecord(ctx, tx, home, registry, account)
	if err != nil {
		return nil, err
	}
	if record.Operation != nil && (liveLimaPID(record.Operation.PID) || record.Operation.Action == "start" || record.Operation.Action == "create") {
		return nil, errors.New("the Lima sandbox has a pending lifecycle operation")
	}
	if record.StoppedByUser || record.Failure != nil && record.Failure.Reason == "start" && record.Failure.StartIntent {
		return nil, errors.New("start the managed Lima sandbox in settings first")
	}
	use := &limaUse{home: home, id: account.ID, token: uuid.NewString()}
	if _, err := tx.ExecContext(ctx, "INSERT INTO leases (id, token, pid) VALUES (?, ?, ?)", use.id, use.token, os.Getpid()); err != nil {
		return nil, errors.New("could not claim the Lima usage lease")
	}
	if err := tx.Commit(); err != nil {
		return nil, errors.New("could not commit the Lima usage lease")
	}
	return use, nil
}

func (u *limaUse) release() error {
	if u == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	db, err := openLimaControl(u.home, true)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "DELETE FROM leases WHERE id = ? AND token = ? AND pid = ?", u.id, u.token, os.Getpid()); err != nil {
		return errors.New("could not release the Lima usage lease")
	}
	return nil
}
