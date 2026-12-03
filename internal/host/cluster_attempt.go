package host

import "slices"

func (b *board) clusterNote(t *btx, job object, text string) {
	number := num(job["number"])
	comment := object{"activity": "cluster", "quiet": true, "body": text, "workerId": job["workerId"], "clusterJobId": job["id"]}
	b.talk.insertComment(t, number, nil, comment)
	t.then(func() { b.talk.changed(number) })
}

func (b *board) endClusterAttempt(t *btx, env *boardEnv, job object, state, summary string) {
	job["state"], job["summary"], job["updatedAt"] = state, summary, b.r.now()
	t.exec("UPDATE cluster_jobs SET state=?,summary=?,updatedAt=? WHERE id=?", state, summary, job["updatedAt"], job["id"])
	row := t.card(num(job["number"]))
	meta := b.life.state(row)
	work := workOfMeta(meta)
	if work["clusterJobId"] != job["id"] || !sameNumber(job["attempt"], work["attempt"]) {
		return
	}
	if slices.Contains([]string{"running", "queued", "waiting"}, str(work["state"])) {
		b.life.block(t, env, row.number, meta, "cluster", summary)
		b.clusterNote(t, job, summary)
	}
}

// clusterCurrent fences old attempts and changed requirements before work or evidence crosses the link.
func (b *board) clusterCurrent(t *btx, env *boardEnv, job object) bool {
	row := t.card(num(job["number"]))
	meta := b.life.state(row)
	work := workOfMeta(meta)
	state := str(work["state"])
	runnable := state == "queued" || state == "running"
	if state == "waiting" {
		waits := obj(work["waits"])
		runnable = len(waits) == 0 || (len(waits) == 1 && waits["children"] != nil)
	}
	if row == nil || !env.cardAllowed(row) || yes(meta["archived"]) || str(meta["duplicateOf"]) != "" ||
		work["clusterJobId"] != job["id"] || !sameNumber(job["attempt"], work["attempt"]) ||
		!sameNumber(job["requirementsRevision"], work["requirements"]) || !runnable {
		b.endClusterAttempt(t, env, job, "superseded", "The card or its requirements changed. Queue a new attempt after checking the worker.")
		return false
	}
	if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
		b.endClusterAttempt(t, env, job, "superseded", "A prerequisite is open. Complete it and queue a new attempt.")
		return false
	}
	return true
}

func (b *board) claimCluster(t *btx, env *boardEnv, grant object, caps []string) object {
	jobs := t.rows(`SELECT * FROM cluster_jobs WHERE (workerId=? AND state IN ('queued','claimed','running')) OR (workerId IS NULL AND state='queued')
		ORDER BY CASE state WHEN 'queued' THEN 1 ELSE 0 END, createdAt, rowid`, grant["id"])
	for _, job := range jobs {
		if job["workerId"] == nil && !slices.Contains(strs(grant["capabilities"]), str(job["capability"])) {
			continue
		}
		if !b.clusterCurrent(t, env, job) {
			continue
		}
		capability := str(job["capability"])
		if !slices.Contains(strs(grant["capabilities"]), capability) {
			b.endClusterAttempt(t, env, job, "cancelled", "The owner removed this worker capability.")
			continue
		}
		if job["state"] != "queued" {
			// A disconnected worker reconciles this receipt before it receives more work.
			return object{"job": clusterJob(t, job)}
		}
		if !slices.Contains(caps, capability) {
			continue
		}
		job["state"], job["updatedAt"], job["workerId"] = "claimed", b.r.now(), grant["id"]
		row := t.card(num(job["number"]))
		meta := row.meta()
		workOfMeta(meta)["workerId"] = grant["id"]
		text := "Claimed by " + str(grant["name"]) + "."
		workOfMeta(meta)["progress"] = text
		b.life.write(t, env, row.number, meta, "claimed", object{"actor": grant["name"], "text": text})
		t.exec("UPDATE cluster_jobs SET state='claimed',updatedAt=?,workerId=? WHERE id=?", job["updatedAt"], grant["id"], job["id"])
		return object{"job": clusterJob(t, job)}
	}
	return object{"job": nil}
}

func (b *board) reportCluster(t *btx, env *boardEnv, grant, req object, summary string) bool {
	job := t.row("SELECT * FROM cluster_jobs WHERE id=? AND workerId=?", str(req["id"]), grant["id"])
	if job == nil || !sameNumber(req["attempt"], job["attempt"]) || !sameNumber(req["requirementsRevision"], job["requirementsRevision"]) {
		return false
	}
	sequence := num(req["sequence"])
	state := str(req["state"])
	if !isSafeInt(req["sequence"]) || sequence < 1 || !slices.Contains([]string{"running", "completed", "failed"}, state) {
		throw(invalid("Invalid worker event."))
	}
	digest := fingerprint(req)
	if prior := t.row("SELECT fingerprint FROM cluster_reports WHERE jobId=? AND sequence=?", job["id"], sequence); prior != nil {
		return prior["fingerprint"] == digest
	}
	if !slices.Contains([]string{"claimed", "running"}, str(job["state"])) || !b.clusterCurrent(t, env, job) {
		return false
	}
	if sequence != num(job["sequence"])+1 {
		throw(invalid("Send worker events in sequence."))
	}
	if state != "running" && summary == "" {
		throw(invalid("Include a result or failure reason."))
	}
	row := t.card(num(job["number"]))
	meta := row.meta()
	work := workOfMeta(meta)
	worker := str(grant["name"])
	if work["state"] == "queued" {
		b.life.move(t, env, row.number, meta, "start", object{"actor": worker, "text": worker + " acknowledged this attempt."})
	}
	switch state {
	case "running":
		if summary != "" && job["summary"] != summary {
			work["progress"] = worker + ": " + textField(summary, 500)
			b.life.write(t, env, row.number, meta, "progress", object{"actor": worker, "text": summary})
			b.clusterNote(t, job, worker+": "+summary)
		}
	case "failed":
		b.life.block(t, env, row.number, meta, "cluster", worker+": "+summary)
		b.clusterNote(t, job, worker+": "+summary)
	case "completed":
		storeClusterArtifacts(t, str(job["id"]), req)
		evidence := worker + " (" + str(job["capability"]) + "): " + summary
		proof := object{"workerId": grant["id"], "clusterJobId": job["id"], "attempt": job["attempt"]}
		b.life.stage(t, env, row.number, meta, evidence, nil, proof, worker)
		b.life.report(t, env, row.number, meta)
		b.clusterNote(t, job, evidence)
	}
	t.exec("UPDATE cluster_jobs SET sequence=?,state=?,summary=?,updatedAt=? WHERE id=?", sequence, state, summary, b.r.now(), job["id"])
	t.exec("INSERT INTO cluster_reports(jobId,sequence,fingerprint) VALUES(?,?,?)", job["id"], sequence, digest)
	return true
}
