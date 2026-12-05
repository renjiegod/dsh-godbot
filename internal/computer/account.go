package computer

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/relayaccount"
)

// PublishRelayAccount gives the local Computer Host only its own link key and
// the account's verification key. No login proof or signing key is saved.
func PublishRelayAccount(home string, session relayaccount.Session) error {
	if home == "" {
		return nil
	}
	if session.Token == "" {
		err := relayaccount.SaveCompanion(home, session)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := privateDir(home); err != nil {
		return err
	}
	return relayaccount.SaveCompanion(home, session)
}

func (h *Host) serveAccount(ctx context.Context) {
	defer close(h.accountDone)
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	var running *link.HostLink
	var token string
	relay, _ := relayaccount.ServerURL(h.config.relay)
	defer func() {
		if running != nil {
			running.Stop()
		}
	}()
	for {
		session, err := relayaccount.LoadCompanion(h.dir)
		if err != nil || session.Server != relay {
			session = relayaccount.Session{}
		}
		if session.Token != token {
			if running != nil {
				running.Stop()
				running = nil
			}
			token = session.Token
			if token != "" {
				running = h.accountLink(session)
				if running != nil {
					running.Start(ctx)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (h *Host) accountLink(session relayaccount.Session) *link.HostLink {
	local := session.Links[relayaccount.ComputerHost]
	listener, _ := link.NewHostLink(link.HostOptions{
		URL: session.Server, Identity: local.DeviceIdentity, AccessToken: local.AccessToken,
		AccountToken: session.Token, Name: &h.config.name, Handle: h.remote, OnTunnelClosed: h.disconnected,
		AccountAdmits: func(id, key, kind, device, signature string) bool {
			return kind == relayaccount.ComputerClient &&
				session.VerifyLink(device, relayaccount.Link{DeviceID: id, IdentityKey: key, Kind: kind, Role: "client", Signature: signature})
		},
	})
	return listener
}
