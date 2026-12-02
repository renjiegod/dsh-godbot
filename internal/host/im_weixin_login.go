package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const weixinLoginReceipts = "weixin-login-receipts"
const weixinLoginTTL = 5 * time.Minute
const maxWeixinLogins = 32

var weixinLoginID = regexp.MustCompile(`^wx_[a-f0-9]{16}$`)

type weixinLoginAttempts struct {
	mu     sync.Mutex
	active map[string]*weixinLogin
}

type weixinLogin struct {
	mu        sync.Mutex
	caller    team.Caller
	botID     string
	expiresAt int64
	code      string
	confirmed *weixin.Confirmation
}

type weixinLoginReceipt struct {
	ID        string
	BotID     string
	Caller    team.Caller
	ExpiresAt int64
}

func (r *Runtime) weixinLoginEndpoint(ctx context.Context, caller team.Caller, endpoint string, body object) (object, error) {
	if !caller.IsOwner() {
		return nil, refusal{"bot/forbidden", "IM connection settings require the profile owner."}
	}
	if platform := str(body["platform"]); platform != "weixin" && !(endpoint == "im-login-wait" && platform == "") {
		return nil, refused("This platform has no QR login")
	}
	botID := str(body["botId"])
	var found bool
	r.read(func(st *teamState) { found = st.bot(botID) != nil })
	if !found {
		return nil, refused("Choose a Bot first")
	}
	if !r.managedSecretVault() {
		return nil, refusal{"bot/unavailable", "WeChat login requires the native team vault."}
	}
	client := weixin.New(r.cfg.weixinTransport)
	if endpoint == "im-login-start" {
		return r.startWeixinQR(ctx, caller, botID, client)
	}
	return r.waitWeixinQR(ctx, caller, botID, str(body["loginId"]), client)
}

func (r *Runtime) startWeixinQR(ctx context.Context, caller team.Caller, botID string, client *weixin.Client) (object, error) {
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, err
	}
	id := "wx_" + hex.EncodeToString(entropy[:])
	now := r.now()
	login := &weixinLogin{caller: caller, botID: botID, expiresAt: now + weixinLoginTTL.Milliseconds()}
	registry := &r.weixinLogin
	registry.mu.Lock()
	for existing, attempt := range registry.active {
		if attempt.expiresAt <= now {
			delete(registry.active, existing)
		}
	}
	if len(registry.active) >= maxWeixinLogins {
		registry.mu.Unlock()
		return nil, refused("Too many WeChat QR attempts are active.")
	}
	if _, exists := registry.active[id]; exists {
		registry.mu.Unlock()
		return nil, refused("The QR login identifier collided. Try again.")
	}
	registry.active[id] = login
	registry.mu.Unlock()
	login.mu.Lock()
	defer login.mu.Unlock()
	qr, err := client.StartQR(ctx)
	if err != nil {
		r.removeWeixinAttempt(id)
		return nil, refused("WeChat did not return a code.")
	}
	login.code = qr.Code
	return object{"loginId": id, "qr": qr.Text, "expiresAt": login.expiresAt, "botId": botID}, nil
}

func (r *Runtime) removeWeixinAttempt(id string) {
	r.weixinLogin.mu.Lock()
	delete(r.weixinLogin.active, id)
	r.weixinLogin.mu.Unlock()
}

func (r *Runtime) waitWeixinQR(ctx context.Context, caller team.Caller, botID, id string, client *weixin.Client) (object, error) {
	expired := object{"status": "expired"}
	if !weixinLoginID.MatchString(id) {
		return expired, nil
	}
	r.weixinLogin.mu.Lock()
	login := r.weixinLogin.active[id]
	r.weixinLogin.mu.Unlock()
	if login != nil {
		login.mu.Lock()
		defer login.mu.Unlock()
	}
	raw, found, err := r.home.ReadRecord(ctx, weixinLoginReceipts, id)
	if err != nil {
		return nil, err
	}
	if found {
		var result weixinLoginReceipt
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if result.Caller != caller || result.BotID != botID || result.ExpiresAt <= r.now() {
			return expired, nil
		}
		var exists bool
		r.read(func(st *teamState) {
			exists = managedWeixin(obj(obj(obj(st.fields["im"])["connections"])[result.ID]))
		})
		if !exists {
			return expired, nil
		}
		return object{"status": "done", "id": result.ID}, nil
	}
	if login == nil || login.caller != caller || login.botID != botID || login.expiresAt <= r.now() {
		return expired, nil
	}
	if login.confirmed == nil {
		result, err := client.WaitQR(ctx, login.code)
		if err != nil {
			if errors.Is(err, weixin.ErrNetwork) || errors.Is(err, context.DeadlineExceeded) {
				return object{"status": "waiting"}, nil
			}
			return nil, refused("WeChat could not validate this QR status.")
		}
		if login.expiresAt <= r.now() || result.Status == "expired" {
			r.removeWeixinAttempt(id)
			return expired, nil
		}
		if result.Status != "confirmed" {
			return object{"status": result.Status}, nil
		}
		login.confirmed = &result
		login.code = ""
	}
	confirmation := login.confirmed
	now := r.now()
	view, err := r.saveIMRegistration(ctx, imRegistration{
		platform: "weixin", botID: botID, accountID: confirmation.BotID, name: "WeChat", token: confirmation.Token,
		connection: object{"settings": object{"baseUrl": confirmation.Origin}, "weixinPolling": true,
			"weixinRouteEpoch": uuid.NewString(), "weixinLogin": id,
			"paired":   []any{object{"id": confirmation.OwnerID, "name": confirmation.OwnerID, "at": now}},
			"requests": []any{},
			"chats":    object{confirmation.OwnerID: object{"kind": "direct", "title": confirmation.OwnerID, "at": now}},
		},
		finalize: func(tx *store.WriteTx, connID string) error {
			rows, err := tx.Records(weixinLoginReceipts)
			if err != nil {
				return err
			}
			for _, row := range rows {
				var prior weixinLoginReceipt
				if err := json.Unmarshal(row.Data, &prior); err != nil {
					return err
				}
				if prior.ExpiresAt <= now {
					if err := tx.DeleteRecord(weixinLoginReceipts, row.ID); err != nil {
						return err
					}
				}
			}
			return tx.PutRecord(weixinLoginReceipts, id, mustJSON(weixinLoginReceipt{
				ID: connID, BotID: botID, Caller: caller, ExpiresAt: login.expiresAt,
			}))
		},
	})
	if err != nil {
		return nil, err
	}
	login.confirmed = nil
	r.removeWeixinAttempt(id)
	r.telegramIM.sync()
	return object{"status": "done", "id": view["id"]}, nil
}
