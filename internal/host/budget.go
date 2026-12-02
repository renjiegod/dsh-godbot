// Usage limits, the usage receipts they count and the model fallback that follows a
// confirmed quota failure, adapted from Godbot 0.2.71 src/host/usage-policy.js and
// src/host/team-runtime/core/usage.js (foldCalls). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// The records collections the usage policy keeps in godbot.db (usage-policy.js).
const (
	policyCollection   = "usagePolicy"
	receiptCollection  = "usageReceipts"
	gapCollection      = "localUsageGaps"
	quotaHoldColl      = "usageQuotaHolds"
	deferredCollection = "usageDeferred"
	perMillion         = 1_000_000
	dayMillis          = int64(86_400_000)
)

var limitKeys = []string{"dailyTokens", "monthlyTokens", "dailyUsd", "monthlyUsd"}

// usageTotals is one period's sum (usage-policy.js totals).
type usageTotals struct {
	Tokens        int64   `json:"tokens"`
	EstimatedUSD  float64 `json:"estimatedUsd"`
	Calls         int64   `json:"calls"`
	UnpricedCalls int64   `json:"unpricedCalls"`
	Unreported    int64   `json:"unreported"`
}

// meterRow is one billed attempt: a receipt, a ledger call or a local gap.
type meterRow struct {
	ID, Owner, Provider, Model, Session  string
	Time                                 int64
	Input, CacheRead, CacheWrite, Output int64
	Missing                              bool
}

type rate struct{ input, output float64 }

func (t *usageTotals) add(row meterRow, price *rate) {
	if row.Missing {
		t.Unreported++
		return
	}
	input := row.Input + row.CacheRead + row.CacheWrite
	t.Tokens += input + row.Output
	t.Calls++
	if price != nil {
		t.EstimatedUSD += (float64(input)*price.input + float64(row.Output)*price.output) / perMillion
	} else {
		t.UnpricedCalls++
	}
}

// budgets is the usage policy (UsagePolicy) and the held work (BotBudget) of a
// writable host.
type budgets struct {
	r *Runtime

	mu sync.Mutex
	// folds is each Bot session's usage fold since this process saw it; selected
	// the backup route a session runs on after a quota failure.
	folds    map[string]*callFold
	selected map[string][2]string
	// queue holds the receipt writes in event order; working while its worker runs.
	queue   []func()
	working bool
	idle    *sync.Cond

	// The release timer of held work (BotBudget scheduleAt).
	timer   *time.Timer
	wakesAt int64
	running bool
	again   bool
	closed  bool
}

func newBudgets(r *Runtime) *budgets {
	b := &budgets{r: r, folds: map[string]*callFold{}, selected: map[string][2]string{}}
	b.idle = sync.NewCond(&b.mu)
	return b
}

// owner is the Bot a session's calls are billed to (usage-policy.js owner): a Bot's
// own current part or group session.
func (b *budgets) owner(sessionID string) string {
	owner := teamView{b.r}.Owner(sessionID)
	if owner.Kind == turns.PrivateChat || owner.Kind == turns.GroupMember {
		return owner.BotID
	}
	return ""
}

func numeric(value any, whole bool) (float64, error) {
	n, ok := value.(float64)
	if !ok {
		if i, isInt := integer(value); isInt {
			n, ok = float64(i), true
		}
	}
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || (whole && (n != math.Trunc(n) || n > 9007199254740991)) {
		return 0, refused("Budget values must be finite nonnegative numbers")
	}
	return n, nil
}

// validRoute is an API route a fallback may use: never a local agent CLI.
func validRoute(provider, model string) bool {
	return provider != "" && model != "" && !strings.HasPrefix(provider, "local-")
}

