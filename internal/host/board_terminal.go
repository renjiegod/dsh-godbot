// A work item continued in a Bot's native terminal, adapted from Godbot 0.2.71
// src/host/work-board-lifecycle.js (terminalWork, startTerminal, endTerminal).
// See THIRD_PARTY_NOTICES.

package host

// terminalWork checks that a work item waits for its Bot's report in this chat, so
// the owner may continue it in the chat's native terminal.
func (b *board) terminalWork(workItemID, botID, sessionID string) error {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	return b.transact(func(t *btx) { b.life.terminalWork(t, env, workItemID, botID, sessionID) })
}

func (l *lifecycle) terminalWork(t *btx, env *boardEnv, workItemID, botID, sessionID string) *binding {
	bound := l.scoped(t, workItemID, botID, "", false)
	var meta object
	if bound != nil {
		meta = l.state(t.card(bound.number))
	}
	if meta == nil {
		throw(errStale)
	}
	work := workOfMeta(meta)
	if firstString(work["sessionId"], obj(work["execution"])["sessionId"]) != sessionID || !canContinueInTerminal(work) ||
		l.liveExecution(t, env, bound.number) {
		throw(errStale)
	}
	return bound
}

// startTerminal: the owner typed into the native terminal opened for a work item;
// the item runs there until the terminal is handed back.
func (b *board) startTerminal(terminalID, nativeID, sessionID, botID, workItemID string) (object, error) {
	if workItemID == "" {
		return nil, nil
	}
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var ref object
	err := b.transact(func(t *btx) {
		if env.ownerOf(sessionID) != botID {
			throw(errDenied)
		}
		key := sourceKey("terminal", terminalID)
		if previous := b.life.fromAlias(t, key); previous != nil {
			ref = reference(previous)
			return
		}
		l := b.life
		bound := l.terminalWork(t, env, workItemID, botID, sessionID)
		meta := l.state(t.card(bound.number))
		work := workOfMeta(meta)
		execution := object{"botId": botID, "sessionId": sessionID}
		work["execution"] = execution
		work["terminal"] = object{"id": terminalID, "nativeId": nativeID, "openedAt": float64(b.r.now())}
		delete(obj(work["waits"]), "report")
		l.bind(t, key, bound.number, bound.attempt)
		l.move(t, env, bound.number, meta, "start", object{"kind": "terminal", "actor": "user", "execution": execution})
		ref = reference(bound)
	})
	return ref, err
}

// endTerminal: the terminal a work item ran in was handed back; the item waits
// for the Bot's evidence in its own chat.
func (b *board) endTerminal(terminalID string) {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	err := b.transact(func(t *btx) {
		l := b.life
		bound := l.fromAlias(t, sourceKey("terminal", terminalID))
		if bound == nil {
			return
		}
		meta := l.state(t.card(bound.number))
		work := workOfMeta(meta)
		if work == nil || num(work["attempt"]) != bound.attempt || str(obj(work["terminal"])["id"]) != terminalID {
			return
		}
		delete(work, "terminal")
		waits := obj(work["waits"])
		if waits == nil {
			waits = object{}
			work["waits"] = waits
		}
		reason := "The native terminal returned control. Submit work evidence in the original Bot conversation."
		waits["report"] = object{"type": "report", "actor": meta["owner"], "reason": reason}
		if !l.move(t, env, bound.number, meta, "wait", object{"kind": "terminal-closed", "text": reason}) {
			l.write(t, env, bound.number, meta, "", nil)
		}
	})
	if err != nil {
		b.r.warn("godbot: terminal work: %s", err)
	}
}
