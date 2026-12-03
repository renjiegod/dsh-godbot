package host

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

type testClusterLink struct{ failRevoke bool }

func (testClusterLink) Invite(context.Context, string) (map[string]any, error) { return nil, nil }
func (testClusterLink) Members() []map[string]any                              { return []object{{"id": "w1"}, {"id": "w2"}} }
func (l testClusterLink) Revoke(context.Context, string) error {
	if l.failRevoke {
		return errors.New("unlink unavailable")
	}
	return nil
}

func ownerCluster(t *testing.T, r *Runtime, req object) team.Reply {
	t.Helper()
	return r.clusterManage(team.WithRPCCaller(t.Context(), team.BrowserOwner), mustJSON(object{"request": req}))
}
func clusterOwnerOK(t *testing.T, r *Runtime, req object) object {
	t.Helper()
	rep := ownerCluster(t, r, req)
	if !rep.OK {
		t.Fatalf("owner %v: %v", req, rep.Error)
	}
	raw, err := json.Marshal(rep.Value)
	if err != nil {
		t.Fatal(err)
	}
	return parseObject(string(raw))
}

func clusterEvent(job object, seq int, state, summary string) object {
	return object{"id": job["id"], "attempt": job["attempt"], "requirementsRevision": job["requirementsRevision"], "sequence": seq, "state": state, "summary": summary}
}