// configure saves a subject's settings (UsagePolicy.configure).
func (b *budgets) configure(subject string, inputs object) error {
	settings := object{"id": subject}
	for _, key := range limitKeys {
		if inputs[key] == nil {
			continue
		}
		value, err := numeric(inputs[key], strings.HasSuffix(key, "Tokens"))
		if err != nil {
			return err
		}
		settings[key] = value
	}
	stops := "unattended"
	if inputs["stops"] != nil {
		stops = str(inputs["stops"])
		if stops != "unattended" && stops != "all" {
			return refused("Invalid budget stop mode")
		}
	}
	settings["stops"] = stops
	if backup := obj(inputs["backup"]); backup != nil || (inputs["backup"] != nil && inputs["backup"] != false && inputs["backup"] != "") {
		provider, model := str(backup["provider"]), str(backup["model"])
		if subject == "profile" || !validRoute(provider, model) {
			return refused("Choose a Bot and an API backup route")
		}
		var ref string
		b.r.read(func(st *teamState) {
			bot := st.bot(subject)
			ref = firstString(bot["model"], bot["appliedModel"])
		})
		if strings.HasPrefix(ref, "local-") {
			return refused("自动接管需要可确认尚未执行工具的 API 模型。此成员使用本机 CLI。")
		}
		settings["backup"] = object{"provider": provider, "model": model}
	}
	if subject == "profile" {
		rates := object{}
		for model, raw := range obj(inputs["rates"]) {
			if !strings.Contains(model, "/") {
				return refused("Use provider/model for a price")
			}
			price := obj(raw)
			in, err := numeric(price["input"], false)
			if err != nil {
				return err
			}
			out, err := numeric(price["output"], false)
			if err != nil {
				return err
			}
			rates[model] = object{"input": in, "output": out}
		}
		settings["rates"] = rates
	}
	if err := b.r.transact(func(t *btx) { t.put(policyCollection, settings) }); err != nil {
		return err
	}
	b.changed()
	return nil
}

