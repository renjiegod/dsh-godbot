package cli

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func lifecycle(id, state string) *claudeLine {
	return &claudeLine{Type: "command_lifecycle", CommandUUID: id, State: state}
}

func settled(t *testing.T, turns *claudeTurns, origin bool) (string, []string) {
	t.Helper()
	turn, finished, ok := turns.settle(origin)
	if !ok {
		return "", nil
	}
	return turn, finished
}

// The sequences follow what Claude Code 2.1.330 printed in stream-json
// (test/external/claude-turns.test.js).
func TestClaudeTurnAttribution(t *testing.T) {
	t.Run("a resumed CLI reporting its predecessor's task does not answer the waiting prompt", func(t *testing.T) {
		turns := newClaudeTurns()
		mustEqual(t, "turn", turns.write("p1", false), "p1")
		turns.observe(&claudeLine{Type: "system", Subtype: "task_notification", Status: "stopped"})
		turns.observe(lifecycle("p1", "queued"))
		turns.observe(&claudeLine{Type: "system", Subtype: "init"})
		if turn, _ := settled(t, turns, true); turn != "" {
			t.Fatal("the task-notification turn answered the prompt")
		}
		mustEqual(t, "busy", turns.busy(), true)
		turns.observe(lifecycle("p1", "started"))
		turns.observe(&claudeLine{Type: "system", Subtype: "status", Status: "requesting", UserMessageUUIDs: []string{"p1"}})
		mustEqual(t, "owner", turns.owner(), "p1")
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p1["p1"]`)
		turns.observe(lifecycle("p1", "completed"))
		mustEqual(t, "busy", turns.busy(), false)
	})
	t.Run("a turn the CLI starts by itself is background, idle or ahead of a queued prompt", func(t *testing.T) {
		turns := newClaudeTurns()
		turns.write("p1", false)
		turns.observe(lifecycle("p1", "queued"))
		turns.observe(lifecycle("p1", "started"))
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p1["p1"]`)
		turns.observe(lifecycle("p1", "completed"))
		turns.observe(&claudeLine{Type: "system", Subtype: "status", Status: "requesting", UserMessageUUIDs: nil})
		mustEqual(t, "owner while idle", turns.owner(), "")
		if turn, _ := settled(t, turns, true); turn != "" {
			t.Fatal("the CLI's own turn answered a prompt")
		}
		turns.write("p2", false)
		turns.observe(lifecycle("p2", "queued"))
		mustEqual(t, "owner ahead of p2", turns.owner(), "")
		if turn, _ := settled(t, turns, true); turn != "" {
			t.Fatal("the CLI's own turn answered p2")
		}
		turns.observe(lifecycle("p2", "started"))
		mustEqual(t, "owner", turns.owner(), "p2")
		turn, finished = settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p2["p2"]`)
	})
	t.Run("a steer folded into the running turn is answered by it", func(t *testing.T) {
		turns := newClaudeTurns()
		turns.write("p1", false)
		turns.observe(lifecycle("p1", "queued"))
		turns.observe(lifecycle("p1", "started"))
		mustEqual(t, "joins", turns.write("s1", true), "p1")
		turns.observe(lifecycle("s1", "queued"))
		turns.observe(&claudeLine{Type: "user", IsReplay: true, UUID: "s1"})
		turns.observe(lifecycle("s1", "started"))
		mustEqual(t, "due", turns.observe(lifecycle("s1", "completed")), "")
		mustEqual(t, "owner", turns.owner(), "p1")
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p1["p1"]`)
		turns.observe(lifecycle("p1", "completed"))
		mustEqual(t, "busy", turns.busy(), false)
	})
	t.Run("a steer run as the next turn keeps its prompt open until that turn ends", func(t *testing.T) {
		turns := newClaudeTurns()
		turns.write("p3", false)
		turns.observe(lifecycle("p3", "queued"))
		turns.observe(lifecycle("p3", "started"))
		mustEqual(t, "joins", turns.write("s2", true), "p3")
		turns.observe(lifecycle("s2", "queued"))
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p3null`)
		mustEqual(t, "busy", turns.busy(), true)
		turns.observe(lifecycle("p3", "completed"))
		turns.observe(lifecycle("s2", "started"))
		mustEqual(t, "owner", turns.owner(), "p3")
		turn, finished = settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p3["p3"]`)
		mustEqual(t, "a later prompt", turns.write("p4", true), "p4")
	})
	t.Run("only the latest prompt can be steered while a stopped one finishes", func(t *testing.T) {
		turns := newClaudeTurns()
		turns.write("stopped", false)
		turns.observe(lifecycle("stopped", "queued"))
		turns.observe(lifecycle("stopped", "started"))
		turns.write("next", false)
		turns.observe(lifecycle("next", "queued"))
		mustEqual(t, "busy", turns.busy(), true)
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `stopped["stopped"]`)
		turns.observe(lifecycle("next", "started"))
		mustEqual(t, "owner", turns.owner(), "next")
		turn, finished = settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `next["next"]`)
		mustEqual(t, "busy", turns.busy(), false)
	})
	t.Run("without lifecycle reports a result answers everything written since the last", func(t *testing.T) {
		turns := newClaudeTurns()
		turns.write("p1", false)
		mustEqual(t, "owner", turns.owner(), "p1")
		turn, finished := settled(t, turns, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p1["p1"]`)
		mustEqual(t, "owner after", turns.owner(), "")
		if turn, _ := settled(t, turns, false); turn != "" {
			t.Fatal("a result with nothing written answered a prompt")
		}
	})
	t.Run("a prompt that leaves the queue without running ends", func(t *testing.T) {
		dropped := newClaudeTurns()
		dropped.write("p1", false)
		dropped.observe(lifecycle("p1", "queued"))
		mustEqual(t, "due", dropped.observe(lifecycle("p1", "completed")), "p1")
		mustEqual(t, "busy", dropped.busy(), false)
		unreported := newClaudeTurns()
		unreported.write("p1", false)
		unreported.observe(lifecycle("p1", "queued"))
		turn, finished := settled(t, unreported, false)
		mustEqual(t, "answer", turn+jsonOf(finished), `p1["p1"]`)
	})
}

// fake-claude-turns.mjs runs turns nobody sent it, folds steering into its turn or
// runs it next, and reports background tasks the way Claude Code 2.1.330 does.
func TestClaudeSelfStartedTurnsAndSteering(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-turns.mjs"), OpenOptions{})
	start(t, s, "bg", "BACKGROUND task")
	r.wait(t, "the end", is(EventDone, "bg"))
	mustEqual(t, "text", turnText(r, "bg"), "started a background task")
	// The task ends and wakes the model while no prompt waits: its output answers no
	// prompt and comes whole, and its end carries the usage.
	result := r.wait(t, "the CLI's own turn", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "result" })
	if u := result.Background.Usage; u == nil || u.InputTokens != 3 || u.OutputTokens != 2 {
		t.Fatalf("usage %+v", u)
	}
	mustEqual(t, "the CLI's own words", backgroundText(r), "autonomous: the background task finished")
	if s.Running() {
		t.Fatal("the CLI's own turn counts as running")
	}

	start(t, s, "next", "next")
	r.wait(t, "the end", is(EventDone, "next"))
	mustEqual(t, "text", turnText(r, "next"), "reply: next")

	// A steer the CLI could not join runs after the answer, in the same prompt.
	start(t, s, "stream", "STREAM please")
	r.wait(t, "the first text", is(EventText, "stream"))
	must(t, s.Steer(context.Background(), "stream", []Input{TextInput("and then PONG")}))
	r.wait(t, "the end", is(EventDone, "stream"))
	if n := len(r.all(is(EventDone, "stream"))); n != 1 {
		t.Fatalf("%d ends", n)
	}
	if text := turnText(r, "stream"); !regexp.MustCompile(`(?s)streams slowly.*reply: and then PONG$`).MatchString(text) {
		t.Fatalf("text %q", text)
	}

	// A steer the CLI folds into the running turn.
	start(t, s, "merge", "MERGE please")
	r.wait(t, "the running tool", is(EventTool, "merge"))
	must(t, s.Steer(context.Background(), "merge", []Input{TextInput("also this")}))
	r.wait(t, "the end", is(EventDone, "merge"))
	mustEqual(t, "text", turnText(r, "merge"), "merged: also this")
}

// A resumed CLI first reports the task its predecessor left running, in a turn of
// its own that ends before the prompt runs.
func TestClaudeResumedCLIAnswersThePromptNotTheLeftoverTask(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-turns.mjs"), OpenOptions{ResumeID: "orphan-" + uuid.NewString()})
	start(t, s, "A", "how much longer")
	mustEqual(t, "status", r.wait(t, "the end", is(EventDone, "A")).Status, "completed")
	mustEqual(t, "text", turnText(r, "A"), "reply: how much longer")
	start(t, s, "B", "BACKGROUND task")
	r.wait(t, "the end", is(EventDone, "B"))
	time.Sleep(300 * time.Millisecond)
	start(t, s, "C", "next")
	r.wait(t, "the end", is(EventDone, "C"))
	mustEqual(t, "text", turnText(r, "C"), "reply: next")
	for _, e := range r.all(is(EventText, "")) {
		if strings.Contains(e.Text, "autonomous") {
			t.Fatalf("the CLI's own words reached a prompt: %q", e.Text)
		}
	}
}

// Background tasks: listed, their output read and stopped through the CLI's
// control requests, and stale once they end (SEM-SUB-006).
func TestClaudeBackgroundTasks(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-turns.mjs"), OpenOptions{})
	start(t, s, "task", "TASK please")
	r.wait(t, "the end", is(EventDone, "task"))
	tasks := r.wait(t, "the task list", func(e Event) bool { return e.Type == EventTasks && len(e.Tasks) == 1 }).Tasks
	// The CLI lists a task before its task_started names the call that started it;
	// the two are joined when the list is read.
	listed := s.Tasks()
	if len(listed) != 1 || listed[0].ID != tasks[0].ID {
		t.Fatalf("listed %+v", listed)
	}
	task := listed[0]
	mustEqual(t, "kind", task.Kind, "shell")
	mustEqual(t, "title", task.Title, "Run the e2e suite")
	mustEqual(t, "command", task.Command, "npm run test:e2e")
	mustEqual(t, "output", task.Output, true)
	var out TaskOutput
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(out.Output, "line 2"); {
		if time.Now().After(deadline) {
			t.Fatalf("output %+v", out)
		}
		time.Sleep(100 * time.Millisecond)
		var err error
		out, err = s.TaskOutput(context.Background(), task.ID)
		must(t, err)
	}
	if strings.Contains(out.Output, "\x1b") || out.TotalBytes < out.ShownBytes || out.ShownBytes == len(out.Output) {
		t.Fatalf("the output is not plain text: %+v", out)
	}
	must(t, s.StopTask(context.Background(), task.ID))
	r.wait(t, "the empty task list", func(e Event) bool { return e.Type == EventTasks && len(e.Tasks) == 0 })
	r.wait(t, "the CLI's own reply", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "result" })
	if own := backgroundText(r); own != "autonomous: the background task was stopped" {
		t.Fatalf("the CLI's own words: %q", own)
	}
	if _, err := s.TaskOutput(context.Background(), task.ID); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("output of an ended task: %v", err)
	}
	if err := s.StopTask(context.Background(), task.ID); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("stop of an ended task: %v", err)
	}
	if len(s.Tasks()) != 0 {
		t.Fatal("the ended task is still listed")
	}

	// Ambient and off-host tasks do not keep the process.
	start(t, s, "ambient", "AMBIENT OFF_HOST")
	r.wait(t, "the end", is(EventDone, "ambient"))
	if tasks := s.Tasks(); len(tasks) != 0 {
		t.Fatalf("listed %+v", tasks)
	}
}

func backgroundText(r *recorder) string {
	var own strings.Builder
	for _, e := range r.all(func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "text" }) {
		own.WriteString(e.Background.Text)
	}
	return own.String()
}
