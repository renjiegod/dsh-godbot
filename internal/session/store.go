package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

// DB is the session store over a Godbot home's main database: session rows in
// sessions, event lines in session_events, exactly where the import puts dsh's
// (contracts/semantics/session-log.md §1). Each append runs in one write
// transaction, so a batch commits whole or not at all and a failed append takes
// no seq (SEM-LOG-001). The surface of every session written to is kept in memory
// and checked against the stored last seq inside the transaction, so a writer in
// another process is noticed and the surface refolded.
type DB struct {
	db  *sql.DB
	now func() time.Time

	mu       sync.Mutex
	sessions map[string]*cached
}

type cached struct {
	mu   sync.Mutex
	fold *fold // nil until the session is first written
}

// Option configures a DB.
type Option func(*DB)

// WithClock sets the clock events are stamped with.
func WithClock(now func() time.Time) Option { return func(d *DB) { d.now = now } }

// NewStore returns the store over a home's main database.
func NewStore(home *store.Home, options ...Option) *DB {
	d := &DB{db: home.Main, now: time.Now, sessions: map[string]*cached{}}
	for _, option := range options {
		option(d)
	}
	return d
}

var _ Store = (*DB)(nil)

func (d *DB) session(id string) *cached {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.sessions[id]
	if c == nil {
		c = &cached{}
		d.sessions[id] = c
	}
	return c
}

// headerLine writes a v4 header line (format.ts HeaderLine, key order of
// codec.ts encodeHeader).
func headerLine(h Header) ([]byte, error) {
	type line struct {
		Type            string `json:"type"`
		Version         int    `json:"version"`
		ID              string `json:"id"`
		CreatedAt       int64  `json:"createdAt"`
		Cwd             string `json:"cwd,omitempty"`
		ParentSession   string `json:"parentSession,omitempty"`
		IsSeeded        bool   `json:"isSeeded"`
		Origin          string `json:"origin,omitempty"`
		DelegationDepth int    `json:"delegationDepth"`
		AgentPreset     string `json:"agentPreset,omitempty"`
	}
	return jsJSON(line{"session", 4, h.ID, h.CreatedAt, h.Cwd, h.ParentSession, false, h.Origin, h.DelegationDepth, h.AgentPreset})
}

// Create starts a new, empty session, marked origin 'go' (store schema 0003).
func (d *DB) Create(ctx context.Context, h Header) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.create(ctx, tx, h); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateInTeamWrite starts an empty session as part of a team change. The
// roster and its new session must become visible in the same commit.
func (d *DB) CreateInTeamWrite(ctx context.Context, w *store.WriteTx, h Header) error {
	return d.create(ctx, w.SessionTx(), h)
}

