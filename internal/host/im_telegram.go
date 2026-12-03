package host

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/team"
)

type telegramWorkers struct {
	host *Runtime

	// Opening a Bot turn and changing its IM authorization share this lock.
	// Polling the provider never waits under it.
	routes sync.Mutex

	mu         sync.Mutex
	started    bool
	closed     bool
	workers    map[string]*telegramWorker
	statuses   map[string]telegramStatus
	wait       sync.WaitGroup
	stopReaper context.CancelFunc
}

type telegramWorker struct {
	cancel  context.CancelFunc
	replies chan struct{}
}

type telegramStatus struct {
	State       string               `json:"state"`
	Error       string               `json:"error,omitempty"`
	At          int64                `json:"at"`
	LastReply   *telegramSendReceipt `json:"lastReply,omitempty"`
	WeixinReply *weixinSendReceipt   `json:"weixinReply,omitempty"`
}

func newTelegramWorkers(r *Runtime) *telegramWorkers {
	return &telegramWorkers{host: r, workers: map[string]*telegramWorker{}, statuses: map[string]telegramStatus{}}
}

func (h *telegramWorkers) start() {
	h.mu.Lock()
	if h.started || h.closed {
		h.mu.Unlock()
		return
	}
	h.started = true
	ctx, stop := context.WithCancel(h.host.ctx)
	h.stopReaper = stop
	h.wait.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wait.Done()
		h.runWeixinReaper(ctx)
	}()
	h.sync()
}

func (h *telegramWorkers) close() {
	h.mu.Lock()
	h.closed = true
	if h.stopReaper != nil {
		h.stopReaper()
	}
	for _, worker := range h.workers {
		worker.cancel()
	}
	h.mu.Unlock()
	h.wait.Wait()
}

func (h *telegramWorkers) view() map[string]telegramStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	statuses := maps.Clone(h.statuses)
	for id, status := range statuses {
		if status.State != "ready" {
			continue
		}
		if status.WeixinReply != nil {
			switch status.WeixinReply.State {
			case "unknown":
				status.State, status.Error = "error", "WeChat reply outcome is unconfirmed."
			case "failed":
				status.State, status.Error = "error", "WeChat refused the reply. Retry to send it again."
			case "changed", "context-unavailable":
				status.State, status.Error = "error", "WeChat could not resume the original reply."
			}
			statuses[id] = status
		}
		if status.LastReply == nil {
			continue
		}
		switch status.LastReply.State {
		case "unknown":
			status.State, status.Error = "error", "Telegram sendMessage outcome is unconfirmed"
		case "failed":
			status.State, status.Error = "error", "Telegram refused the reply. Retry to send it again."
		case "too-long":
			status.State, status.Error = "error", "Telegram text reply is too long."
		}
		statuses[id] = status
	}
	return statuses
}

func managedTelegram(connection object) bool {
	id := str(connection["id"])
	if !imConnectionID.MatchString(id) || connection["platform"] != "telegram" {
		return false
	}
	account := str(obj(connection["account"])["id"])
	number, err := strconv.ParseInt(account, 10, 64)
	return err == nil && number > 0 && strconv.FormatInt(number, 10) == account &&
		obj(connection["secrets"])["token"] == imSecretName(id, "telegram", "TOKEN")
}

func activeTelegram(connection object) bool {
	return yes(connection["enabled"]) && yes(connection["telegramPolling"]) && managedTelegram(connection)
}

func (h *telegramWorkers) sync() {
	h.routes.Lock()
	defer h.routes.Unlock()
	h.syncRoutes()
}

