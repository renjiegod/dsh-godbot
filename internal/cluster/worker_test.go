package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type testPeer struct {
	offline chan struct{}
	call    func(context.Context, string, any) (json.RawMessage, error)
}

func (p *testPeer) Done() <-chan struct{} { return p.offline }
func (p *testPeer) Close()                {}
func (p *testPeer) Call(ctx context.Context, m string, v any) (json.RawMessage, error) {
	select {
	case <-p.offline:
		return nil, errors.New("relay disconnected")
	default:
		return p.call(ctx, m, v)
	}
}

func testJournal(t *testing.T, home string) journal {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(workerPath(home)), 0700)
	if err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(home, "coordinator", "worker")
	if err != nil {
		t.Fatal(err)
	}
	return j
}
func mustWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineAttemptFinishesAndReplaysBytesWithoutRepeatingCommand(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	const script = "printf x >> executions; while [ ! -f continue ]; do sleep 0.02; done; printf evidence > report.txt"
	profiles := Profiles{"repo.test": {Argv: []string{"/bin/sh", "-c", script}, Workdir: dir, Artifacts: []string{"report.txt"}, TimeoutSeconds: 8}}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	peer := &testPeer{offline: make(chan struct{})}
	var start bool
	peer.call = func(ctx context.Context, method string, _ any) (json.RawMessage, error) {
		switch method {
		case "cluster.claim":
			return json.RawMessage(`{"job":{"id":"job","attempt":1,"requirementsRevision":2,"capability":"repo.test","argv":["this","is","ignored"]}}`), nil
		case "cluster.report":
			start = true
			return json.RawMessage(`{"accepted":true}`), nil
		}
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	j := testJournal(t, home)
	dial := func(context.Context) (connection, error) { return nil, errors.New("offline") }
	ended := make(chan error, 1)
	go func() { ended <- workSession(ctx, peer, j, profiles, dial) }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "executions")); err == nil {
			break
		}
		if !wait(ctx, 10*time.Millisecond) {
			t.Fatal("command never started")
		}
	}
	close(peer.offline)
	mustWrite(t, filepath.Join(dir, "continue"), "")
	if err := <-ended; err == nil || !start {
		t.Fatalf("missing original progress or disconnection: %v", err)
	}
	j.db.Close()
	// Mutate the output after disconnection. Replay must send the original bytes
	// that were captured and persisted, even after a worker process restart.
	mustWrite(t, filepath.Join(dir, "report.txt"), "replacement")
	j = testJournal(t, home)
	defer j.db.Close()
	saved, exists, err := j.pending()
	if err != nil || !exists || saved.State != "completed" || saved.Sequence != 2 || !strings.Contains(saved.Summary, "report.txt") || len(saved.Artifacts) != 1 {
		t.Fatalf("receipt %+v %v", saved, err)
	}
	a := saved.Artifacts[0]
	if a.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("evidence"))) || a.Data != base64.StdEncoding.EncodeToString([]byte("evidence")) {
		t.Fatalf("wrong artifact %+v", a)
	}
	var outcomes []string
	var committed bool
	stop := errors.New("test end")
	peer = &testPeer{offline: make(chan struct{}), call: func(ctx context.Context, method string, args any) (json.RawMessage, error) {
		if method == "cluster.claim" {
			return nil, stop
		}
		raw, _ := json.Marshal(args)
		outcomes = append(outcomes, string(raw))
		if !committed {
			committed = true
			return nil, errors.New("lost terminal acknowledgement")
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}}
	if workSession(ctx, peer, j, profiles, dial) == nil {
		t.Fatal("expected lost acknowledgement")
	}
	if err = workSession(ctx, peer, j, profiles, dial); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if len(outcomes) != 2 || outcomes[0] != outcomes[1] {
		t.Fatal("terminal receipt changed across replay")
	}
	if _, pending, err := j.pending(); err != nil || pending {
		t.Fatalf("undelivered %v %v", pending, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "executions"))
	if string(b) != "x" {
		t.Fatal("local command repeated")
	}
}

