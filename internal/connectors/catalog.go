package connectors

import (
	_ "embed"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// catalog.json is src/host/team-runtime/core/connectors/catalog.js (0.2.71),
// written by scripts/go-rewrite/generate-connector-catalog.mjs.
//
//go:generate node ../../scripts/go-rewrite/generate-connector-catalog.mjs
//go:embed catalog.json
var catalogJSON []byte

// Auth is how a connector signs in: none, oauth (MCP OAuth in the browser, or
// GitHub's device flow with a known client), key (an API key in a header or a
// query parameter), or custom (a connector the user added).
type Auth struct {
	Kind   string   `json:"kind"`
	Scopes []string `json:"scopes,omitempty"`
	Client *struct {
		ID         string `json:"id"`
		DeviceFlow bool   `json:"deviceFlow,omitempty"`
	} `json:"client,omitempty"`
	Token  bool   `json:"token,omitempty"`
	Header string `json:"header,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	Query  string `json:"query,omitempty"`
	KeyURL string `json:"keyUrl,omitempty"`
}

// Entry is one catalog service.
type Entry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
	About    string `json:"about"`
	Remote   *struct {
		URL string `json:"url"`
	} `json:"remote,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Auth    Auth              `json:"auth"`
	Whoami  *struct {
		URL   string `json:"url"`
		Field string `json:"field"`
	} `json:"whoami,omitempty"`
}

// RemoteURL is the entry's server address ("" for none).
func (e Entry) RemoteURL() string {
	if e.Remote == nil {
		return ""
	}
	return e.Remote.URL
}

// Catalog returns the catalog's entries, mail included. clientID is the GitHub
// OAuth app a deployment registered for device sign-in (GODBOT_GITHUB_OAUTH_CLIENT_ID).
// Each call returns its own copy.
func Catalog(clientID string) []Entry {
	parsed := parsedCatalog()
	entries := make([]Entry, len(parsed))
	for i, entry := range parsed {
		if entry.Remote != nil {
			remote := *entry.Remote
			entry.Remote = &remote
		}
		if entry.Whoami != nil {
			whoami := *entry.Whoami
			entry.Whoami = &whoami
		}
		if entry.Auth.Client != nil {
			client := *entry.Auth.Client
			client.ID = clientID
			entry.Auth.Client = &client
		}
		entry.Auth.Scopes = slices.Clone(entry.Auth.Scopes)
		entry.Headers = maps.Clone(entry.Headers)
		entries[i] = entry
	}
	return entries
}

var parsedCatalog = sync.OnceValue(func() []Entry {
	var entries []Entry
	if err := json.Unmarshal(catalogJSON, &entries); err != nil {
		panic(err)
	}
	return entries
})

// SecretPrefix is the prefix of a connector's secret names: GitHub keeps its
// original GITHUB_TOKEN; other ids become CONNECTOR_<ID>_*.
func SecretPrefix(id string) string {
	return "CONNECTOR_" + nonSecretChars.ReplaceAllString(strings.ToUpper(id), "_")
}

var nonSecretChars = regexp.MustCompile(`[^A-Z0-9]`)

// TokenSecret, RefreshSecret, ClientSecret and KeySecret name where a
// connector's credentials are kept.
func TokenSecret(id string) string {
	if id == "github" {
		return "GITHUB_TOKEN"
	}
	return SecretPrefix(id) + "_TOKEN"
}
func RefreshSecret(id string) string { return SecretPrefix(id) + "_REFRESH" }
func ClientSecret(id string) string  { return SecretPrefix(id) + "_CLIENT_SECRET" }
func KeySecret(id string) string     { return SecretPrefix(id) + "_KEY" }

// EnvSecret names the secret an imported server's variable or header is kept in.
func EnvSecret(id, name string) string {
	out := SecretPrefix(id) + "_" + nonSecretChars.ReplaceAllString(strings.ToUpper(name), "_")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

var (
	nonIDChars   = regexp.MustCompile(`[^a-z0-9]+`)
	edgeDashes   = regexp.MustCompile(`^-+|-+$`)
	leadingDigit = regexp.MustCompile(`^(\d)`)
)

// CustomID is the id of a connector the user adds, from the name they typed:
// never a catalog id, never one taken.
func CustomID(name string, taken map[string]bool, catalog []Entry) string {
	known := func(id string) bool {
		for _, entry := range catalog {
			if entry.ID == id {
				return true
			}
		}
		return false
	}
	base := strings.TrimSpace(strings.ToLower(name))
	base = nonIDChars.ReplaceAllString(base, "-")
	base = edgeDashes.ReplaceAllString(base, "")
	base = leadingDigit.ReplaceAllString(base, "c-$1")
	if len(base) > 28 {
		base = base[:28]
	}
	if base == "" {
		base = "custom"
	}
	id := base
	if known(base) || base == "github" || base == "mail" {
		id = base + "-x"
	}
	for taken[id] || known(id) || len(id) > 32 {
		cut := id
		if len(cut) > 28 {
			cut = cut[:28]
		}
		id = cut + "-" + randomSuffix()
	}
	return id
}

func randomSuffix() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 4)
	for i := range out {
		out[i] = letters[rand.IntN(len(letters))]
	}
	return string(out)
}