// rows reads the billed attempts since a time: the imported ledger and this host's
// receipts, the later one of a key winning (usage-policy.js snapshot).
func (b *budgets) rows(ctx context.Context, since int64) ([]meterRow, error) {
	var out []meterRow
	index := map[string]int{}
	keep := func(row meterRow) {
		if at, ok := index[row.ID]; ok {
			out[at] = row
			return
		}
		index[row.ID] = len(out)
		out = append(out, row)
	}
	rows, err := b.r.home.Main.QueryContext(ctx, `SELECT c.key, c.time, c.input, c.output, c.cache_read, c.cache_write,
		c.provider, c.model, c.session, o.owner FROM calls c LEFT JOIN owners o ON c.session = o.session WHERE c.time >= ?`, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var row meterRow
		var owner *string
		if err := rows.Scan(&row.ID, &row.Time, &row.Input, &row.Output, &row.CacheRead, &row.CacheWrite, &row.Provider, &row.Model,
			&row.Session, &owner); err != nil {
			rows.Close()
			return nil, err
		}
		if owner != nil {
			row.Owner = *owner
		}
		out = append(out, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The ledger's owner, else the Bot whose session it is now; an unowned call is not
	// any Bot's.
	kept := out[:0]
	for _, row := range out {
		if row.Owner == "" {
			row.Owner = b.owner(row.Session)
		}
		if row.Owner != "" {
			kept = append(kept, row)
		}
	}
	out = kept
	for i, row := range out {
		index[row.ID] = i
	}
	receipts, err := b.r.home.ReadRecords(ctx, receiptCollection)
	if err != nil {
		return nil, err
	}
	for _, stored := range receipts {
		var doc object
		if json.Unmarshal(stored.Data, &doc) != nil {
			continue
		}
		row := meterRowOf(doc)
		if row.Time >= since {
			keep(row)
		}
	}
	return out, nil
}

// meterRowOf reads a stored receipt or gap.
func meterRowOf(doc object) meterRow {
	n := func(key string) int64 { v, _ := integer(doc[key]); return v }
	return meterRow{ID: str(doc["id"]), Owner: str(doc["owner"]), Provider: str(doc["provider"]), Model: str(doc["model"]),
		Session: str(doc["session"]), Time: n("time"), Input: n("input"), CacheRead: n("cacheRead"), CacheWrite: n("cacheWrite"),
		Output: n("output"), Missing: doc["missing"] == true}
}

// utcStarts are the day, this month's and next month's starts of a time (UTC, ms).
func utcStarts(now int64) (day, month, nextMonth int64) {
	t := time.UnixMilli(now).UTC()
	day = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
	month = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	nextMonth = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	return
}

// policy reads a subject's saved settings, nil when it has none.
func (b *budgets) policy(subject string) object {
	return b.r.record(policyCollection, subject)
}

// snapshot is a subject's usage and settings view (UsagePolicy.snapshot).
func (b *budgets) snapshot(ctx context.Context, subject string) (object, error) {
	now := b.r.now()
	day, start, next := utcStarts(now)
	rates := map[string]*rate{}
	if profile := b.policy("profile"); profile != nil {
		for model, raw := range obj(profile["rates"]) {
			price := obj(raw)
			in, _ := price["input"].(float64)
			out, _ := price["output"].(float64)
			rates[model] = &rate{in, out}
		}
	}
	rows, err := b.rows(ctx, start)
	if err != nil {
		return nil, err
	}
	var daily, monthly usageTotals
	models := object{}
	byModel := map[string]*usageTotals{}
	for _, row := range rows {
		if row.Time > now || (subject != "profile" && row.Owner != subject) {
			continue
		}
		ref := row.Provider + "/" + row.Model
		price := rates[ref]
		total := byModel[ref]
		if total == nil {
			total = &usageTotals{}
			byModel[ref] = total
		}
		total.add(row, price)
		monthly.add(row, price)
		if row.Time >= day {
			daily.add(row, price)
		}
	}
	for ref, total := range byModel {
		models[ref] = *total
	}
	fallback := []any{}
	for _, hold := range b.r.records(quotaHoldColl) {
		if str(hold["owner"]) != subject {
			continue
		}
		until, _ := integer(hold["until"])
		entry := object{"from": hold["from"], "backup": hold["backup"], "until": hold["until"], "code": hold["code"],
			"active": until > now && hold["recoveredAt"] == nil}
		if hold["recoveredAt"] != nil {
			entry["recoveredAt"] = hold["recoveredAt"]
		}
		fallback = append(fallback, entry)
	}
	settings := b.policy(subject)
	if settings == nil {
		settings = object{"id": subject}
	}
	return object{
		"subject": subject, "daily": daily, "monthly": monthly, "deferred": b.deferredView(subject), "models": models,
		"fallback": fallback, "settings": settings, "dayReset": day + dayMillis, "monthReset": next,
	}, nil
}

// limitHit is why new work waits (UsagePolicy.refusal).
type limitHit struct {
	Subject  string
	Limit    string
	Reason   string
	ResetsAt int64
}

func (d *limitHit) fields() object {
	out := object{"subject": d.Subject, "limit": d.Limit, "resetsAt": d.ResetsAt}
	if d.Reason != "" {
		out["reason"] = d.Reason
	}
	return out
}

// refusal names the limit a subject's new work is over: the profile's first, then
// its own. Unattended work stops at any limit; attended work only where the
// settings stop all work.
func (b *budgets) refusal(subject string, unattended bool) *limitHit {
	subjects := []string{"profile"}
	if subject != "profile" {
		subjects = append(subjects, subject)
	}
	for _, id := range subjects {
		settings := b.policy(id)
		if settings == nil || (!unattended && str(settings["stops"]) != "all") {
			continue
		}
		limited := false
		for _, key := range limitKeys {
			if v, _ := settings[key].(float64); v > 0 {
				limited = true
			}
		}
		if !limited {
			continue
		}
		view, err := b.snapshot(b.r.ctx, id)
		if err != nil {
			return &limitHit{Subject: id, Limit: "usage-unavailable", Reason: err.Error(), ResetsAt: b.r.now() + 10_000}
		}
		for _, key := range limitKeys {
			limit, _ := settings[key].(float64)
			if limit <= 0 {
				continue
			}
			period, reset := view["monthly"].(usageTotals), view["monthReset"].(int64)
			if strings.HasPrefix(key, "daily") {
				period, reset = view["daily"].(usageTotals), view["dayReset"].(int64)
			}
			spent := float64(period.Tokens)
			if !strings.HasSuffix(key, "Tokens") {
				spent = period.EstimatedUSD
			}
			if spent >= limit {
				return &limitHit{Subject: id, Limit: key, ResetsAt: reset}
			}
		}
	}
	return nil
}

// --- the receipts --------------------------------------------------------------------

// callFold is foldCalls' state for one session: the route the latest request header
// named and the retry count of the step it is in.
type callFold struct {
	provider, model      string
	retryTurn, retryStep int64
	retryCount           int64
	retrying             bool
}

// usageOf is an assistant event's usage: the message's own, else the last usage
// chunk of its stream (usage.js usageChunk).
func usageOf(kind string, data object) object {
	if use := obj(data["usage"]); (kind == session.TypeAssistantMessage || kind == session.TypePrivateAssistantReply) && use != nil {
		return use
	}
	stream := objects(data["stream"])
	for i := len(stream) - 1; i >= 0; i-- {
		chunk := obj(stream[i]["chunk"])
		if str(stream[i]["type"]) == "chunk" && str(chunk["type"]) == "usage" {
			return obj(chunk["usage"])
		}
	}
	return nil
}

func count(value any) int64 {
	n, ok := integer(value)
	if !ok || n < 0 {
		return 0
	}
	return n
}

// observe meters a Bot session's event (usage-policy.js attach, session/event): a
// call that reported usage becomes a receipt; an answer from a local agent CLI
// that reported none a gap, until a measurement takes its key.
func (b *budgets) observe(sessionID string, e session.Event) {
	switch e.Type {
	case session.TypeRequestHeader, "request/context", "llm/retry-started", session.TypeAssistantMessage,
		session.TypeAssistantAttempt, session.TypePrivateAssistantReply, "session/end-seed":
	default:
		return
	}
	owner := b.owner(sessionID)
	if owner == "" {
		return
	}
	var data object
	if json.Unmarshal(e.Data, &data) != nil {
		return
	}
	b.mu.Lock()
	fold := b.folds[sessionID]
	if fold == nil {
		fold = &callFold{}
		b.folds[sessionID] = fold
	}
	turn, step := count(data["turn"]), count(data["step"])
	var row *meterRow
	reset := false
	switch e.Type {
	case session.TypeRequestHeader:
		config := obj(obj(data["header"])["config"])
		if p, m := str(config["provider"]), str(config["model"]); p != "" && m != "" {
			fold.provider, fold.model = p, m
		}
	case "request/context":
		if p, m := str(data["provider"]), str(data["model"]); p != "" && m != "" {
			fold.provider, fold.model = p, m
		}
	case "llm/retry-started":
		if fold.retrying && fold.retryTurn == turn && fold.retryStep == step {
			fold.retryCount++
		} else {
			fold.retrying, fold.retryTurn, fold.retryStep, fold.retryCount = true, turn, step, 1
		}
	case "session/end-seed":
		reset = data["inherited"] == true
	default:
		attempt := int64(0)
		if fold.retrying && fold.retryTurn == turn && fold.retryStep == step {
			attempt = fold.retryCount
		}
		key := strconv.FormatInt(turn, 10) + ":" + strconv.FormatInt(step, 10) + ":" + strconv.FormatInt(attempt, 10)
		usage := usageOf(e.Type, data)
		if usage != nil {
			row = &meterRow{ID: sessionID + "#" + key, Time: e.Time, Provider: fold.provider, Model: fold.model,
				Input: count(usage["inputTokens"]), CacheRead: count(usage["cacheReadTokens"]),
				CacheWrite: count(usage["cacheWriteTokens"]), Output: count(usage["outputTokens"])}
		} else if data["turn"] != nil && data["step"] != nil {
			row = &meterRow{ID: sessionID + "#" + key, Time: e.Time, Provider: fold.provider, Model: fold.model, Missing: true}
		}
	}
	selected, hasSelected := b.selected[sessionID]
	b.mu.Unlock()
	if !reset && row == nil {
		return
	}
	// The engine calls observers with its lock held: the receipt is written by the
	// budgets' own worker, in event order.
	b.enqueue(func() { b.writeReceipt(sessionID, owner, row, reset, selected, hasSelected) })
}

// writeReceipt keeps what observe measured (usage-policy.js attach, the store writes).
func (b *budgets) writeReceipt(sessionID, owner string, row *meterRow, reset bool, selected [2]string, hasSelected bool) {
	if reset {
		// A fork's inherited prefix belongs to the parent: its old overlay goes.
		_ = b.r.transact(func(t *btx) {
			t.exec("DELETE FROM records WHERE collection IN (?, ?) AND substr(id, 1, ?) = ?", receiptCollection, gapCollection,
				len(sessionID)+1, sessionID+"#")
		})
		return
	}
	if row.Time == 0 {
		row.Time = b.r.now()
	}
	if row.Provider == "" {
		row.Provider, row.Model = b.headerRoute(sessionID)
	}
	if has, ref := b.r.engine.TurnFailover(sessionID); has && ref != "" {
		row.Provider, row.Model = splitRef(ref)
	} else if hasSelected {
		row.Provider, row.Model = selected[0], selected[1]
	}
	if row.Missing {
		if !strings.HasPrefix(row.Provider, "local-") {
			return
		}
		_ = b.r.transact(func(t *btx) {
			if t.get(receiptCollection, row.ID) != nil || t.get(gapCollection, row.ID) != nil {
				return
			}
			t.put(gapCollection, object{"id": row.ID, "provider": row.Provider, "model": row.Model,
				"time": row.Time, "missing": true, "owner": owner})
		})
		return
	}
	_ = b.r.transact(func(t *btx) {
		t.remove(gapCollection, row.ID)
		t.put(receiptCollection, object{"key": strings.TrimPrefix(row.ID, sessionID+"#"), "id": row.ID, "time": row.Time,
			"provider": row.Provider, "model": row.Model, "input": row.Input, "cacheRead": row.CacheRead,
			"cacheWrite": row.CacheWrite, "output": row.Output, "owner": owner})
	})
}

// enqueue runs a write on the budgets' worker, in order.
func (b *budgets) enqueue(job func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.queue = append(b.queue, job)
	if !b.working {
		b.working = true
		go b.work()
	}
}

func (b *budgets) work() {
	for {
		b.mu.Lock()
		if len(b.queue) == 0 {
			b.working = false
			b.idle.Broadcast()
			b.mu.Unlock()
			return
		}
		job := b.queue[0]
		b.queue = b.queue[1:]
		b.mu.Unlock()
		job()
	}
}

// flush waits until the queued writes are done.
func (b *budgets) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.working {
		b.idle.Wait()
	}
}

// headerRoute is the route a session's latest request header names, for a call
// this process saw before any header of its own.
func (b *budgets) headerRoute(sessionID string) (string, string) {
	events, err := b.r.db.Read(b.r.ctx, sessionID, 0)
	if err != nil {
		return "", ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != session.TypeRequestHeader {
			continue
		}
		var data struct {
			Header struct {
				Config struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
				} `json:"config"`
			} `json:"header"`
		}
		if json.Unmarshal(events[i].Data, &data) == nil {
			return data.Header.Config.Provider, data.Header.Config.Model
		}
	}
	return "", ""
}

