package session

import (
	"errors"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

// kind names an error by its sentinel only, so no session content or ID is reported.
func kind(err error) string {
	for _, sentinel := range []error{ErrInvalid, ErrUninterpretable, ErrNotFound} {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return "other"
}

// TestImportedCorpus reads every session of the home in GODBOT_SESSION_HOME (an
// imported home: use a copy, opening it migrates its schema) through the store and
// both projections, and reports aggregates only: no content leaves the test.
func TestImportedCorpus(t *testing.T) {
	dir := os.Getenv("GODBOT_SESSION_HOME")
	if dir == "" {
		t.Skip("GODBOT_SESSION_HOME not set")
	}
	started := time.Now()
	home, err := store.OpenHome(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	db := NewStore(home)
	rows, err := home.Main.QueryContext(t.Context(), "SELECT id FROM sessions ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	var events, messages, transcript, replaced, open, closers, reencoded int
	failures := map[string]int{}
	for _, id := range ids {
		log, err := db.Read(t.Context(), id, 0)
		if err != nil {
			failures["read: "+kind(err)]++
			continue
		}
		events += len(log)
		for _, event := range log {
			// Go writes the line dsh wrote: re-encoding is byte-identical.
			line, err := encodeLine(event)
			if err != nil || string(line) != string(event.Raw) {
				reencoded++
			}
		}
		view, err := ModelView(log)
		if err != nil {
			failures["model view: "+kind(err)]++
			continue
		}
		messages += len(view)
		seen, err := Transcript(log)
		if err != nil {
			failures["transcript: "+kind(err)]++
			continue
		}
		transcript += len(seen)
		for _, event := range log {
			if event.SurfaceOp != nil && event.SurfaceOp.Replace {
				replaced++
			}
		}
		state, err := State(log)
		if err != nil {
			failures["state: "+kind(err)]++
			continue
		}
		stored, err := db.LastTurn(t.Context(), id)
		if err != nil || stored != state {
			failures["last turn differs"]++
		}
		drafts, err := Repair(log)
		if err != nil {
			failures["repair: "+kind(err)]++
			continue
		}
		if state.Open {
			open++
			closers += len(drafts)
			if len(drafts) == 0 {
				failures["open turn without closers"]++
			}
		} else if len(drafts) != 0 {
			failures["closed turn with closers"]++
		}
		// Every repaired tail must be accepted by the write rules.
		if len(drafts) > 0 {
			f, read, err := foldLog(log)
			if err != nil {
				failures["fold: "+kind(err)]++
				continue
			}
			for _, draft := range drafts {
				event, err := draftEvent(draft, f.next(), 1)
				if err == nil {
					var p plan
					if p, err = f.plan(event, read, true); err == nil {
						f.apply(p)
					}
				}
				if err != nil {
					failures["closer refused: "+kind(err)]++
					break
				}
			}
		}
	}
	var keys []string
	for key := range failures {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	t.Logf("sessions=%d events=%d linesNotReencodedByteForByte=%d modelMessages=%d transcriptEvents=%d replacements=%d openTurns=%d closers=%d failureKinds=%d elapsed=%s",
		len(ids), events, reencoded, messages, transcript, replaced, open, closers, len(keys), time.Since(started).Round(time.Millisecond))
	if reencoded != 0 {
		t.Errorf("%d lines do not re-encode byte for byte", reencoded)
	}
	for _, key := range keys {
		t.Errorf("%dx %s", failures[key], key)
	}
}
