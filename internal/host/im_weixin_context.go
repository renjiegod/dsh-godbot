package host

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/store"
)

const weixinContextMarkers = "weixin-context-cleanup"
const weixinContextPrefix = "im-weixin-context:"

func newWeixinContextRef(connectionID string) string {
	return weixinContextPrefix + connectionID + ":" + uuid.NewString()
}

func validWeixinContextRef(connectionID, ref string) bool {
	prefix := weixinContextPrefix + connectionID + ":"
	if !imConnectionID.MatchString(connectionID) || !strings.HasPrefix(ref, prefix) {
		return false
	}
	raw := strings.TrimPrefix(ref, prefix)
	id, err := uuid.Parse(raw)
	return err == nil && id.String() == raw
}

func (r *Runtime) stageWeixinContexts(ctx context.Context, id string, tokens map[string]string) error {
	if len(tokens) == 0 {
		return nil
	}
	if !r.managedSecretVault() {
		return errWeixinConfiguration
	}
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		for ref := range tokens {
			if !validWeixinContextRef(id, ref) {
				return errors.New("invalid WeChat context reference")
			}
			if err := tx.PutRecord(weixinContextMarkers, ref, mustJSON(id)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return r.cfg.Vault.PutMany(tokens)
}

func (r *Runtime) recoverWeixinContexts(ctx context.Context, selected string) error {
	rows, err := r.home.ReadRecords(ctx, weixinContextMarkers)
	if err != nil {
		return err
	}
	var refs []string
	for _, row := range rows {
		var id string
		if err := decode(row.Data, &id); err != nil || !validWeixinContextRef(id, row.ID) {
			return errors.New("invalid WeChat context cleanup")
		}
		if selected == "" || selected == id {
			refs = append(refs, row.ID)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	if !r.managedSecretVault() {
		return errWeixinConfiguration
	}
	if err := r.cfg.Vault.DeleteMany(refs); err != nil {
		return err
	}
	return r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		for _, ref := range refs {
			if err := tx.DeleteRecord(weixinContextMarkers, ref); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Runtime) tryWeixinContextCleanup(ctx context.Context, id string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.recoverWeixinContexts(cleanupCtx, id); err != nil {
		r.warn("godbot: private WeChat context cleanup is pending")
	}
}

// retireWeixinContexts runs after removing this connection from the team.
// Make every reply reference a cleanup obligation before deleting any value.
func (r *Runtime) retireWeixinContexts(ctx context.Context, id string) error {
	rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
	if err != nil {
		return err
	}
	var refs []string
	for _, row := range rows {
		var reply weixinReply
		if err := decode(row.Data, &reply); err != nil || !validWeixinContextRef(id, reply.TokenRef) {
			return errors.New("invalid WeChat reply context reference")
		}
		refs = append(refs, reply.TokenRef)
	}
	if len(refs) > 0 {
		if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			for _, ref := range refs {
				if err := tx.PutRecord(weixinContextMarkers, ref, mustJSON(id)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return r.recoverWeixinContexts(ctx, id)
}
