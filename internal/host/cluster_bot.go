package host

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

// RunClusterBot is called only by this host's local worker, using the Bot ID from
// its owner-defined profile. Each coordinator attempt gets its own worker card.
func (r *Runtime) RunClusterBot(ctx context.Context, botID string, request json.RawMessage) (string, error) {
	var job struct {
		CoordinatorID string `json:"coordinatorId"`
		ID            string `json:"id"`
		CardID        string `json:"cardId"`
		Attempt       int64  `json:"attempt"`
		Requirements  int64  `json:"requirementsRevision"`
		Capability    string `json:"capability"`
		Title         string `json:"title"`
		Criteria      string `json:"criteria"`
		Description   string `json:"description"`
	}
	if len(request) > 128<<10 || json.Unmarshal(request, &job) != nil || job.CoordinatorID == "" || len(job.CoordinatorID) > 180 ||
		job.ID == "" || len(job.ID) > 180 || job.Attempt < 1 || job.Requirements < 1 || cardNumber(job.CardID) == 0 ||
		!clusterCapability.MatchString(job.Capability) || job.Title == "" || len(job.Title) > 1024 || job.Criteria == "" ||
		len(job.Criteria) > 8192 || len(job.Description) > 16<<10 || botID == "" {
		return "", invalid("Invalid local Bot job.")
	}
	origin := fingerprint([]any{job.CoordinatorID, job.ID, job.Attempt})
	digest := fingerprint([]any{job, botID})
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Minute)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	stop := context.AfterFunc(r.ctx, cancel)
	defer func() { stop(); cancel() }()
	b := r.board
	// A duplicate call may arrive while another invocation is waiting for its
	// model. The first INSERT owns execution; every other caller reads the receipt.
	b.mu.Lock()
	env := b.env()
	var existing object
	var number int64
	err := b.transact(func(t *btx) {
		existing = t.row("SELECT * FROM cluster_bot_runs WHERE origin=?", origin)
		if existing != nil {
			if existing["fingerprint"] != digest {
				throwRefused("This cluster attempt has a different input or local Bot.")
			}
			return
		}
		if env.bots[botID] == nil {
			throwRefused("The Bot selected by this worker profile is unavailable.")
		}
		bound := b.life.create(t, env, sourceKey("cluster-worker", origin), createOptions{title: job.Title, criteria: job.Criteria,
			description: job.Description, owner: botID, source: "cluster-worker"})
		number = bound.number
		meta := t.card(number).meta()
		workOfMeta(meta)["clusterOrigin"] = object{"coordinatorId": job.CoordinatorID, "cardId": job.CardID, "jobId": job.ID, "attempt": job.Attempt, "capability": job.Capability}
		b.life.move(t, env, number, meta, "start", object{"actor": botID, "text": "Started a text-only cluster job."})
		t.exec("INSERT INTO cluster_bot_runs(origin,fingerprint,number,state) VALUES(?,?,?,'running')", origin, digest, number)
	})
	b.mu.Unlock()
	if err != nil {
		return "", err
	}
	if existing != nil {
		return r.clusterBotReceipt(ctx, origin)
	}
	text, runErr := r.clusterBotAnswer(ctx, botID, origin, job.Title, job.Criteria, job.Description)
	if ctx.Err() != nil {
		runErr = ctx.Err()
	}
	text = trimRemoteText(r.redactStored(strings.TrimSpace(text)), 6000)
	if runErr != nil {
		text = trimRemoteText(r.redactStored(runErr.Error()), 2000)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	env = b.env()
	err = b.transact(func(t *btx) {
		row := t.card(number)
		meta := b.life.state(row)
		work := workOfMeta(meta)
		if num(work["attempt"]) != 1 || num(work["requirements"]) != 1 || work["state"] != "running" {
			runErr = errors.New("the worker card changed while the Bot was answering")
			text = runErr.Error()
		}
		state := "completed"
		if runErr != nil {
			state = "failed"
			if work["state"] == "running" && num(work["attempt"]) == 1 {
				b.life.block(t, env, number, meta, "cluster", text)
			}
		} else {
			evidence := firstString(env.bots[botID]["name"], botID) + ": " + text
			b.life.stage(t, env, number, meta, evidence, nil, object{"botId": botID, "clusterOrigin": origin}, botID)
			b.life.report(t, env, number, meta)
		}
		t.exec("UPDATE cluster_bot_runs SET state=?,result=? WHERE origin=?", state, text, origin)
	})
	if err != nil {
		return "", err
	}
	if runErr != nil {
		return "", errors.New(text)
	}
	return text, nil
}

func (r *Runtime) clusterBotAnswer(ctx context.Context, botID, origin, title, criteria, description string) (string, error) {
	var name, role, part string
	r.read(func(st *teamState) {
		if bot := st.bot(botID); bot != nil {
			name, role, part = str(bot["name"]), str(bot["role"]), currentPart(bot)
		}
	})
	if part == "" || r.sandboxConversation(part) {
		return "", refused("Choose a local Bot with an API model for the text worker profile.")
	}
	route, err := (routes{r}).Route(ctx, part)
	if err != nil {
		return "", err
	}
	if isLocalRef(route.Ref()) || remoteRef(route.Ref()) {
		return "", refused("This Bot profile requires an API model with tool-free text generation.")
	}
	// Build from the selected model and the job only. No ordinary conversation,
	// team memory, private instructions, connectors, files or tool schemas enter the request.
	req := llm.Request{Provider: route.Provider, Model: route.Model, ReasoningEffort: route.ReasoningEffort, MaxTokens: 2048,
		SessionID: "cluster-job-" + origin, PinModel: true, Purpose: "cluster",
		System: "You are " + name + ". " + role + "\nComplete the requested text task from the supplied material. Return the result directly."}
	prompt := title + "\n\nAcceptance criteria\n" + criteria
	if description != "" {
		prompt += "\n\nTask details\n" + description
	}
	return r.loop.AnswerText(ctx, req, prompt)
}

func (r *Runtime) clusterBotReceipt(ctx context.Context, origin string) (string, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var state, text string
		if err := r.home.Main.QueryRowContext(ctx, "SELECT state,result FROM cluster_bot_runs WHERE origin=?", origin).Scan(&state, &text); err != nil {
			return "", err
		}
		switch state {
		case "completed":
			return text, nil
		case "failed":
			return "", errors.New(text)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

// A model request left in progress by a previous process has an uncertain
// outcome. Preserve its card and require a new coordinator attempt.
func (b *board) recoverClusterBots() {
	env := b.env()
	err := b.transact(func(t *btx) {
		for _, run := range t.rows("SELECT origin,number FROM cluster_bot_runs WHERE state='running'") {
			number := num(run["number"])
			meta := b.life.state(t.card(number))
			reason := "The worker restarted before the Bot recorded its result."
			if workOfMeta(meta)["state"] == "running" {
				b.life.block(t, env, number, meta, "cluster", reason)
			}
			t.exec("UPDATE cluster_bot_runs SET state='failed',result=? WHERE origin=?", reason, run["origin"])
		}
	})
	if err != nil {
		b.r.warn("godbot: cluster worker receipt recovery: %s", err)
	}
}