func (d *DB) create(ctx context.Context, tx *sql.Tx, h Header) error {
	if h.ID == "" {
		return fmt.Errorf("%w: a session needs an id", ErrInvalid)
	}
	if h.Origin != "" && h.Origin != "subagent" {
		return fmt.Errorf("%w: session origin must be \"subagent\" when set", ErrInvalid)
	}
	if h.DelegationDepth < 0 {
		return fmt.Errorf("%w: delegation depth must not be negative", ErrInvalid)
	}
	if h.CreatedAt == 0 {
		h.CreatedAt = d.now().UnixMilli()
	}
	line, err := headerLine(h)
	if err != nil {
		return err
	}
	var parent any
	if h.ParentSession != "" {
		parent = h.ParentSession
	}
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id = ?", h.ID).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return fmt.Errorf("%w: %s", ErrExists, h.ID)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions(id, parent_id, header, created_at, cwd, event_count, last_seq, origin, reason)
		VALUES (?, ?, ?, ?, ?, 0, NULL, 'go', 'created')`, h.ID, parent, string(line), h.CreatedAt, h.Cwd)
	return err
}

// Append validates the drafts against the log and commits them as one batch with
// consecutive seqs, continuing an imported session at its last seq + 1.
func (d *DB) Append(ctx context.Context, sessionID string, drafts ...Draft) ([]Event, error) {
	if len(drafts) == 0 {
		return nil, nil
	}
	c := d.session(sessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	var events []Event
	err := d.write(ctx, sessionID, func(tx *sql.Tx) error {
		var err error
		events, err = d.appendLocked(ctx, tx, sessionID, c, drafts)
		return err
	}, c)
	return events, err
}

// RenameRoot keeps the original root session and records the owner's title as a
// log-only event. Archived sessions and subagents cannot be renamed here.
func (d *DB) RenameRoot(ctx context.Context, id, title string) error {
	c := d.session(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	return d.write(ctx, id, func(tx *sql.Tx) error {
		var root bool
		if err := tx.QueryRowContext(ctx, `SELECT archived=0 AND coalesce(parent_id,'')='' AND
			coalesce(json_extract(header,'$.origin'),'')<>'subagent' FROM sessions WHERE id=?`, id).Scan(&root); err != nil {
			return err
		}
		if !root {
			return ErrNotFound
		}
		_, err := d.appendLocked(ctx, tx, id, c, []Draft{{Type: TypeSessionTitle, Data: manualTitle{Title: title, MessageSeqs: []int64{}, Source: titleSource{Kind: "user"}}}})
		return err
	}, c)
}

type manualTitle struct {
	Title       string      `json:"title"`
	MessageSeqs []int64     `json:"messageSeqs"`
	Source      titleSource `json:"source"`
}

type titleSource struct {
	Kind string `json:"kind"`
}

// AppendPermissions joins a session's permission change to a team write. The
// caller holds SQLite's write lock. Using a local fold avoids taking a session
// mutex while an ordinary append may already hold it and be waiting for SQLite.
// Ordinary appends notice the committed last sequence and refold as needed.
func (d *DB) AppendPermissions(ctx context.Context, w *store.WriteTx, sessionID string, plan func([]Event) ([]Draft, error)) error {
	tx := w.SessionTx()
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id = ?)", sessionID).Scan(&exists)
	if err != nil || !exists {
		return err // A part whose log does not exist yet takes the new preset when created.
	}
	events, err := queryEvents(ctx, tx, sessionID, `SELECT seq, line FROM session_events
		WHERE session_id = ? AND type IN ('permission/preset', 'sandbox/mode', 'approval/policy') ORDER BY seq`, sessionID)
	if err != nil {
		return err
	}
	drafts, err := plan(events)
	if err != nil || len(drafts) == 0 {
		return err
	}
	_, err = d.appendLocked(ctx, tx, sessionID, &cached{}, drafts)
	return err
}

// write runs fn in a write transaction. The first statement writes the session
// row, which takes SQLite's write lock before anything is read, so the read state
// cannot go stale before the commit. A failed transaction drops the cached
// surface: the next writer refolds it.
func (d *DB) write(ctx context.Context, sessionID string, fn func(*sql.Tx) error, c *cached) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET event_count = event_count WHERE id = ?", sessionID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, sessionID)
	}
	previous := c.fold
	if err := fn(tx); err != nil {
		c.fold = previous
		return err
	}
	if err := tx.Commit(); err != nil {
		c.fold = nil
		return err
	}
	return nil
}

// appendLocked plans and inserts the drafts inside tx; on success c.fold is the
// surface after them. The caller restores c.fold when the transaction fails.
func (d *DB) appendLocked(ctx context.Context, tx *sql.Tx, sessionID string, c *cached, drafts []Draft) ([]Event, error) {
	var lastSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT last_seq FROM sessions WHERE id = ?", sessionID).Scan(&lastSeq); err != nil {
		return nil, err
	}
	last := int64(-1)
	if lastSeq.Valid {
		last = lastSeq.Int64
	}
	if c.fold == nil || c.fold.last != last {
		f, err := d.refold(ctx, tx, sessionID, last)
		if err != nil {
			return nil, err
		}
		c.fold = f
	}
	next := c.fold.clone()
	now := d.now().UnixMilli()
	events := make([]Event, 0, len(drafts))
	read := func(seq int64) (Event, bool, error) {
		if seq > last {
			if i := seq - last - 1; i < int64(len(events)) {
				return events[i], true, nil
			}
			return Event{}, false, nil
		}
		return readEvent(ctx, tx, sessionID, seq)
	}
	for _, draft := range drafts {
		event, err := draftEvent(draft, next.next(), now)
		if err != nil {
			return nil, err
		}
		p, err := next.plan(event, read, true)
		if err != nil {
			return nil, err
		}
		next.apply(p)
		events = append(events, event)
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO session_events(session_id, seq, type, time, line) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return nil, err
	}
	defer insert.Close()
	for _, event := range events {
		if _, err := insert.ExecContext(ctx, sessionID, event.Seq, event.Type, event.Time, string(event.Raw)); err != nil {
			return nil, fmt.Errorf("session %s event %d: %w", sessionID, event.Seq, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET event_count = event_count + ?, last_seq = ? WHERE id = ?",
		len(events), next.last, sessionID); err != nil {
		return nil, err
	}
	c.fold = next
	return events, nil
}

// refold reads a session's whole log and folds its surface.
func (d *DB) refold(ctx context.Context, tx *sql.Tx, sessionID string, last int64) (*fold, error) {
	log, err := readEvents(ctx, tx, sessionID, 0)
	if err != nil {
		return nil, err
	}
	f, _, err := foldLog(log)
	if err != nil {
		return nil, fmt.Errorf("session %s: %w", sessionID, err)
	}
	if f.last != last {
		return nil, fmt.Errorf("%w: session %s records last seq %d, its log ends at %d", ErrUninterpretable, sessionID, last, f.last)
	}
	return f, nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readEvents(ctx context.Context, q querier, sessionID string, from int64) ([]Event, error) {
	return queryEvents(ctx, q, sessionID, "SELECT seq, line FROM session_events WHERE session_id = ? AND seq >= ? ORDER BY seq", sessionID, from)
}

func queryEvents(ctx context.Context, q querier, sessionID, query string, args ...any) ([]Event, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var seq int64
		var line string
		if err := rows.Scan(&seq, &line); err != nil {
			return nil, err
		}
		event, err := decodeLine([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("session %s event %d: %w", sessionID, seq, err)
		}
		if event.Seq != seq {
			return nil, fmt.Errorf("%w: session %s row %d holds event seq %d", ErrUninterpretable, sessionID, seq, event.Seq)
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func readEvent(ctx context.Context, q querier, sessionID string, seq int64) (Event, bool, error) {
	var line string
	err := q.QueryRowContext(ctx, "SELECT line FROM session_events WHERE session_id = ? AND seq = ?", sessionID, seq).Scan(&line)
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	if err != nil {
		return Event{}, false, err
	}
	event, err := decodeLine([]byte(line))
	if err != nil {
		return Event{}, false, fmt.Errorf("session %s event %d: %w", sessionID, seq, err)
	}
	return event, true, nil
}

// Read returns the events with seq >= from, in seq order.
func (d *DB) Read(ctx context.Context, sessionID string, from int64) ([]Event, error) {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id = ?", sessionID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, sessionID)
	}
	return readEvents(ctx, tx, sessionID, from)
}

// Open readies a session for a new turn: when its last turn has no turn/end it
// appends the closers Repair computes, in one batch, and returns them
// (SEM-LOG-007). Only the events from the last turn/start on are read.
func (d *DB) Open(ctx context.Context, sessionID string) ([]Event, error) {
	// A balanced session, the usual case, is settled by a read; the write
	// transaction below checks again under the lock.
	if state, err := d.LastTurn(ctx, sessionID); err != nil || !state.Open {
		return nil, err
	}
	c := d.session(sessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	var closers []Event
	err := d.write(ctx, sessionID, func(tx *sql.Tx) error {
		var start sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT max(seq) FROM session_events WHERE type = 'turn/start' AND session_id = ?", sessionID).Scan(&start); err != nil {
			return err
		}
		if !start.Valid {
			return nil
		}
		tail, err := readEvents(ctx, tx, sessionID, start.Int64)
		if err != nil {
			return err
		}
		drafts, err := Repair(tail)
		if err != nil || len(drafts) == 0 {
			return err
		}
		closers, err = d.appendLocked(ctx, tx, sessionID, c, drafts)
		return err
	}, c)
	if err != nil {
		return nil, err
	}
	return closers, nil
}

// LastTurn reads the turn state at the end of a stored session (SEM-TURN-018)
// from its last turn/start on.
func (d *DB) LastTurn(ctx context.Context, sessionID string) (TurnState, error) {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TurnState{}, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id = ?", sessionID).Scan(&exists); err != nil {
		return TurnState{}, err
	}
	if exists == 0 {
		return TurnState{}, fmt.Errorf("%w: %s", ErrNotFound, sessionID)
	}
	var start sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT max(seq) FROM session_events WHERE type = 'turn/start' AND session_id = ?", sessionID).Scan(&start); err != nil {
		return TurnState{}, err
	}
	if !start.Valid {
		return TurnState{}, nil
	}
	tail, err := readEvents(ctx, tx, sessionID, start.Int64)
	if err != nil {
		return TurnState{}, err
	}
	return State(tail)
}
