package host

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/renjiegod/godbot/internal/team"
)

// ClusterLink manages only the dedicated, authenticated worker transport.
// A transport pairing identifies a worker; its work grant is stored separately.
type ClusterLink interface {
	Invite(context.Context, string) (map[string]any, error)
	Members() []map[string]any
	Revoke(context.Context, string) error
}

func (r *Runtime) SetClusterLink(link ClusterLink) {
	r.clusterOwnerMu.Lock()
	defer r.clusterOwnerMu.Unlock()
	r.clusterLink = link
}

func (e refusal) ClusterCode() string { return e.code }

var clusterCapability = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func clusterCaps(raw any) ([]string, error) {
	input, ok := raw.([]any)
	if !ok || len(input) > 64 {
		return nil, invalid("Supply a list of up to 64 worker capabilities.")
	}
	caps := make([]string, 0, len(input))
	for _, v := range input {
		if !clusterCapability.MatchString(str(v)) {
			return nil, invalid("A capability must be a short identifier.")
		}
		caps = append(caps, str(v))
	}
	slices.Sort(caps)
	return slices.Compact(caps), nil
}

func (r *Runtime) clusterManage(ctx context.Context, args json.RawMessage) team.Reply {
	if team.RPCCaller(ctx) != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Only the signed-in profile owner can manage this cluster.")
	}
	var body struct {
		Request object `json:"request"`
		Args    struct {
			Request object `json:"request"`
		} `json:"args"`
	}
	if err := json.Unmarshal(args, &body); err != nil {
		return team.Failure("bot/invalid", "Choose a cluster action.")
	}
	req := body.Request
	if req == nil {
		req = body.Args.Request
	}
	action, id := str(req["action"]), str(req["workerId"])
	r.clusterOwnerMu.Lock()
	defer r.clusterOwnerMu.Unlock()
	if r.clusterLink == nil || r.board == nil || r.board.isClosed() {
		return team.Failure("bot/unavailable", "The cluster coordinator is unavailable.")
	}
	switch action {
	case "invite":
		value, err := r.clusterLink.Invite(ctx, str(req["relay"]))
		if err != nil {
			return team.Failure("bot/refused", err.Error())
		}
		return team.Success(value)
	case "members":
		return team.Success(r.clusterLink.Members())
	case "enroll":
		if !slices.ContainsFunc(r.clusterLink.Members(), func(m object) bool { return str(m["id"]) == id && id != "" }) {
			return team.Failure("bot/forbidden", "Pair this worker before granting it work.")
		}
	case "list", "queue", "cancel", "revoke", "artifact":
	default:
		return team.Failure("bot/invalid", "Unknown cluster action.")
	}
	value, err := r.board.clusterOwner(req)
	if err == nil && action == "revoke" {
		if err = r.clusterLink.Revoke(ctx, id); err != nil {
			return team.Failure("bot/refused", "Work access has been revoked. Removing the transport pairing failed: "+err.Error())
		}
	}
	return reply(value, err)
}

func clusterGrant(row object) object {
	if row == nil {
		return nil
	}
	for _, field := range []string{"capabilities", "advertisedCapabilities"} {
		var caps []string
		must(json.Unmarshal([]byte(str(row[field])), &caps))
		row[field] = caps
	}
	row["enabled"] = num(row["enabled"]) == 1
	return row
}

func clusterJob(t *btx, job object) object {
	out := parseObject(job["snapshot"])
	for _, k := range []string{"id", "workerId", "capability", "attempt", "requirementsRevision", "sequence", "state", "summary", "createdAt", "updatedAt"} {
		out[k] = job[k]
	}
	out["cardId"] = cardID(num(job["number"]))
	if job["state"] == "completed" {
		out["artifacts"] = listClusterArtifacts(t, str(job["id"]))
	}
	return out
}

