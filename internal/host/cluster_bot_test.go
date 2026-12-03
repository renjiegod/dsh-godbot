package host

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestClusterHostedBotReturnsBoardEvidence(t *testing.T) {
	ctx := t.Context()
	model := fakemessages.Start(t)
	const expected = "Both inputs agree that the target is arm64."
	isCluster := func(c fakemessages.Call) bool { return strings.HasPrefix(c.Session(), "cluster-job-") }
	model.Respond(func(_ context.Context, c fakemessages.Call) any {
		if !isCluster(c) {
			return fakemessages.DefaultReply
		}
		if len(c.Request().Tools) != 0 || !strings.Contains(c.LastUserInput(), "Compare the two target names") || !strings.Contains(c.LastUserInput(), "aarch64 and arm64") {
			t.Errorf("Unexpected cluster prompt or tools on session %s", c.Session())
		}
		return expected
	})
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	if err := home.Write(ctx, func(tx *store.WriteTx) error {
		return tx.PutModelConfig("llm-deepseek", mustJSON(object{"id": "llm-deepseek", "config": object{"baseURL": model.URL}}))
	}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Home: home, Keys: VaultKeys{Home: home, Vault: &secrets.Vault{Path: filepath.Join(home.Dir, "vault.json"), Keyring: &secrets.MemoryKeyring{}},
		Env: func(name string) (string, bool) { return "fixture-key", name == "DEEPSEEK_API_KEY" }}}
	worker, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	bot, err := worker.createBot(ctx, botOptions{name: "Target reviewer", role: "Compare build targets", model: "deepseek-official/deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}

	coordinator, _ := openConnectorRuntime(t)
	coordinator.SetClusterLink(testClusterLink{})
	clusterOwnerOK(t, coordinator, object{"action": "enroll", "workerId": "w1", "capabilities": []string{"review"}})
	job := clusterOwnerOK(t, coordinator, object{"action": "queue", "workerId": "w1", "requestId": "review-test", "capability": "review",
		"title": "Compare the two target names", "criteria": "State whether the inputs agree", "description": "aarch64 and arm64"})
	claim, err := coordinator.ClusterWorker(ctx, "w1", "claim", mustJSON(object{"capabilities": []string{"review"}}))
	if err != nil {
		t.Fatal(err)
	}
	task := obj(obj(claim)["job"])
	task["coordinatorId"] = "coordinator-test"
	answer, err := worker.RunClusterBot(ctx, str(bot["id"]), mustJSON(task))
	if err != nil || answer != expected {
		t.Fatalf("worker result %q %v", answer, err)
	}
	again, err := worker.RunClusterBot(ctx, str(bot["id"]), mustJSON(task))
	if err != nil || again != answer || len(fakemessages.Matching(model.Calls(), isCluster)) != 1 {
		t.Fatalf("receipt replay %q %v, %d model calls", again, err, len(fakemessages.Matching(model.Calls(), isCluster)))
	}
	if _, err := coordinator.ClusterWorker(ctx, "w1", "report", mustJSON(clusterEvent(job, 1, "completed", answer))); err != nil {
		t.Fatal(err)
	}
	for _, db := range []*store.Home{worker.home, coordinator.home} {
		var count int
		if err := db.Main.QueryRow("SELECT count(*) FROM board_cards WHERE json_extract(meta,'$.work.state')='review' AND instr(json_extract(meta,'$.work.evidence'),?)>0", expected).Scan(&count); err != nil || count != 1 {
			t.Fatalf("board evidence count %d %v", count, err)
		}
	}
	task["description"] = "changed request"
	if _, err := worker.RunClusterBot(ctx, str(bot["id"]), mustJSON(task)); err == nil || len(fakemessages.Matching(model.Calls(), isCluster)) != 1 {
		t.Fatal("conflicting retry was accepted")
	}
}