func (h *telegramWorkers) syncRoutes() {
	active := map[string]string{}
	h.host.read(func(st *teamState) {
		for id, raw := range obj(obj(st.fields["im"])["connections"]) {
			connection := obj(raw)
			if str(connection["id"]) != id {
				continue
			}
			switch {
			case activeTelegram(connection):
				active[id] = "telegram"
			case activeWeixin(connection):
				active[id] = "weixin"
			}
		}
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.started || h.closed {
		return
	}
	removedStatus := false
	for id, worker := range h.workers {
		if active[id] == "" {
			worker.cancel()
			_, hadStatus := h.statuses[id]
			delete(h.statuses, id)
			removedStatus = removedStatus || hadStatus
		}
	}
	for id, platform := range active {
		if h.workers[id] == nil {
			h.spawnLocked(id, platform)
		}
	}
	if removedStatus {
		h.host.liveChanged()
	}
}

func (h *telegramWorkers) spawnLocked(id, platform string) {
	ctx, cancel := context.WithCancel(h.host.ctx)
	worker := &telegramWorker{cancel: cancel, replies: make(chan struct{}, 1)}
	h.workers[id] = worker
	h.setStatusLocked(id, "connecting", "")
	h.wait.Add(1)
	go func() {
		defer h.wait.Done()
		defer cancel()
		if platform == "weixin" {
			h.runWeixin(ctx, id, worker.replies)
		} else {
			h.run(ctx, id, worker.replies)
		}
		h.mu.Lock()
		delete(h.workers, id)
		h.mu.Unlock()
		h.sync()
	}()
}

func (h *telegramWorkers) setStatusLocked(id, state, detail string) {
	old := h.statuses[id]
	if old.State == state && old.Error == detail {
		return
	}
	h.statuses[id] = telegramStatus{State: state, Error: detail, At: h.host.now(), LastReply: old.LastReply, WeixinReply: old.WeixinReply}
	h.host.liveChanged()
}

func (h *telegramWorkers) setStatus(ctx context.Context, id, state, detail string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed && ctx.Err() == nil {
		h.setStatusLocked(id, state, detail)
	}
}

func (h *telegramWorkers) change(ctx context.Context, caller team.Caller, endpoint string, body object) (any, error) {
	if !caller.IsOwner() {
		return nil, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	if _, fields := body["fields"]; endpoint == "im-update" && fields {
		// A credential refresh is restricted to disabled connections and
		// revalidates its snapshot after getMe. It can wait without holding
		// the routing lock for other connections.
		return h.host.refreshTelegramIM(ctx, body)
	}
	id := str(body["id"])
	h.routes.Lock()
	defer h.routes.Unlock()
	switch endpoint {
	case "im-remove":
		if err := h.host.removeMigratedIM(ctx, caller, id); err != nil {
			return nil, err
		}
	case "im-retry":
		if err := h.retryLocked(ctx, id); err != nil {
			return nil, err
		}
	default:
		value, err := h.host.changeMigratedIM(ctx, caller, endpoint, body)
		if err != nil {
			return nil, err
		}
		h.reapWeixinRouteLocked(ctx, id)
		h.syncRoutes()
		if endpoint == "im-pair" && yes(body["allow"]) {
			h.mu.Lock()
			if worker := h.workers[id]; worker != nil {
				notifyTelegramReplies(worker)
			}
			h.mu.Unlock()
		}
		return value, nil
	}
	h.syncRoutes()
	return true, nil
}

func (h *telegramWorkers) retryLocked(ctx context.Context, id string) error {
	var connection object
	h.host.read(func(st *teamState) { connection = obj(obj(obj(st.fields["im"])["connections"])[id]) })
	if id == "" || str(connection["id"]) != id {
		return refused("No such IM bot")
	}
	if connection["enabled"] == false {
		return nil
	}
	if !activeTelegram(connection) && !activeWeixin(connection) {
		return refusal{"bot/unavailable", "Retry requires an enabled IM connection."}
	}
	if activeTelegram(connection) {
		if err := h.retryFailedReplies(ctx, id); err != nil {
			return err
		}
	} else if err := h.retryWeixinReplies(ctx, id); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if worker := h.workers[id]; worker != nil {
		if h.statuses[id].State != "ready" {
			worker.cancel()
		} else {
			notifyTelegramReplies(worker)
		}
	}
	return nil
}

//lint:ignore ST1005 displayed directly in the Telegram connection status
var errTelegramCredential = errors.New("The Telegram Bot credential is unavailable.")

func (h *telegramWorkers) connection(id string) (*telegram.Client, *telegram.Inbox, string, error) {
	var connection object
	h.host.read(func(st *teamState) { connection = obj(obj(obj(st.fields["im"])["connections"])[id]) })
	if !activeTelegram(connection) || !h.host.managedSecretVault() {
		return nil, nil, "", errTelegramCredential
	}
	name := imSecretName(id, "telegram", "TOKEN")
	entries, values := h.host.storedSecrets()
	ref := slices.IndexFunc(entries, func(entry secrets.Entry) bool {
		return entry.Name == name && entry.Purpose == "Telegram IM bot" && !entry.Scope.All && len(entry.Scope.Bots) == 0 &&
			teamVaultRef(name, entry.VaultItem)
	})
	token := values[name]
	if ref < 0 || token == "" {
		return nil, nil, "", errTelegramCredential
	}
	client, err := telegram.NewBotAPI(token, h.host.cfg.telegramAccountTransport)
	if err != nil {
		return nil, nil, "", errTelegramCredential
	}
	account := str(obj(connection["account"])["id"])
	inbox, err := telegram.NewInbox(h.host.home, id, account)
	return client, inbox, account, err
}

func (h *telegramWorkers) run(ctx context.Context, id string, replies <-chan struct{}) {
	var delay time.Duration
	for ctx.Err() == nil {
		h.setStatus(ctx, id, "connecting", "")
		err := h.poll(ctx, id, replies)
		if ctx.Err() != nil {
			return
		}
		message := "Telegram could not finish polling or recording messages."
		nextDelay := min(max(delay*2, time.Second), 30*time.Second)
		var upstream *telegram.APIError
		switch {
		case errors.Is(err, errTelegramCredential):
			message = errTelegramCredential.Error()
			nextDelay = 30 * time.Second
		case errors.As(err, &upstream):
			message = upstream.Error()
			if upstream.Status == http.StatusUnauthorized || upstream.Status == http.StatusConflict {
				nextDelay = 30 * time.Second
			}
			if upstream.RetryAfter > 0 && upstream.RetryAfter < int64((24*time.Hour)/time.Second) {
				nextDelay = max(nextDelay, time.Duration(upstream.RetryAfter)*time.Second)
			}
		}
		h.setStatus(ctx, id, "error", message)
		delay = nextDelay
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (h *telegramWorkers) poll(ctx context.Context, id string, replies <-chan struct{}) error {
	client, inbox, accountID, err := h.connection(id)
	if err != nil {
		return err
	}
	checkCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	account, err := client.CheckBotIdentity(checkCtx)
	cancel()
	if err != nil {
		return err
	}
	if account.ID != accountID {
		return errTelegramCredential
	}
	if err := h.deliver(ctx, id, inbox); err != nil {
		return err
	}
	replyCtx, stopReplies := context.WithCancel(ctx)
	var replyDone chan struct{}
	defer func() {
		stopReplies()
		if replyDone != nil {
			<-replyDone
		}
	}()
	for ctx.Err() == nil {
		if _, err := inbox.ReceiveDirect(ctx, client, account, h.host.storedSecretRedactor()); err != nil {
			return err
		}
		if err := h.deliver(ctx, id, inbox); err != nil {
			return err
		}
		h.setStatus(ctx, id, "ready", "")
		if replyDone == nil {
			replyDone = make(chan struct{})
			go func() {
				defer close(replyDone)
				h.runReplies(replyCtx, id, inbox, client, replies)
			}()
		}
	}
	return ctx.Err()
}