func (b *board) clusterOwner(req object) (any, error) {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.warm()
	env := b.env()
	var out any
	err := b.transact(func(t *btx) {
		id, action := str(req["workerId"]), str(req["action"])
		if action == "list" {
			workers, jobs := []object{}, []object{}
			for _, row := range t.rows("SELECT * FROM cluster_workers ORDER BY name,id") {
				workers = append(workers, clusterGrant(row))
			}
			for _, job := range t.rows("SELECT * FROM cluster_jobs ORDER BY createdAt DESC,rowid DESC LIMIT 200") {
				if env.cardAllowed(t.card(num(job["number"]))) {
					jobs = append(jobs, clusterJob(t, job))
				}
			}
			out = object{"workers": workers, "jobs": jobs}
			return
		}
		if action == "artifact" {
			job := t.row("SELECT * FROM cluster_jobs WHERE id=?", str(req["id"]))
			if job == nil || !env.cardAllowed(t.card(num(job["number"]))) {
				throw(errDenied)
			}
			out = loadClusterArtifact(t, str(job["id"]), str(req["name"]))
			return
		}
		if action == "cancel" {
			job := t.row("SELECT * FROM cluster_jobs WHERE id=?", str(req["id"]))
			if job == nil || !env.cardAllowed(t.card(num(job["number"]))) {
				throw(errDenied)
			}
			if job["state"] != "cancelled" {
				if !clusterActive(job) {
					throw(errStale)
				}
				b.endClusterAttempt(t, env, job, "cancelled", "The owner cancelled this attempt. Check any effects on the worker before retrying.")
			}
			out = clusterJob(t, job)
			return
		}
		if (id == "" && action != "queue") || len(id) > 180 || (req["workerId"] != nil && req["workerId"] != id) {
			throw(invalid("Choose a paired worker."))
		}
		grant := clusterGrant(t.row("SELECT * FROM cluster_workers WHERE id=?", id))
		switch action {
		case "enroll":
			caps, err := clusterCaps(req["capabilities"])
			must(err)
			if len(caps) == 0 {
				throw(invalid("Choose at least one capability."))
			}
			name := firstString(textField(req["name"], 120), id)
			t.exec(`INSERT INTO cluster_workers(id,name,capabilities,enabled) VALUES(?,?,?,1)
				ON CONFLICT(id) DO UPDATE SET name=excluded.name,capabilities=excluded.capabilities,enabled=1`, id, name, string(jsonText(caps)))
			for _, job := range t.rows("SELECT * FROM cluster_jobs WHERE workerId=? AND state IN ('queued','claimed','running')", id) {
				if !slices.Contains(caps, str(job["capability"])) {
					b.endClusterAttempt(t, env, job, "cancelled", "The owner removed this worker capability.")
				}
			}
			out = clusterGrant(t.row("SELECT * FROM cluster_workers WHERE id=?", id))
		case "revoke":
			t.exec("UPDATE cluster_workers SET enabled=0 WHERE id=?", id)
			for _, job := range t.rows("SELECT * FROM cluster_jobs WHERE workerId=? AND state IN ('queued','claimed','running')", id) {
				b.endClusterAttempt(t, env, job, "cancelled", "The owner revoked this worker. Check any effects on the worker before retrying.")
			}
			out = object{"id": id, "enabled": false}
		case "queue":
			out = b.queueCluster(t, env, grant, req)
		}
	})
	return out, err
}

func clusterActive(job object) bool {
	return job["state"] == "queued" || job["state"] == "claimed" || job["state"] == "running"
}

func (b *board) queueCluster(t *btx, env *boardEnv, grant, req object) object {
	capability := str(req["capability"])
	requestID := textField(req["requestId"], 180)
	if requestID == "" || requestID != req["requestId"] {
		throw(invalid("Queueing a job needs a request ID."))
	}
	digest := fingerprint(req)
	if old := t.row("SELECT * FROM cluster_jobs WHERE requestId=?", requestID); old != nil {
		if digest != old["fingerprint"] {
			throwRefused("This request ID belongs to another job.")
		}
		if !env.cardAllowed(t.card(num(old["number"]))) {
			throw(errDenied)
		}
		return clusterJob(t, old)
	}
	if str(req["workerId"]) == "" {
		if t.row("SELECT 1 FROM cluster_workers w, json_each(w.capabilities) cap WHERE w.enabled=1 AND cap.value=? LIMIT 1", capability) == nil {
			throwCode("bot/forbidden", "Enable a worker with this capability first.")
		}
	} else if !yes(grant["enabled"]) || !slices.Contains(strs(grant["capabilities"]), capability) {
		throwCode("bot/forbidden", "The worker needs a grant for this capability.")
	}
	var row *cardRow
	if id := str(req["cardId"]); id != "" {
		if str(req["parentId"]) != "" {
			throw(invalid("Set a parent when creating a child job."))
		}
		row = t.cardByID(id)
		if row == nil || !env.cardAllowed(row) {
			throw(errDenied)
		}
	} else {
		title, criteria := textField(req["title"], 160), textField(req["criteria"], 8000)
		if title == "" || criteria == "" {
			throw(invalid("A new work item needs a title and acceptance criteria."))
		}
		var parent *binding
		if id := str(req["parentId"]); id != "" {
			pr := b.checkedRow(t, env, object{"id": id})
			m := pr.meta()
			if !slices.Contains([]string{"work", "draft"}, pr.kind) || yes(m["archived"]) || str(m["duplicateOf"]) != "" ||
				slices.Contains([]string{"review", "done", "history"}, str(pr.summary()["phase"])) {
				throwRefused("Choose an open parent card.")
			}
			parent = &binding{number: pr.number, attempt: num(workOfMeta(m)["attempt"])}
		}
		bound := b.life.create(t, env, sourceKey("cluster", requestID), createOptions{title: title, criteria: criteria, parent: parent,
			description: textField(req["description"], 8000), source: "cluster", planned: true})
		row = t.card(bound.number)
		b.assertValid(t, env, row, row.meta(), object{})
	}
	meta := row.meta()
	state := str(workOfMeta(meta)["state"])
	if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
		throwRefused("Complete this card's prerequisites before queueing it.")
	}
	if yes(meta["archived"]) || str(meta["duplicateOf"]) != "" || meta["dispatchPending"] != nil || str(meta["statusId"]) == "backlog" ||
		slices.Contains([]string{"done", "history"}, str(meta["statusPhase"])) || textField(meta["criteria"], 8000) == "" {
		throwRefused("Choose an open card with acceptance criteria.")
	}
	if row.kind == "draft" {
		// Preserve the original card number, visibility references, links, comments and planning.
		meta["work"] = object{"source": "cluster", "refs": nonNilList(row.summary()["refs"]), "requester": "user", "state": "planned",
			"attempt": 1, "revision": 0, "requirements": 1, "evidenceRevision": 0, "waits": object{}}
		t.exec("UPDATE board_cards SET kind='work' WHERE number=?", row.number)
	} else if row.kind != "work" || (state != "planned" && !(state == "blocked" && str(workOfMeta(meta)["clusterJobId"]) != "")) ||
		b.life.liveExecution(t, env, row.number) || b.life.bound(row.number) {
		throwRefused("Choose a draft, a planned work item, or a previous blocked cluster attempt.")
	}
	jobID := b.r.cfg.NewID()
	work := workOfMeta(meta)
	if rev := req["requirementsRevision"]; rev != nil && !sameNumber(rev, work["requirements"]) {
		throw(errStale)
	}
	b.life.resetAttempt(meta, "")
	work["clusterJobId"], work["workerId"], work["capability"] = jobID, grant["id"], capability
	meta["owner"], meta["assignee"] = nil, ""
	delete(work, "sessionId")
	label := "Assigned to " + str(grant["name"]) + " (" + capability + ")."
	if grant == nil {
		label = "Waiting for a worker with " + capability + "."
	}
	work["progress"] = label
	b.life.move(t, env, row.number, meta, "queue", object{"actor": "user", "text": label})
	b.life.refreshParent(t, env, meta)
	snapshot := object{"title": meta["title"], "description": str(meta["description"]), "criteria": meta["criteria"], "parentId": str(meta["parent"])}
	now := b.r.now()
	t.exec(`INSERT INTO cluster_jobs(id,number,workerId,capability,attempt,requirementsRevision,requestId,fingerprint,snapshot,state,createdAt,updatedAt)
		VALUES(?,?,?,?,?,?,?,?,?,'queued',?,?)`, jobID, row.number, grant["id"], capability, num(work["attempt"]), num(work["requirements"]), requestID, digest, string(jsonText(snapshot)), now, now)
	return clusterJob(t, t.row("SELECT * FROM cluster_jobs WHERE id=?", jobID))
}