func TestInterruptedAttemptAndStaleReports(t *testing.T) {
	j := testJournal(t, t.TempDir())
	defer j.db.Close()
	r, fresh, err := j.begin(job{ID: "one", Attempt: 3, Revision: 2, Capability: "system.info"})
	if err != nil || !fresh {
		t.Fatal(err)
	}
	var states []string
	p := &testPeer{offline: make(chan struct{}), call: func(_ context.Context, m string, v any) (json.RawMessage, error) {
		args := v.(map[string]any)
		states = append(states, args["state"].(string))
		if args["state"] == "failed" {
			return nil, &link.CallError{Code: "bot/stale", Message: "requirements changed"}
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}}
	if err = replay(context.Background(), p, j, r); err != nil {
		t.Fatal(err)
	}
	if strings.Join(states, ",") != "running,failed" {
		t.Fatalf("wrong reconciliation: %v", states)
	}
	if _, pending, err := j.pending(); err != nil || pending {
		t.Fatal("obsolete receipt blocked the worker")
	}
	if got, fresh, err := j.begin(r.job); err != nil || fresh || got.State != "failed" {
		t.Fatal("interrupted intent could be executed again")
	}
}

func TestCoordinatorChecksMembershipAndRejectsOtherServices(t *testing.T) {
	var calls int
	c, err := NewCoordinator(context.Background(), t.TempDir(), "A", func(ctx context.Context, id, method string, p json.RawMessage) (any, error) {
		calls++
		return map[string]any{"job": nil}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	w, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	req := link.Request{DeviceID: w.DeviceID}
	if _, err = c.handle(context.Background(), "cluster.claim", nil, req); callCode(err) != "bot/forbidden" {
		t.Fatal("unpaired worker admitted")
	}
	code, _, err := c.registry.OpenPairing()
	if err != nil {
		t.Fatal(err)
	}
	if !c.registry.Authorize(w.DeviceID, w.PublicKey, linkproto.HandshakeHello{PairingCode: &code}) {
		t.Fatal("pair failed")
	}
	if _, err = c.handle(context.Background(), "bot", nil, req); callCode(err) != "UNKNOWN_METHOD" {
		t.Fatal("cluster worker could call team")
	}
	if _, err = c.handle(context.Background(), "cluster.claim", nil, req); err != nil || calls != 1 {
		t.Fatal(err)
	}
	if err = c.Revoke(context.Background(), w.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.handle(context.Background(), "cluster.claim", nil, req); callCode(err) != "bot/forbidden" || calls != 1 {
		t.Fatal("revocation missed connected worker")
	}
}

func TestBoundedArtifactsAndSource(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%v %s", e, b)
		}
	}
	run("init", "-q")
	run("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	source, err := gitSource(context.Background(), dir)
	if err != nil || !strings.Contains(source, "clean tracked") {
		t.Fatal(source, err)
	}
	mustWrite(t, filepath.Join(dir, "large"), strings.Repeat("x", maxArtifactUpload+1))
	mustWrite(t, filepath.Join(dir, "empty"), "")
	p := Profile{Argv: []string{"/bin/echo", "ok"}, Workdir: dir, GitSource: true, Artifacts: []string{"large", "empty"}}
	out := p.execute(context.Background())
	if out.state != "completed" || !strings.Contains(out.summary, "dirty checkout") || !strings.Contains(out.summary, "49153 bytes") || len(out.artifacts) != 1 || out.artifacts[0].Name != "empty" {
		t.Fatal(out)
	}
	outside := filepath.Join(t.TempDir(), "private")
	mustWrite(t, outside, "private")
	if err := os.Symlink(outside, filepath.Join(dir, "leak")); err != nil {
		t.Fatal(err)
	}
	p.Artifacts = []string{"leak"}
	if out := p.execute(context.Background()); out.state != "failed" || len(out.artifacts) != 0 {
		t.Fatal("symlink escaped")
	}
	for _, path := range []string{"../escape", "/absolute", ".", "a//b", "a\nlog"} {
		if validArtifactName(path) {
			t.Fatalf("unsafe path %q", path)
		}
	}
}

func TestAuthorizationCheckInterruptsProfile(t *testing.T) {
	dir := t.TempDir()
	var once sync.Once
	p := &testPeer{offline: make(chan struct{}), call: func(ctx context.Context, method string, _ any) (json.RawMessage, error) {
		if method != "cluster.check" {
			return nil, errors.New("unexpected call")
		}
		once.Do(func() { mustWrite(t, filepath.Join(dir, "checked"), "") })
		return json.RawMessage(`{"active":false}`), nil
	}}
	profile := Profile{Argv: []string{"/bin/sh", "-c", "sleep 12; echo unexpected > finished"}, Workdir: dir, TimeoutSeconds: 15}
	out := executeWithLink(context.Background(), p, receipt{job: job{ID: "x", Attempt: 1, Revision: 1, Capability: "probe"}}, Profiles{"probe": profile}, nil, "coordinator")
	if out.state != "failed" {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(dir, "checked")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "finished")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled profile finished")
	}
}

func TestOnlyClusterOffersCanEnrollWorkers(t *testing.T) {
	id, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	offer := linkproto.PairingOffer{Server: "wss://relay.example/v1/link", HostDeviceID: id.DeviceID, HostKey: id.PublicKey, Name: "team", Code: "test-code"}
	uri := linkproto.ClusterPairingURI(offer)
	parsed, err := linkproto.ParseClusterPairingURI(uri)
	if err != nil || parsed != offer {
		t.Fatalf("round trip: %v %v", parsed, err)
	}
	for _, other := range []string{linkproto.MachinePairingURI(offer), linkproto.PairingURI(offer), strings.Replace(uri, "wss%3A", "ws%3A", 1)} {
		if _, err := linkproto.ParseClusterPairingURI(other); err == nil {
			t.Fatal("unexpected offer admitted")
		}
	}
	if _, err := linkproto.ParseMachinePairingURI(uri); err == nil {
		t.Fatal("worker offer enrolled a machine controller")
	}
	if _, err := linkproto.ParsePairingURI(uri); err == nil {
		t.Fatal("worker offer enrolled a team controller")
	}
}

func TestOperatorProfilesRejectInvalidSpecifications(t *testing.T) {
	file := filepath.Join(t.TempDir(), "profiles.json")
	for _, raw := range []string{
		`{"system.info":{"argv":["/bin/echo"],"workdir":"/"}}`,
		`{"probe":{"argv":["echo"],"workdir":"/"}}`,
		`{"probe":{"argv":["/bin/echo"],"workdir":"../work"}}`,
		`{"probe":{"argv":["/bin/echo"],"workdir":"/","remoteArgs":true}}`,
		`{"probe":{"argv":["/bin/echo"],"workdir":"/","artifacts":["../escape"]}}`,
		`{"probe":{"argv":["/bin/echo"],"workdir":"/","artifacts":["name:alternate"]}}`,
		`{"probe":{"argv":["/bin/echo"],"workdir":"/","artifacts":["same","same"]}}`,
	} {
		mustWrite(t, file, raw)
		if _, err := ReadProfiles(file); err == nil {
			t.Fatalf("invalid profile accepted: %s", raw)
		}
	}
}

func TestHostedWorkerBindsBotToLocalProfile(t *testing.T) {
	home := t.TempDir()
	j := testJournal(t, home)
	defer j.db.Close()
	file := filepath.Join(t.TempDir(), "profiles.json")
	mustWrite(t, file, `{"review":{"botId":"local-reviewer","timeoutSeconds":20}}`)
	profiles, err := ReadProfiles(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = Run(t.Context(), home, profiles, nil); err == nil || !strings.Contains(err.Error(), "--cluster-worker-profiles") {
		t.Fatal("standalone worker accepted a Bot profile")
	}
	selected := profiles["review"]
	invocations := 0
	selected.runBot = func(ctx context.Context, id string, payload json.RawMessage) (string, error) {
		invocations++
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			return "", err
		}
		if id != "local-reviewer" || body["coordinatorId"] != "coordinator" || body["id"] != "job" || body["title"] != "Review the patch" || body["criteria"] != "summarize changes" || body["description"] != "read only" || body["botId"] != nil {
			t.Fatalf("binding or inputs incorrect: %s %s", id, payload)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 20*time.Second {
			t.Fatal("missing local deadline")
		}
		return "The selected Bot verified the patch.", nil
	}
	profiles["review"] = selected
	finished := false
	stop := errors.New("stop")
	peer := &testPeer{offline: make(chan struct{}), call: func(ctx context.Context, m string, v any) (json.RawMessage, error) {
		if m == "cluster.claim" {
			if finished {
				return nil, stop
			}
			return json.RawMessage(`{"job":{"id":"job","cardId":"GB-4","attempt":1,"requirementsRevision":2,"capability":"review","title":"Review the patch","criteria":"summarize changes","description":"read only","botId":"another-bot","coordinatorId":"forged"}}`), nil
		}
		report := v.(map[string]any)
		if report["state"] == "completed" {
			if report["summary"] != "The selected Bot verified the patch." {
				t.Fatal(report)
			}
			finished = true
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}}
	if err = workSession(t.Context(), peer, j, profiles, nil); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if invocations != 1 || !finished {
		t.Fatalf("got %d invocations, finished=%v", invocations, finished)
	}
}
