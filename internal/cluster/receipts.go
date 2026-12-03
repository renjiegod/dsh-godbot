package cluster

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/renjiegod/godbot/internal/store"
)

type receipt struct {
	Artifacts []artifact `json:"artifacts,omitempty"`
	job
	Sequence int    `json:"sequence"`
	State    string `json:"state"`
	Summary  string `json:"summary"`
}

type journal struct {
	db          *sql.DB
	peer        string
	coordinator string
}

func openJournal(home, coordinator, worker string) (journal, error) {
	db, err := store.Open(filepath.Join(home, "cluster", "worker", "receipts.db"))
	if err != nil {
		return journal{}, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA synchronous=FULL"); err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS receipts (
   peer TEXT NOT NULL, job TEXT NOT NULL, attempt INTEGER NOT NULL,
   report TEXT NOT NULL, delivered INTEGER NOT NULL DEFAULT 0,
   PRIMARY KEY(peer,job,attempt))`)
	}
	if err != nil {
		db.Close()
		return journal{}, err
	}
	return journal{db: db, peer: coordinator + "|" + worker, coordinator: coordinator}, nil
}

func (j journal) begin(task job) (receipt, bool, error) {
	r := receipt{job: task, Sequence: 1, State: "running", Summary: "Worker started " + task.Capability}
	encoded, err := json.Marshal(r)
	if err != nil {
		return r, false, err
	}
	res, err := j.db.Exec("INSERT INTO receipts (peer,job,attempt,report) VALUES (?,?,?,?) ON CONFLICT DO NOTHING", j.peer, task.ID, task.Attempt, string(encoded))
	if err != nil {
		return r, false, err
	}
	num, err := res.RowsAffected()
	if err != nil || num == 1 {
		return r, num == 1, err
	}
	var raw string
	err = j.db.QueryRow("SELECT report FROM receipts WHERE peer=? AND job=? AND attempt=?", j.peer, task.ID, task.Attempt).Scan(&raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &r)
	}
	return r, false, err
}

func (j journal) update(r receipt) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = j.db.Exec("UPDATE receipts SET report=?,delivered=0 WHERE peer=? AND job=? AND attempt=?", string(raw), j.peer, r.ID, r.Attempt)
	return err
}

func (j journal) acknowledge(r receipt) error {
	_, err := j.db.Exec("UPDATE receipts SET delivered=1 WHERE peer=? AND job=? AND attempt=?", j.peer, r.ID, r.Attempt)
	return err
}

func (j journal) pending() (receipt, bool, error) {
	var r receipt
	var raw string
	err := j.db.QueryRow("SELECT report FROM receipts WHERE peer=? AND delivered=0 ORDER BY rowid LIMIT 1", j.peer).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &r)
	}
	return r, err == nil, err
}