// ClusterWorker receives only authenticated worker calls. workerID comes from
// the encrypted session, never from a field in a worker's request.
func (r *Runtime) ClusterWorker(ctx context.Context, workerID, method string, params json.RawMessage) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.updateDrain.RLock()
	defer r.updateDrain.RUnlock()
	if r.updateDraining || r.board == nil || r.board.isClosed() {
		return nil, refusal{"bot/unavailable", "The coordinator is unavailable."}
	}
	if method != "claim" && method != "report" && method != "check" {
		return nil, refusal{"bot/forbidden", "Unknown worker operation."}
	}
	var req object
	if len(params) > 128*1024 || json.Unmarshal(params, &req) != nil || req == nil {
		return nil, invalid("Invalid worker parameters.")
	}
	summary := ""
	if method == "report" {
		summary = r.redactStored(textField(req["summary"], 8000))
	}
	b := r.board
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var out any
	var stale bool
	err := b.transact(func(t *btx) {
		grant := clusterGrant(t.row("SELECT * FROM cluster_workers WHERE id=?", workerID))
		if !yes(grant["enabled"]) {
			throwCode("bot/forbidden", "This worker needs work access from the coordinator owner.")
		}
		if num(grant["lastSeenAt"]) < b.r.now()-10000 {
			t.exec("UPDATE cluster_workers SET lastSeenAt=? WHERE id=?", b.r.now(), workerID)
		}
		switch method {
		case "check":
			job := t.row("SELECT * FROM cluster_jobs WHERE id=? AND workerId=? AND state IN ('claimed','running')", str(req["id"]), workerID)
			active := job != nil && sameNumber(req["attempt"], job["attempt"]) && sameNumber(req["requirementsRevision"], job["requirementsRevision"]) && b.clusterCurrent(t, env, job)
			out = object{"active": active}
		case "claim":
			caps, err := clusterCaps(req["capabilities"])
			must(err)
			if !slices.Equal(caps, strs(grant["advertisedCapabilities"])) {
				t.exec("UPDATE cluster_workers SET advertisedCapabilities=? WHERE id=?", string(jsonText(caps)), workerID)
			}
			out = b.claimCluster(t, env, grant, caps)
		case "report":
			stale = !b.reportCluster(t, env, grant, req, summary)
			out = object{"accepted": true}
		}
	})
	if err != nil {
		var fault refusal
		if errors.As(err, &fault) {
			return nil, fault
		}
		return nil, refusal{"bot/internal", "The coordinator could not store the worker request."}
	}
	if stale {
		return nil, refusal{"bot/stale", "This worker attempt is no longer current."}
	}
	return out, nil
}
