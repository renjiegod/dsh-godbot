package sandbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// The frozen Node controller shares this database between profiles. The
// runtime status comes from limactl. The database records owner intent, a
// pending operation and leases held by external agents or login terminals.
type limaRecord struct {
	ID            string         `json:"id"`
	Registry      string         `json:"registry"`
	Kind          string         `json:"kind"`
	Folder        string         `json:"folder"`
	Registered    bool           `json:"registered"`
	StoppedByUser bool           `json:"stoppedByUser"`
	UpdatedAt     int64          `json:"updatedAt"`
	Operation     *limaOperation `json:"operation"`
	Failure       *struct {
		Reason      string `json:"reason"`
		StartIntent bool   `json:"startIntent,omitempty"`
	} `json:"failure"`
}

type limaOperation struct {
	Action      string `json:"action"`
	PID         int    `json:"pid"`
	Token       string `json:"token,omitempty"`
	StartIntent bool   `json:"startIntent,omitempty"`
}

func (r limaRecord) owns(home, registry string, account Account) bool {
	folder := r.Folder
	if folder == "" {
		folder = filepath.Join(home, "_godbot", account.ID, "workspace")
	}
	return r.ID == account.ID && r.Registry == registry && r.Registered &&
		account.Programs[r.Kind] != "" && len(account.Workspaces) == 1 && folder == account.Workspaces[0].HostPath
}

func liveLimaPID(pid int) bool {
	if pid < 1 || pid > math.MaxInt32 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || !errors.Is(err, unix.ESRCH)
}

func readLimaControl(ctx context.Context, home, registry string, accounts map[string]Account) (map[string]LimaVM, error) {
	if len(accounts) == 0 || !canonicalPath(registry) {
		return nil, nil
	}
	dir := filepath.Join(home, "_godbot")
	path := filepath.Join(dir, "control.sqlite3")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := openLimaControl(home, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	views := make(map[string]LimaVM, len(accounts))
	for id, account := range accounts {
		var raw string
		err := tx.QueryRowContext(ctx, "SELECT data FROM instances WHERE id = ? AND length(data) <= 131072", id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var record limaRecord
		if json.Unmarshal([]byte(raw), &record) != nil || !record.owns(home, registry, account) {
			views[id] = LimaVM{Issue: "lima-control-registration"}
			continue
		}
		active, err := countLimaLeases(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		projection := LimaVM{ControlKnown: true, Active: active, StoppedByUser: record.StoppedByUser, UpdatedAt: record.UpdatedAt}
		if record.Operation != nil {
			states := map[string]string{"create": "pending", "start": "starting", "stop": "stopping", "delete": "deleting"}
			if state := states[record.Operation.Action]; state != "" && liveLimaPID(record.Operation.PID) {
				projection.State = state
			} else {
				projection.State, projection.Issue = "failed", "interrupted"
			}
		} else if record.Failure != nil {
			projection.State = "failed"
			switch record.Failure.Reason {
			case "create", "start", "stop", "delete":
				projection.Issue = record.Failure.Reason
			default:
				projection.Issue = "lima-failed"
			}
		}
		projection.startRecovery = record.Failure != nil && record.Failure.Reason == "start" && record.Failure.StartIntent ||
			record.Operation != nil && record.Operation.Action == "start" && record.Operation.StartIntent && !liveLimaPID(record.Operation.PID)
		views[id] = projection
	}
	return views, nil
}

func openLimaControl(home string, write bool) (*sql.DB, error) {
	dir := filepath.Join(home, "_godbot")
	path := filepath.Join(dir, "control.sqlite3")
	if !ownedLimaPath(home, true) || !ownedLimaPath(dir, true) || !ownedLimaPath(path, false) {
		return nil, errors.New("the Lima controller database is not owner-controlled")
	}
	options := "mode=ro&_pragma=query_only(1)"
	if write {
		options = "mode=rw&_txlock=immediate"
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: options + "&_pragma=busy_timeout(1000)&_pragma=trusted_schema(0)"}
	return sql.Open("sqlite", dsn.String())
}

func countLimaLeases(ctx context.Context, tx *sql.Tx, id string) (int, error) {
	rows, err := tx.QueryContext(ctx, "SELECT pid FROM leases WHERE id = ?", id)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var active int
	for rows.Next() {
		var pid int
		if err := rows.Scan(&pid); err != nil {
			return 0, err
		}
		if liveLimaPID(pid) {
			active++
		}
	}
	return active, rows.Err()
}