func TestClusterAutomaticClaimsAndReceipts(t *testing.T) {
	r, dir := openConnectorRuntime(t)
	r.SetClusterLink(testClusterLink{})
	for _, id := range []string{"w1", "w2"} {
		clusterOwnerOK(t, r, object{"action": "enroll", "workerId": id, "capabilities": []string{"system.info"}})
	}
	req := object{"action": "queue", "title": "Inspect host", "criteria": "Report architecture", "capability": "system.info", "requestId": "req1"}
	job := clusterOwnerOK(t, r, req)
	if job["workerId"] != nil || clusterOwnerOK(t, r, req)["id"] != job["id"] {
		t.Fatal(job)
	}
	claims := make(chan string, 2)
	var group sync.WaitGroup
	for _, id := range []string{"w1", "w2"} {
		group.Go(func() {
			v, err := r.ClusterWorker(t.Context(), id, "claim", []byte(`{"capabilities":["system.info"]}`))
			if err != nil {
				t.Error(err)
				return
			}
			got := obj(obj(v)["job"])
			if got != nil {
				if got["id"] != job["id"] || got["workerId"] != id || got["state"] != "claimed" {
					t.Error(got)
				}
				claims <- id
			}
		})
	}
	group.Wait()
	if len(claims) != 1 {
		t.Fatalf("%d workers claimed the job", len(claims))
	}
	id := <-claims
	r.Close()
	r.home.Close()
	home, err := store.OpenHome(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	r, err = Open(t.Context(), Config{Home: home, Vault: r.cfg.Vault})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	r.SetClusterLink(testClusterLink{})
	r.board.start()
	rerun, err := r.ClusterWorker(t.Context(), id, "claim", []byte(`{"capabilities":["system.info"]}`))
	if err != nil || obj(obj(rerun)["job"])["id"] != job["id"] {
		t.Fatalf("claim replay %v %v", rerun, err)
	}
	for _, evt := range []object{clusterEvent(job, 1, "running", "Checking OS"), clusterEvent(job, 2, "completed", "linux arm64"), clusterEvent(job, 2, "completed", "linux arm64")} {
		if _, err := r.ClusterWorker(t.Context(), id, "report", mustJSON(evt)); err != nil {
			t.Fatalf("%v: %s", evt, err)
		}
	}
	if _, err := r.ClusterWorker(t.Context(), id, "report", mustJSON(clusterEvent(job, 2, "completed", "changed"))); err == nil {
		t.Fatal("conflicting replay")
	}
	var state, proof string
	if err := r.home.Main.QueryRow("SELECT json_extract(meta,'$.work.state'),json_extract(meta,'$.work.evidence') FROM board_cards WHERE number=?", cardNumber(str(job["cardId"]))).Scan(&state, &proof); err != nil {
		t.Fatal(err)
	}
	if state != "review" || !strings.Contains(proof, "linux arm64") {
		t.Fatalf("%s %s", state, proof)
	}
	var comments int
	if err := r.home.Main.QueryRow("SELECT count(*) FROM board_comments WHERE json_extract(data,'$.clusterJobId')=?", job["id"]).Scan(&comments); err != nil || comments != 2 {
		t.Fatalf("comments %d %v", comments, err)
	}
}

func TestClusterBoardParentDependencyAndRevocation(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	r.SetClusterLink(testClusterLink{failRevoke: true})
	for _, caller := range []team.Caller{team.RemotePeer, team.PhoneOwner, 0} {
		res := r.clusterManage(team.WithRPCCaller(t.Context(), caller), json.RawMessage(`{"request":{"action":"list"}}`))
		if res.OK || res.Error.Code != "bot/forbidden" {
			t.Fatal(res)
		}
	}
	if res := ownerCluster(t, r, object{"action": "enroll", "workerId": "stranger", "capabilities": []string{"x"}}); res.OK {
		t.Fatal("unpaired worker enrolled")
	}
	clusterOwnerOK(t, r, object{"action": "enroll", "workerId": "w1", "capabilities": []string{"system.info"}})
	draft := func(req object) string {
		t.Helper()
		value, err := r.board.action(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		m := obj(value)
		if item := obj(m["item"]); item != nil {
			m = item
		}
		if str(m["id"]) == "" {
			t.Fatalf("draft %+v", m)
		}
		return str(m["id"])
	}
	parent := draft(object{"op": "create", "requestId": "parent", "title": "Coordinate checks", "criteria": "Collect platform results"})
	blocked := draft(object{"op": "create", "requestId": "dependent", "title": "Check output", "criteria": "Collect output", "blockedBy": []any{parent}})
	res := ownerCluster(t, r, object{"action": "queue", "workerId": "w1", "requestId": "blocked", "cardId": blocked, "capability": "system.info"})
	if res.OK {
		t.Fatal("unmet dependency dispatched")
	}
	job := clusterOwnerOK(t, r, object{"action": "queue", "workerId": "w1", "requestId": "child", "parentId": parent, "title": "Inspect OS", "criteria": "Collect output", "capability": "system.info"})
	if job["parentId"] != parent {
		t.Fatal(job)
	}
	if _, err := r.ClusterWorker(t.Context(), "w1", "claim", []byte(`{"capabilities":["system.info"]}`)); err != nil {
		t.Fatal(err)
	}
	check := mustJSON(clusterEvent(job, 1, "running", ""))
	active, err := r.ClusterWorker(t.Context(), "w1", "check", check)
	if err != nil || obj(active)["active"] != true {
		t.Fatal(active, err)
	}
	cancelled := clusterOwnerOK(t, r, object{"action": "cancel", "id": job["id"]})
	if cancelled["state"] != "cancelled" {
		t.Fatal(cancelled)
	}
	active, err = r.ClusterWorker(t.Context(), "w1", "check", check)
	if err != nil || obj(active)["active"] != false {
		t.Fatal(active, err)
	}
	next := clusterOwnerOK(t, r, object{"action": "queue", "requestId": "retry", "workerId": "w1", "capability": "system.info", "cardId": job["cardId"]})
	if !sameNumber(next["attempt"], num(job["attempt"])+1) {
		t.Fatalf("same attempt %v %v", next, job)
	}
	if _, err := r.ClusterWorker(t.Context(), "w1", "report", mustJSON(clusterEvent(job, 1, "completed", "obsolete"))); err == nil {
		t.Fatal("stale worker completed a superseded attempt")
	}
	if res := ownerCluster(t, r, object{"action": "revoke", "workerId": "w1"}); res.OK {
		t.Fatal("expected transport revoke error")
	}
	if _, err := r.ClusterWorker(t.Context(), "w1", "claim", []byte(`{"capabilities":["system.info"]}`)); err == nil {
		t.Fatal("grant still active after revoke")
	}
}
