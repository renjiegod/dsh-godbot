package host

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/renjiegod/godbot/internal/connectors"
)

const gmailModifyScope = "https://www.googleapis.com/auth/gmail.modify"

// The old host keyed tokens by uppercased, abbreviated address. Names may
// collide even for distinct mailboxes, so do not try either account's token
// when the imported rows cannot establish its owner.
func (h *connectorHub) legacyMailGoogleCredentials(account mailAccount, accounts []mailAccount) (string, string, bool) {
	if account.Auth != "google" || account.Provider != "gmail" || account.GoogleRevision != "" ||
		account.Error != "" || !validMailAddress(account.Address) || !h.r.managedSecretVault() {
		return "", "", false
	}
	accessName := legacyMailSecret(account.Address, "TOKEN")
	refreshName := legacyMailSecret(account.Address, "REFRESH")
	for _, other := range accounts {
		if other.ID != account.ID && other.Auth == "google" && other.GoogleRevision == "" &&
			(legacyMailSecret(other.Address, "TOKEN") == accessName || legacyMailSecret(other.Address, "REFRESH") == refreshName) {
			return "", "", false
		}
	}
	entries, values := h.r.storedSecrets()
	access, refresh := values[accessName], values[refreshName]
	accessCount, refreshCount := 0, 0
	for _, entry := range entries {
		switch entry.Name {
		case accessName:
			accessCount++
		case refreshName:
			refreshCount++
		}
	}
	if accessCount > 1 || refreshCount > 1 {
		return "", "", false
	}
	if !validGoogleToken(access) {
		access = ""
	}
	if !validGoogleToken(refresh) {
		refresh = ""
	}
	return access, refresh, access != "" || (refresh != "" && h.googleMailEnabled())
}

// promoteLegacyMailGoogle keeps the imported account ID and authorizations. It
// verifies the mailbox against Gmail before staging a private vault generation.
// The old team secrets stay available for rollback, but Go uses only the new
// generation after the durable connector update.
func (h *connectorHub) promoteLegacyMailGoogle(ctx context.Context, account mailAccount) (mailAccount, string, error) {
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	saved := h.saved()
	accounts := configuredMail(saved)
	var current mailAccount
	for _, row := range accounts {
		if row.ID == account.ID {
			current = row
			break
		}
	}
	if current.ID == "" || current.Auth != "google" || current.Provider != "gmail" || !strings.EqualFold(current.Address, account.Address) {
		return mailAccount{}, "", errors.New("the Google mailbox changed")
	}
	if current.GoogleRevision != "" {
		access, _, ok := h.mailGoogleCredentials(current)
		if !ok {
			return mailAccount{}, "", errors.New("the Google mailbox credentials are unavailable")
		}
		return current, access, nil
	}
	access, refresh, ok := h.legacyMailGoogleCredentials(current, accounts)
	if !ok {
		return mailAccount{}, "", errors.New("the original Google mailbox credentials are unavailable")
	}
	g := h.mailGoogle
	const unauthorized = googleMailHTTPError(http.StatusUnauthorized)
	var profileErr error = unauthorized
	if access != "" {
		profileErr = g.verifyMailGoogleProfile(ctx, current.Address, access)
	}
	if profileErr == unauthorized && refresh != "" && h.googleMailEnabled() {
		tokens, refreshErr := g.oauth.Refresh(ctx, g.discovery, g.client, refresh)
		if refreshErr != nil {
			if connectors.InvalidGrant(refreshErr) {
				h.markMailGoogleSignInRequired(ctx, saved, current)
			}
			return mailAccount{}, "", errors.New("the original Google mailbox token could not be refreshed")
		}
		if !validMailGoogleRefresh(tokens) {
			return mailAccount{}, "", errors.New("the original Google grant does not support mailbox reads")
		}
		access, refresh = tokens.AccessToken, tokens.RefreshToken
		profileErr = g.verifyMailGoogleProfile(ctx, current.Address, access)
	}
	if profileErr != nil {
		return mailAccount{}, "", errors.New("access to the imported Google mailbox could not be confirmed")
	}
	current.GoogleRevision = newMailRevision()
	rows := mailAccountRows(saved)
	rows[current.ID] = current
	if err := h.persistMailGoogleCredentials(ctx, current, access, refresh, rows); err != nil {
		return mailAccount{}, "", err
	}
	return current, access, nil
}
