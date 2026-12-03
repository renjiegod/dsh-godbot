package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type workerConfig struct {
	Identity identity `json:"identity"`
	Server   string   `json:"server,omitempty"`
	PeerID   string   `json:"peerId,omitempty"`
	PeerKey  string   `json:"peerKey,omitempty"`
	Name     string   `json:"name"`
}

func (w workerConfig) validate() error {
	if err := w.Identity.validate(); err != nil {
		return err
	}
	if w.PeerID == "" {
		return nil
	}
	id, err := linkproto.DeviceIDFor(w.PeerKey)
	if err != nil || id != w.PeerID {
		return errors.New("invalid saved coordinator identity")
	}
	_, err = linkproto.MachineRelayURL(w.Server)
	return err
}

type connection interface {
	Call(context.Context, string, any) (json.RawMessage, error)
	Done() <-chan struct{}
	Close()
}

func (c workerConfig) connect(ctx context.Context, code *string) (connection, error) {
	client, err := link.DialClient(ctx, link.ClientOptions{URL: c.Server, Identity: c.Identity.DeviceIdentity, AccessToken: c.Identity.Token, PeerID: c.PeerID, PeerKey: c.PeerKey, Hello: linkproto.HandshakeHello{Name: &c.Name, PairingCode: code}})
	if err != nil {
		return nil, err
	}
	reply, err := rpc(ctx, client, "hello", map[string]any{})
	var info struct {
		Protocol int
		ID       string
	}
	if err == nil {
		err = json.Unmarshal(reply, &info)
	}
	if err == nil && (info.Protocol != 1 || info.ID != c.Identity.DeviceID) {
		err = errors.New("incompatible cluster coordinator")
	}
	if err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

func rpc(ctx context.Context, c connection, method string, params any) (json.RawMessage, error) {
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Call(call, "cluster."+method, params)
}

func workerPath(home string) string { return filepath.Join(home, "cluster", "worker", "identity.json") }

// Join uses a separate identity from team and desktop control. Persist it before
// consuming the one-time offer so a dropped reply can be retried with the same key.
func Join(ctx context.Context, home, name, uri string) (string, error) {
	offer, err := linkproto.ParseClusterPairingURI(strings.TrimSpace(uri))
	if err != nil {
		return "", err
	}
	var w workerConfig
	path := workerPath(home)
	err = loadJSON(path, &w)
	if errors.Is(err, os.ErrNotExist) {
		w.Identity, err = newIdentity()
		if err == nil {
			err = saveJSON(path, w)
		}
	}
	if err != nil {
		return "", err
	}
	if err = w.Identity.validate(); err != nil {
		return "", err
	}
	if w.PeerID != "" && w.PeerID != offer.HostDeviceID {
		return "", errors.New("leave this cluster before joining another coordinator")
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	w.Name, w.Server, w.PeerID, w.PeerKey = name, offer.Server, offer.HostDeviceID, offer.HostKey
	client, err := w.connect(ctx, &offer.Code)
	if err != nil {
		return "", err
	}
	defer client.Close()
	return w.Identity.DeviceID, saveJSON(path, w)
}

func Leave(home string) error {
	err := os.Remove(workerPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func Status(home string) (map[string]any, error) {
	var c workerConfig
	err := loadJSON(workerPath(home), &c)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"enrolled": false}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return map[string]any{"enrolled": c.PeerID != "", "workerId": c.Identity.DeviceID, "coordinatorId": c.PeerID, "name": c.Name, "slots": 1}, nil
}

type job struct {
	Title       string `json:"title"`
	Criteria    string `json:"criteria"`
	Description string `json:"description"`
	ID          string `json:"id"`
	CardID      string `json:"cardId"`
	Attempt     int    `json:"attempt"`
	Revision    int    `json:"requirementsRevision"`
	Capability  string `json:"capability"`
}

func report(ctx context.Context, c connection, r receipt) error {
	// Only send protocol fields; the command line and workspace stay local.
	params := map[string]any{"id": r.ID, "attempt": r.Attempt, "requirementsRevision": r.Revision, "sequence": r.Sequence, "state": r.State, "summary": r.Summary}
	if len(r.Artifacts) > 0 {
		params["artifacts"] = r.Artifacts
	}
	raw, err := rpc(ctx, c, "report", params)
	if err != nil {
		return err
	}
	var ack struct{ Accepted bool }
	if json.Unmarshal(raw, &ack) != nil || !ack.Accepted {
		return errors.New("coordinator did not acknowledge the report")
	}
	return nil
}
func callCode(err error) string {
	var e *link.CallError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
func replay(ctx context.Context, c connection, j journal, r receipt) error {
	if r.State == "running" {
		// A crash or lost response may have preceded the very first progress
		// commit. Re-send the identical sequence before publishing the outcome.
		if err := report(ctx, c, r); err != nil {
			if callCode(err) == "bot/stale" {
				return j.acknowledge(r)
			}
			return err
		}
		// We persisted the intent before starting the process. After a process
		// crash neither its exit status nor an external effect can be inferred.
		r.State, r.Summary, r.Sequence = "failed", "Worker interrupted. Check the original workspace and any external effects before issuing another attempt.", r.Sequence+1
		if err := j.update(r); err != nil {
			return err
		}
	}
	err := report(ctx, c, r)
	if err != nil && callCode(err) != "bot/stale" {
		return err
	}
	return j.acknowledge(r)
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Run pulls work from the enrolled coordinator, executes at most one fixed
// local profile at a time, and replays pending receipts before claiming more.
func Run(ctx context.Context, home string, profiles Profiles, log func(string)) error {
	return RunHosted(ctx, home, profiles, nil, log)
}

// RunHosted enables Bot delegation only when the local host supplies its own
// dispatcher. A coordinator cannot select a Bot or replace a profile's binding.
func RunHosted(ctx context.Context, home string, profiles Profiles, runBot RunBot, log func(string)) error {
	bound := make(Profiles, len(profiles))
	for name, p := range profiles {
		if p.BotID != "" && runBot == nil {
			return errors.New("the Bot profiles require godbot serve --writable --cluster-worker-profiles FILE")
		}
		p.runBot = runBot
		bound[name] = p
	}
	var config workerConfig
	if err := loadJSON(workerPath(home), &config); err != nil {
		return err
	}
	if err := config.validate(); err != nil {
		return err
	}
	if config.PeerID == "" {
		return errors.New("join a cluster first")
	}
	j, err := openJournal(home, config.PeerID, config.Identity.DeviceID)
	if err != nil {
		return err
	}
	defer j.db.Close()
	last := ""
	for ctx.Err() == nil {
		client, err := config.connect(ctx, nil)
		if err == nil {
			err = workSession(ctx, client, j, bound, func(ctx context.Context) (connection, error) { return config.connect(ctx, nil) })
			client.Close()
		}
		if ctx.Err() != nil {
			break
		}
		if err != nil && err.Error() != last {
			last = err.Error()
			if log != nil {
				log(last)
			}
		}
		if !wait(ctx, 3*time.Second) {
			break
		}
	}
	return nil
}

type reconnect func(context.Context) (connection, error)

func workSession(ctx context.Context, c connection, j journal, profiles Profiles, dial reconnect) error {
	caps := []string{"system.info"}
	for name := range profiles {
		caps = append(caps, name)
	}
	slices.Sort(caps)
	for ctx.Err() == nil {
		r, pending, err := j.pending()
		if err != nil {
			return err
		}
		if pending {
			if err = replay(ctx, c, j, r); err != nil {
				return err
			}
			continue
		}
		raw, err := rpc(ctx, c, "claim", map[string]any{"capabilities": caps, "slots": 1})
		if err != nil {
			return err
		}
		var claim struct {
			Job *job `json:"job"`
		}
		if err = json.Unmarshal(raw, &claim); err != nil {
			return err
		}
		if claim.Job == nil {
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-c.Done():
				timer.Stop()
				return errors.New("cluster transport closed")
			case <-timer.C:
			}
			continue
		}
		task := *claim.Job
		if task.ID == "" || len(task.ID) > 180 || task.Attempt < 1 || task.Revision < 1 || !slices.Contains(caps, task.Capability) {
			return errors.New("coordinator returned an invalid or unauthorized task")
		}
		r, fresh, err := j.begin(task)
		if err != nil {
			return err
		}
		if !fresh {
			if err = replay(ctx, c, j, r); err != nil {
				return err
			}
			continue
		}
		if err = report(ctx, c, r); err != nil {
			return err
		}
		out := executeWithLink(ctx, c, r, profiles, dial, j.coordinator)
		r.State, r.Summary, r.Artifacts = out.state, out.summary, out.artifacts
		r.Sequence++
		if err = j.update(r); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Keep executing a bounded, already acknowledged local task during an outage.
// A successful reconnect checks this exact attempt before allowing it to run on.
func executeWithLink(ctx context.Context, c connection, r receipt, profiles Profiles, dial reconnect, coordinator string) outcome {
	if r.Capability == "system.info" {
		host, _ := os.Hostname()
		return outcome{state: "completed", summary: fmt.Sprintf("%s: %s/%s, %d logical CPUs", host, runtime.GOOS, runtime.GOARCH, runtime.NumCPU())}
	}
	run, cancel := context.WithCancel(ctx)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		peer := c
		defer func() {
			if peer != nil && peer != c {
				peer.Close()
			}
		}()
		for wait(run, 5*time.Second) {
			var err error
			if peer == nil {
				peer, err = dial(run)
			}
			var raw json.RawMessage
			if err == nil {
				raw, err = rpc(run, peer, "check", map[string]any{"id": r.ID, "attempt": r.Attempt, "requirementsRevision": r.Revision})
			}
			if err != nil {
				switch callCode(err) {
				case "bot/forbidden", "bot/stale", "NOT_PAIRED":
					cancel()
					return
				}
				if peer != nil && peer != c {
					peer.Close()
				}
				peer = nil
				continue
			}
			var status struct{ Active bool }
			if json.Unmarshal(raw, &status) != nil || !status.Active {
				cancel()
				return
			}
		}
	}()
	profile := profiles[r.Capability]
	var out outcome
	if profile.BotID != "" {
		out = profile.delegate(run, coordinator, r.job)
	} else {
		out = profile.execute(run)
	}
	cancel()
	<-monitorDone
	return out
}
