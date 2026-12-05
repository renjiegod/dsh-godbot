package link

import (
	"github.com/renjiegod/godbot/internal/relayaccount"
)

// SetAccount changes the account listener without restarting the legacy phone
// link or changing any of its pairing or relay settings.
func (p *Phone) SetAccount(session relayaccount.Session) {
	p.mu.Lock()
	if p.account.Token == session.Token {
		p.mu.Unlock()
		return
	}
	old := p.accountLink
	p.account, p.accountLink = session, nil
	if p.accountTap != nil {
		p.accountTap.close()
		p.accountTap = nil
	}
	p.startAccountLocked()
	p.mu.Unlock()
	if old != nil {
		old.Stop()
	}
}

func (p *Phone) startAccountLocked() {
	session := p.account
	credentials := session.Links[relayaccount.TeamHost]
	override, _ := relayaccount.ServerURL(p.opts.Relay)
	if p.accountLink != nil || session.Token == "" || credentials.DeviceID == "" || p.ctx == nil ||
		p.locked() != "" || p.opts.Relay != "" && override != session.Server {
		return
	}
	var running *HostLink
	var err error
	running, err = NewHostLink(HostOptions{
		URL: session.Server, Identity: credentials.DeviceIdentity, AccessToken: credentials.AccessToken,
		AccountToken: session.Token, Name: &p.opts.Hostname,
		AccountAdmits: func(id, key, kind, device, signature string) bool {
			return (kind == relayaccount.TeamClient || kind == relayaccount.WorkbenchClient) &&
				session.VerifyLink(device, relayaccount.Link{DeviceID: id, IdentityKey: key, Kind: kind, Role: "client", Signature: signature})
		},
		Handle: p.handle, OnReadyCount: func(int) { p.accountReady(running) },
		RetryMin: p.opts.RetryMin, RetryMax: p.opts.RetryMax, HTTPClient: p.opts.HTTPClient, Logger: p.log,
	})
	if err != nil {
		p.log.Warn("could not start the relay account connection")
		return
	}
	p.accountLink = running
	running.Start(p.ctx)
}

func (p *Phone) accountReady(running *HostLink) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if running != p.accountLink || p.feed == nil {
		return
	}
	if len(running.ConnectedDevices()) == 0 {
		if p.accountTap != nil {
			p.accountTap.close()
			p.accountTap = nil
		}
		return
	}
	if p.accountTap == nil || p.accountTap.dead.Load() {
		if p.accountTap != nil {
			p.accountTap.close()
		}
		p.accountTap = p.subscribe(running)
	}
}