// --- godbot/dispatch -------------------------------------------------------------------

// dispatch serves budget.view and budget.configure.
func (b *budgets) dispatch(ctx context.Context, req object) (any, error) {
	subject := firstString(req["subject"], "profile")
	if subject != "profile" {
		known := false
		b.r.read(func(st *teamState) { known = st.bot(subject) != nil })
		if !known {
			return nil, refused("请选择当前工作区的 Bot。")
		}
	}
	if str(req["action"]) == "budget.configure" {
		settings := obj(req["settings"])
		if settings == nil {
			settings = object{}
		}
		if err := b.configure(subject, settings); err != nil {
			return nil, err
		}
	}
	return b.snapshot(ctx, subject)
}

// --- records ---------------------------------------------------------------------------

// transact runs fn in one IMMEDIATE transaction of godbot.db (board.transact).
func (r *Runtime) transact(fn func(t *btx)) error {
	ctx := context.WithoutCancel(r.ctx)
	tx, err := r.home.Main.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t := &btx{ctx: ctx, tx: tx}
	if err := catch(func() { fn(t) }); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, f := range t.after {
		f()
	}
	return nil
}

// record reads one stored document outside a transaction (nil when absent).
func (r *Runtime) record(collection, id string) object {
	if id == "" {
		return nil
	}
	data, ok, err := r.home.ReadRecord(r.ctx, collection, id)
	if err != nil || !ok {
		return nil
	}
	var doc object
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	return doc
}

// records reads a collection in insertion order outside a transaction.
func (r *Runtime) records(collection string) []object {
	stored, err := r.home.ReadRecords(r.ctx, collection)
	if err != nil {
		return nil
	}
	out := make([]object, 0, len(stored))
	for _, row := range stored {
		var doc object
		if json.Unmarshal(row.Data, &doc) == nil && doc != nil {
			doc["seq"] = float64(row.Seq)
			out = append(out, doc)
		}
	}
	return out
}
