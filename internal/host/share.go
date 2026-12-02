// Shared workspaces: the people the owner invites, what each may see and do, their
// browser sessions, the audit, and the shared site.
// Ported from Godbot 0.2.71 src/host/shared-workspace.js; the site's page, script and
// style are src/host/shared-web/ as they were.

package host

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

//go:embed shareweb
var shareWeb embed.FS

var shareRoles = []string{"view", "chat", "manage"}

const (
	shareTextLimit      = 16000
	shareFileLimit      = 2 * 1024 * 1024
	sharePresentedLimit = 16 * 1024 * 1024
	inviteLifetime      = 15 * time.Minute
	sessionLifetime     = 7 * 24 * time.Hour
)

// shareError is a shared workspace failure with its HTTP status (AutomationError).
type shareError struct {
	status  int
	message string
}

func (e *shareError) Error() string { return e.message }

func shareDenied() error { return &shareError{404, "此资源不可用"} }
func shareNoAuth() error { return &shareError{401, "请使用有效的个人邀请登录"} }
func badShare(status int, message string) error {
	return &shareError{status, message}
}

func digestHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func opaqueToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var (
	idPairShape   = regexp.MustCompile(`^([0-9a-f-]{36})\.([a-f0-9]{64})$`)
	resourceShape = regexp.MustCompile(`^(bot|room):[^:/]{1,160}$`)
	sharePath     = regexp.MustCompile(`^/share/api/resources/([^/]+)(?:/(chat|export|files|approve|review)(?:/([^/]+))?)?$`)
	requestShape  = regexp.MustCompile(`^[a-zA-Z0-9-]{1,80}$`)
	base64Text    = regexp.MustCompile(`^[a-zA-Z0-9+/]*={0,2}$`)
)

func idPair(value string) (string, string, error) {
	m := idPairShape.FindStringSubmatch(value)
	if m == nil {
		return "", "", shareNoAuth()
	}
	return m[1], m[2], nil
}

func matchesHash(value, hash string) bool {
	return len(hash) == 64 && subtle.ConstantTimeCompare([]byte(digestHex([]byte(value))), []byte(hash)) == 1
}

// cleanName is a person's or file's name: required, at most 100 characters.
func cleanName(value any) (string, error) {
	text, ok := value.(string)
	text = strings.TrimSpace(text)
	if !ok || text == "" {
		return "", badShare(400, "名称 is required")
	}
	return headOfText(text, 100), nil
}

// shareConfig is the godbot plugin's automation settings (config.automation):
// the shared site's public HTTPS origin and its OIDC provider.
type shareConfig struct {
	PublicURL string `json:"publicUrl"`
	OIDC      struct {
		Issuer          string `json:"issuer"`
		ClientID        string `json:"clientId"`
		ClientSecretEnv string `json:"clientSecretEnv"`
	} `json:"oidc"`
}

// people is the shared workspace (SharedWorkspace).
type people struct {
	r    *Runtime
	cfg  shareConfig
	oidc *sharedOIDC

	grants  sync.Mutex
	mu      sync.Mutex
	streams map[*shareStream]bool
}

func newPeople(r *Runtime) *people {
	p := &people{r: r, streams: map[*shareStream]bool{}}
	p.cfg = r.shareConfig()
	p.oidc = newSharedOIDC(p.cfg, r.cfg.LookupEnv, r.cfg.Now)
	return p
}

// shareConfig reads config.automation of the imported godbot plugin entry
// (cordis.patch.yml, model_config "godbot").
func (r *Runtime) shareConfig() shareConfig {
	var raw string
	_ = r.home.Main.QueryRowContext(r.ctx, "SELECT data FROM model_config WHERE id = 'godbot'").Scan(&raw)
	var entry struct {
		Config struct {
			Automation shareConfig `json:"automation"`
		} `json:"config"`
	}
	_ = json.Unmarshal([]byte(raw), &entry)
	return entry.Config.Automation
}

// ShareHandler serves the dedicated share listener when configured and enabled.
func (r *Runtime) ShareHandler() http.Handler { return r.sched.API.ShareHandler() }

// apiURL is the share site's loopback base URL.
func (p *people) apiURL() string { return p.r.sched.API.ShareURL() }

// origin is where invitations point: the public HTTPS origin when one is set,
// else the loopback listener.
func (p *people) origin() (string, error) {
	if p.cfg.PublicURL == "" {
		return p.apiURL(), nil
	}
	u := sharedPublicURL(p.cfg.PublicURL)
	if u == nil {
		return "", badShare(400, "共享公网地址须为 HTTPS 站点来源")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (p *people) auditRecord(actor, action, resource, target string) object {
	row := object{"id": p.r.cfg.NewID(), "createdAt": isoMillis(p.r.now()), "actor": actor, "teamId": botWorkspaceID, "action": action}
	if resource != "" {
		row["resource"] = resource
	}
	if target != "" {
		row["target"] = target
	}
	return row
}

func (p *people) audit(t *btx, actor, action, resource, target string) {
	t.put("humanAudit", p.auditRecord(actor, action, resource, target))
}

func isoMillis(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

// shareResource is a Bot or group a person may be granted.
type shareResource struct {
	ID, Name, Kind, Subject string
}

func (s shareResource) view(role string) object {
	out := object{"id": s.ID, "name": s.Name, "kind": s.Kind, "subject": s.Subject}
	if role != "" {
		out["role"] = role
	}
	return out
}

// findShareResource resolves a grant key against one workspace snapshot.
func findShareResource(key string, get func(collection, id string) object) (shareResource, bool) {
	if !resourceShape.MatchString(key) {
		return shareResource{}, false
	}
	kind, id, _ := strings.Cut(key, ":")
	if kind == "room" {
		room := get("rooms", id)
		if room == nil || yes(room["private"]) {
			return shareResource{}, false
		}
		for _, member := range strs(room["members"]) {
			if bot := get("bots", member); bot == nil || yes(bot["private"]) {
				return shareResource{}, false
			}
		}
		return shareResource{key, str(room["name"]), kind, id}, true
	}
	bot := get("bots", id)
	if bot == nil || yes(bot["private"]) {
		return shareResource{}, false
	}
	return shareResource{key, str(bot["name"]), kind, id}, true
}

func (p *people) resource(key string) (shareResource, bool) {
	var res shareResource
	var ok bool
	p.r.read(func(st *teamState) { res, ok = findShareResource(key, st.entity) })
	return res, ok
}

func shareResourceIn(t *btx, key string) bool {
	_, ok := findShareResource(key, func(collection, id string) object {
		row := t.row("SELECT data FROM entities WHERE kind = ? AND id = ?", collection, id)
		return decodeRecord(str(row["data"]), nil)
	})
	return ok
}

func (p *people) choices() []any {
	var keys []string
	p.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			keys = append(keys, "bot:"+str(bot["id"]))
		}
		for _, room := range st.all("rooms") {
			keys = append(keys, "room:"+str(room["id"]))
		}
	})
	out := []any{}
	for _, key := range keys {
		if res, ok := p.resource(key); ok {
			out = append(out, res.view(""))
		}
	}
	return out
}

func permissionKeys(person object) []string {
	permissions := obj(person["permissions"])
	keys := make([]string, 0, len(permissions))
	for key := range permissions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// list is what a person is granted now.
func (p *people) list(person object) []any {
	out := []any{}
	permissions := obj(person["permissions"])
	for _, key := range permissionKeys(person) {
		granted := str(permissions[key])
		if res, ok := p.resource(key); ok && slices.Contains(shareRoles, granted) {
			out = append(out, res.view(granted))
		}
	}
	return out
}

func activeSharePerson(person object, id string) bool {
	return id != "" && str(person["id"]) == id && str(person["teamId"]) == botWorkspaceID && !yes(person["revoked"])
}

// The frozen JS invites and sessions did not store a teamId. Their caller
// must resolve a valid person in this team before accepting the legacy record.
func shareCredentialBelongs(record object, id string) bool {
	return id != "" && str(record["id"]) == id && (record["teamId"] == nil || record["teamId"] == "" || record["teamId"] == botWorkspaceID)
}

func sharePermission(person object, key, role string) error {
	granted := slices.Index(shareRoles, str(obj(person["permissions"])[key]))
	minimum := slices.Index(shareRoles, role)
	if granted == -1 || minimum == -1 {
		return shareDenied()
	}
	if granted < minimum {
		return badShare(403, "权限不足")
	}
	return nil
}

func requireSharePermission(t *btx, personID, key, role string) {
	person := t.get("humanPeople", personID)
	if !activeSharePerson(person, personID) {
		throw(shareNoAuth())
	}
	if !shareResourceIn(t, key) {
		throw(shareDenied())
	}
	must(sharePermission(person, key, role))
}

// rights checks a person's grant on a resource, at least role.
func (p *people) rights(personID, key, role string) (object, shareResource, error) {
	person := p.r.record("humanPeople", personID)
	if !activeSharePerson(person, personID) {
		return nil, shareResource{}, shareNoAuth()
	}
	res, ok := p.resource(key)
	if !ok {
		return nil, shareResource{}, shareDenied()
	}
	if err := sharePermission(person, key, role); err != nil {
		return nil, shareResource{}, err
	}
	return person, res, nil
}

func pickFields(row object, fields ...string) object {
	out := object{}
	for _, key := range fields {
		if value, ok := row[key]; ok && value != nil {
			out[key] = value
		}
	}
	return out
}

// Owner serves the owner's automation.people.* actions.
func (p *people) Owner(ctx context.Context, req map[string]any) (any, error) {
	value, err := p.owner(ctx, req)
	var se *shareError
	if errors.As(err, &se) {
		return nil, refused(se.message)
	}
	return value, err
}

func (p *people) owner(ctx context.Context, req object) (any, error) {
	if team := str(req["teamId"]); team != botWorkspaceID {
		return nil, refused("请选择当前 Bot 团队。")
	}
	action := str(req["action"])
	if action == "automation.people.list" {
		peopleRows := []any{}
		for _, person := range p.r.records("humanPeople") {
			if str(person["teamId"]) == botWorkspaceID {
				peopleRows = append(peopleRows, pickFields(person, "id", "name", "permissions", "revision", "revoked", "oidcEmail"))
			}
		}
		var audit []object
		for _, row := range p.r.records("humanAudit") {
			if str(row["teamId"]) == botWorkspaceID {
				delete(row, "seq")
				audit = append(audit, row)
			}
		}
		audit = audit[max(0, len(audit)-80):]
		slices.Reverse(audit)
		auditRows := []any{}
		for _, row := range audit {
			auditRows = append(auditRows, row)
		}
		return object{"sso": p.oidc.enabled(), "resources": p.choices(), "people": peopleRows, "audit": auditRows}, nil
	}
	// A grant change and a shared mutation cannot pass one another after the
	// actor's permission has been checked.
	p.grants.Lock()
	defer p.grants.Unlock()
	id := str(req["id"])
	const actor = "owner"
	switch action {
	case "automation.people.invite":
		if id != "" && !activeSharePerson(p.r.record("humanPeople", id), id) {
			return nil, shareDenied()
		}
		if p.apiURL() == "" {
			if _, err := p.r.sched.API.Start(ctx); err != nil {
				return nil, err
			}
		}
		origin, err := p.origin()
		if err != nil {
			return nil, err
		}
		key := opaqueToken()
		var out object
		err = p.r.transact(func(t *btx) {
			person := t.get("humanPeople", id)
			if id != "" {
				if !activeSharePerson(person, id) {
					throw(shareDenied())
				}
			} else {
				name, err := cleanName(req["name"])
				if err != nil {
					throw(err)
				}
				person = object{"id": p.r.cfg.NewID(), "createdAt": isoMillis(p.r.now()), "teamId": botWorkspaceID, "name": name,
					"permissions": object{}, "revision": float64(0)}
				if p.oidc.enabled() {
					email, err := p.validateEmail(t, req["email"], "")
					if err != nil {
						throw(err)
					}
					if email != "" {
						person["oidcEmail"] = email
					}
				}
				person = t.put("humanPeople", person)
			}
			expires := p.r.now() + inviteLifetime.Milliseconds()
			invite := t.put("humanInvites", object{"id": p.r.cfg.NewID(), "createdAt": isoMillis(p.r.now()),
				"teamId": botWorkspaceID, "personId": person["id"], "hash": digestHex([]byte(key)), "expires": expires})
			p.audit(t, actor, "invite", "", str(person["id"]))
			out = object{"id": person["id"], "expires": expires, "url": origin + "/share/#invite=" + str(invite["id"]) + "." + key}
		})
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	if id == "" {
		return nil, shareDenied()
	}
	switch action {
	case "automation.people.permissions":
		input := obj(req["permissions"])
		if input == nil {
			return nil, badShare(400, "请选择资源权限")
		}
		permissions := object{}
		for key, role := range input {
			if !resourceShape.MatchString(key) || !slices.Contains(shareRoles, str(role)) {
				return nil, shareDenied()
			}
			permissions[key] = role
		}
		err := p.r.transact(func(t *btx) {
			current := t.get("humanPeople", id)
			if !activeSharePerson(current, id) {
				throw(shareDenied())
			}
			for key := range permissions {
				if !shareResourceIn(t, key) {
					throw(shareDenied())
				}
			}
			revision, _ := integer(current["revision"])
			if expected, ok := req["revision"]; ok && expected != nil {
				if n, isNumber := integer(expected); !isNumber || n != revision {
					throw(badShare(409, "权限已更新，请重新读取"))
				}
			}
			before := str(current["oidcEmail"])
			email := before
			if _, given := req["oidcEmail"]; p.oidc.enabled() && given {
				checked, err := p.validateEmail(t, req["oidcEmail"], str(current["id"]))
				if err != nil {
					throw(err)
				}
				email = checked
			}
			patch := object{"permissions": permissions, "revision": float64(revision + 1)}
			if email != before {
				patch["oidcEmail"], patch["oidcSubject"] = textOrNil(email), nil
			}
			t.update("humanPeople", str(current["id"]), patch)
			if email != before {
				for _, session := range t.all("humanSessions") {
					sessionID := str(session["id"])
					if shareCredentialBelongs(session, sessionID) && str(session["personId"]) == id && str(session["method"]) == "oidc" {
						t.remove("humanSessions", sessionID)
					}
				}
				p.audit(t, actor, "sso-mapping", "", str(current["id"]))
			}
			old := obj(current["permissions"])
			keys := map[string]bool{}
			for key := range old {
				keys[key] = true
			}
			for key := range permissions {
				keys[key] = true
			}
			ordered := make([]string, 0, len(keys))
			for key := range keys {
				ordered = append(ordered, key)
			}
			sort.Strings(ordered)
			changes := []any{}
			for _, key := range ordered {
				if str(old[key]) != str(permissions[key]) {
					changes = append(changes, object{"resource": key, "before": textOrNil(str(old[key])), "after": textOrNil(str(permissions[key]))})
				}
			}
			t.put("humanAudit", object{"id": p.r.cfg.NewID(), "createdAt": isoMillis(p.r.now()), "actor": actor,
				"teamId": botWorkspaceID, "action": "permissions", "target": current["id"], "changes": changes})
		})
		if err != nil {
			return nil, err
		}
	case "automation.people.revoke":
		err := p.r.transact(func(t *btx) {
			if !activeSharePerson(t.get("humanPeople", id), id) {
				throw(shareDenied())
			}
			t.update("humanPeople", id, object{"revoked": true, "permissions": object{}})
			p.audit(t, actor, "revoke", "", id)
		})
		if err != nil {
			return nil, err
		}
	default:
		return nil, shareDenied()
	}
	p.notify()
	return object{"ok": true}, nil
}

func textOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

var emailShape = regexp.MustCompile(`^[^\s@]{1,128}@[^\s@]{1,128}\.[^\s@]{1,63}$`)

// normalizeEmail is shared-oidc.js normalizeEmail ("" when invalid).
func normalizeEmail(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	text = strings.TrimSpace(text)
	if !emailShape.MatchString(text) {
		return ""
	}
	return strings.ToLower(text)
}

// validateEmail checks an organization email a person signs in with: valid, and
// no other active person's.
func (p *people) validateEmail(t *btx, value any, except string) (string, error) {
	if value == nil || value == "" {
		return "", nil
	}
	email := normalizeEmail(value)
	if email == "" {
		return "", badShare(400, "请输入有效的组织账号邮箱")
	}
	for _, person := range t.all("humanPeople") {
		if !yes(person["revoked"]) && str(person["id"]) != except && str(person["oidcEmail"]) == email {
			return "", badShare(409, "该组织账号已经关联")
		}
	}
	return email, nil
}

// --- the shared site ------------------------------------------------------------------

const shareCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func shareSend(w http.ResponseWriter, status int, contentType string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", shareCSP)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func shareJSON(w http.ResponseWriter, status int, value any) {
	shareSend(w, status, "application/json; charset=utf-8", []byte(jsStringify(value)))
}

func shareFailure(w http.ResponseWriter, err error) {
	var se *shareError
	if errors.As(err, &se) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(se.status)
		_, _ = io.WriteString(w, jsStringify(object{"error": se.message}))
		return
	}
	var r refusal
	message := "共享操作失败"
	if errors.As(err, &r) {
		message = r.message
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, jsStringify(object{"error": message}))
}

// bodyOf reads a JSON object body of at most max bytes.
func shareBody(r *http.Request, limit int64) (object, error) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil, badShare(415, "仅接受 JSON")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, badShare(400, "无效请求")
	}
	if int64(len(data)) > limit {
		return nil, badShare(413, "请求过大")
	}
	var doc any
	if json.Unmarshal(data, &doc) == nil {
		if out, ok := doc.(map[string]any); ok && out != nil {
			return out, nil
		}
	}
	return nil, badShare(400, "无效请求")
}

func (p *people) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := p.handle(w, r); err != nil {
		shareFailure(w, err)
	}
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func (p *people) handle(w http.ResponseWriter, r *http.Request) error {
	origin, err := p.origin()
	if err != nil {
		return err
	}
	apiURL := p.apiURL()
	if r.Host != hostOf(origin) && r.Host != hostOf(apiURL) {
		return badShare(403, "请求来源无效")
	}
	localOrigin := origin
	if r.Host == hostOf(apiURL) {
		localOrigin = apiURL
	}
	if from := r.Header.Get("Origin"); (from != "" && from != localOrigin) || (r.Method == http.MethodPost && from != localOrigin) {
		return badShare(403, "请求来源无效")
	}
	route := r.URL.Path
	if r.Method == http.MethodGet {
		switch route {
		case "/share", "/share/":
			return p.asset(w, "index.html", "text/html; charset=utf-8")
		case "/share/app.js":
			return p.asset(w, "app.js", "text/javascript; charset=utf-8")
		case "/share/app.css":
			return p.asset(w, "app.css", "text/css; charset=utf-8")
		case "/share/icon.svg":
			return p.asset(w, "icon.svg", "image/svg+xml")
		case "/share/icon.png":
			return p.asset(w, "icon.png", "image/png")
		case "/share/api/sign-in":
			shareJSON(w, 200, object{"sso": p.oidc.enabled() && r.Host == p.oidc.publicHost()})
			return nil
		case "/share/oidc/start":
			return p.oidc.begin(w, r)
		case "/share/oidc/callback":
			return p.signIn(w, r)
		}
	}
	if r.Method == http.MethodPost && route == "/share/api/join" {
		input, err := shareBody(r, 64000)
		if err != nil {
			return err
		}
		return p.redeem(w, input)
	}
	person, err := p.user(r)
	if err != nil {
		return err
	}
	personID := str(person["id"])
	if r.Method == http.MethodGet && route == "/share/api/events" {
		p.subscribe(w, r)
		return nil
	}
	if r.Method == http.MethodGet && route == "/share/api/me" {
		shareJSON(w, 200, object{"id": person["id"], "name": person["name"], "resources": p.list(person)})
		return nil
	}
	if r.Method == http.MethodGet && route == "/share/api/search" {
		return p.search(w, r, person)
	}
	m := sharePath.FindStringSubmatch(route)
	if m == nil {
		return shareDenied()
	}
	key, err := url.PathUnescape(m[1])
	if err != nil {
		return shareDenied()
	}
	action, item := m[2], m[3]
	if _, _, err := p.rights(personID, key, "view"); err != nil {
		return err
	}
	switch {
	case r.Method == http.MethodGet && action == "":
		view, err := p.detail(r.Context(), personID, key, false)
		if err != nil {
			return err
		}
		shareJSON(w, 200, view)
		return nil
	case r.Method == http.MethodGet && action == "export" && item == "":
		view, err := p.detail(r.Context(), personID, key, true)
		if err != nil {
			return err
		}
		if err := p.r.transact(func(t *btx) {
			requireSharePermission(t, personID, key, "view")
			p.audit(t, personID, "export", key, "")
		}); err != nil {
			return err
		}
		if _, _, err := p.rights(personID, key, "view"); err != nil {
			return err
		}
		shareJSON(w, 200, view)
		return nil
	case r.Method == http.MethodGet && action == "files" && item != "":
		fileID, err := url.PathUnescape(item)
		if err != nil {
			return shareDenied()
		}
		return p.download(w, r, personID, key, fileID)
	case r.Method == http.MethodPost && item == "" && slices.Contains([]string{"chat", "files", "approve", "review"}, action):
		limit := int64(64000)
		if action == "files" {
			limit = 3 * 1024 * 1024
		}
		input, err := shareBody(r, limit)
		if err != nil {
			return err
		}
		result, err := p.mutate(r, key, action, input)
		if err != nil {
			return err
		}
		p.notify()
		shareJSON(w, 200, result)
		return nil
	}
	return shareDenied()
}

func (p *people) asset(w http.ResponseWriter, name, contentType string) error {
	data, err := shareWeb.ReadFile("shareweb/" + name)
	if err != nil {
		return shareDenied()
	}
	shareSend(w, 200, contentType, data)
	return nil
}

// cookieName is the shared site's session cookie, one per Godbot home.
func (p *people) cookieName() string {
	return "gb_person_" + digestHex([]byte(p.r.home.Dir))[:12]
}

func (p *people) issueCookie(w http.ResponseWriter, sessionID, key string) {
	origin, _ := p.origin()
	value := p.cookieName() + "=" + sessionID + "." + key + "; Path=/share/; HttpOnly; SameSite=Strict; Max-Age=604800"
	if strings.HasPrefix(origin, "https:") {
		value += "; Secure"
	}
	w.Header().Add("Set-Cookie", value)
}

// user is the signed-in person of a request.
func (p *people) user(r *http.Request) (object, error) {
	name := p.cookieName() + "="
	var value string
	for _, part := range strings.Split(r.Header.Get("Cookie"), ";") {
		if part = strings.TrimSpace(part); strings.HasPrefix(part, name) {
			value = strings.TrimPrefix(part, name)
			break
		}
	}
	id, token, err := idPair(value)
	if err != nil {
		return nil, err
	}
	session := p.r.record("humanSessions", id)
	expires, _ := integer(session["expires"])
	if !shareCredentialBelongs(session, id) || expires <= p.r.now() || !matchesHash(token, str(session["hash"])) {
		return nil, shareNoAuth()
	}
	personID := str(session["personId"])
	person := p.r.record("humanPeople", personID)
	if !activeSharePerson(person, personID) {
		return nil, shareNoAuth()
	}
	return person, nil
}

// redeem exchanges a one-time invitation for a browser session.
func (p *people) redeem(w http.ResponseWriter, input object) error {
	id, token, err := idPair(str(input["invite"]))
	if err != nil {
		return err
	}
	key := opaqueToken()
	var sessionID string
	p.grants.Lock()
	defer p.grants.Unlock()
	err = p.r.transact(func(t *btx) {
		invite := t.get("humanInvites", id)
		expires, _ := integer(invite["expires"])
		if !shareCredentialBelongs(invite, id) || yes(invite["used"]) || expires <= p.r.now() || !matchesHash(token, str(invite["hash"])) {
			throw(shareNoAuth())
		}
		personID := str(invite["personId"])
		person := t.get("humanPeople", personID)
		if !activeSharePerson(person, personID) {
			throw(shareNoAuth())
		}
		t.update("humanInvites", id, object{"hash": nil, "used": true})
		p.audit(t, str(person["id"]), "redeem", "", str(person["id"]))
		sessionID = p.r.cfg.NewID()
		t.put("humanSessions", object{"id": sessionID, "createdAt": isoMillis(p.r.now()), "teamId": botWorkspaceID, "personId": person["id"],
			"hash": digestHex([]byte(key)), "expires": p.r.now() + sessionLifetime.Milliseconds()})
	})
	if err != nil {
		return err
	}
	p.issueCookie(w, sessionID, key)
	shareJSON(w, 200, object{"ok": true})
	return nil
}

// signIn finishes an organization sign-in: the verified email names exactly one
// person, whose first sign-in binds the identity's subject.
func (p *people) signIn(w http.ResponseWriter, r *http.Request) error {
	identity, err := p.oidc.identity(r)
	if err != nil {
		return err
	}
	key := opaqueToken()
	var sessionID string
	p.grants.Lock()
	defer p.grants.Unlock()
	err = p.r.transact(func(t *btx) {
		var matches []object
		for _, person := range t.all("humanPeople") {
			if activeSharePerson(person, str(person["id"])) && str(person["oidcEmail"]) == identity.email {
				matches = append(matches, person)
			}
		}
		if len(matches) != 1 {
			throw(shareNoAuth())
		}
		person := matches[0]
		if subject := str(person["oidcSubject"]); subject != "" && subject != identity.subject {
			throw(shareNoAuth())
		}
		if str(person["oidcSubject"]) == "" {
			t.update("humanPeople", str(person["id"]), object{"oidcSubject": identity.subject})
		}
		p.audit(t, str(person["id"]), "sso-sign-in", "", str(person["id"]))
		sessionID = p.r.cfg.NewID()
		t.put("humanSessions", object{"id": sessionID, "createdAt": isoMillis(p.r.now()), "teamId": botWorkspaceID, "personId": person["id"],
			"hash": digestHex([]byte(key)), "method": "oidc", "expires": p.r.now() + sessionLifetime.Milliseconds()})
	})
	if err != nil {
		return err
	}
	p.issueCookie(w, sessionID, key)
	w.Header().Set("Location", "/share/")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusSeeOther)
	return nil
}

// --- what a person sees -----------------------------------------------------------------

type shareRows struct {
	messages, tasks, approvals, offered []any
}

func sharedTaskBelongs(task object, res shareResource) bool {
	return res.Kind == "bot" && str(task["teamId"]) == botWorkspaceID && str(task["ownerId"]) == res.Subject
}

// sessionOf is the session a resource's conversation goes on in.
func (p *people) sessionOf(res shareResource) string {
	var id string
	p.r.read(func(st *teamState) {
		if res.Kind == "room" {
			id = roomPart(st.room(res.Subject))
			return
		}
		id = currentPart(st.bot(res.Subject))
	})
	return id
}

func (p *people) page(ctx context.Context, res shareResource, cursor any) (object, error) {
	endpoint, payload := "chat", object{"botId": res.Subject}
	if res.Kind == "room" {
		endpoint, payload = "room-chat", object{"roomId": res.Subject}
	}
	if cursor != nil {
		payload["cursor"] = cursor
	}
	answer := p.r.teamService.Call(ctx, team.RemotePeer, team.Request{Endpoint: endpoint, Payload: jsonText(payload)})
	if !answer.OK || answer.Value == nil {
		return nil, badShare(503, "聊天分页未能继续")
	}
	var page object
	if err := json.Unmarshal(jsonText(*answer.Value), &page); err != nil {
		return nil, err
	}
	return page, nil
}

func (p *people) botRows(ctx context.Context, res shareResource, full bool) (shareRows, error) {
	out := shareRows{messages: []any{}, tasks: []any{}, approvals: []any{}, offered: []any{}}
	var cursor any
	seen := map[string]bool{}
	for {
		page, err := p.page(ctx, res, cursor)
		if err != nil {
			return out, err
		}
		var rows []any
		for _, row := range objects(page["items"]) {
			kind := str(row["kind"])
			if kind != "bot" && kind != "user" && kind != "post" {
				continue
			}
			text, hasText := row["text"].(string)
			if !hasText {
				text = strings.Join(strs(row["texts"]), "\n")
			}
			if text != "" {
				rows = append(rows, object{"kind": kind, "text": text, "time": row["time"]})
			}
			for _, file := range objects(row["files"]) {
				seq, seqOK := integer(file["seq"])
				index, indexOK := integer(file["index"])
				sessionID := str(file["sessionId"])
				if sessionID == "" || !seqOK || !indexOK {
					continue
				}
				if _, err := p.shareablePath(ctx, res, sessionID, seq, index); err != nil {
					continue
				}
				id := "presented-" + base64.RawURLEncoding.EncodeToString(jsonText([]any{sessionID, seq, index}))
				out.offered = append(out.offered, object{"id": id, "name": file["name"]})
			}
		}
		out.messages = append(rows, out.messages...)
		cursor = page["cursor"]
		if !full || cursor == nil {
			break
		}
		key := string(jsonText(cursor))
		if seen[key] {
			return out, badShare(503, "聊天分页未能继续")
		}
		seen[key] = true
	}
	for _, raw := range p.r.approvalsView() {
		card := raw.(object)
		if !yes(card["answerable"]) || str(card["tool"]) == nativeWindowToolName {
			continue
		}
		mine := str(card["roomId"]) == res.Subject
		if res.Kind != "room" {
			mine = str(card["roomId"]) == "" && str(card["botId"]) == res.Subject
		}
		if mine {
			out.approvals = append(out.approvals, object{"id": card["id"], "text": card["reason"], "tool": card["tool"]})
		}
	}
	if res.Kind != "room" {
		for _, task := range p.r.records("tasks") {
			if sharedTaskBelongs(task, res) {
				out.tasks = append(out.tasks, pickFields(task, "id", "title", "status", "criteria", "evidence", "evidenceRevision", "revision"))
			}
		}
	}
	return out, nil
}

// detail is one resource as its person sees it: the latest 100 messages (all of
// them for an export), its tasks, open approvals and files.
func (p *people) detail(ctx context.Context, personID, key string, full bool) (object, error) {
	_, res, err := p.rights(personID, key, "view")
	if err != nil {
		return nil, err
	}
	rows, err := p.botRows(ctx, res, full)
	if err != nil {
		return nil, err
	}
	files := []any{}
	for _, meta := range p.r.records("humanFileMeta") {
		if str(meta["teamId"]) == botWorkspaceID && str(meta["resource"]) == key {
			files = append(files, pickFields(meta, "id", "name", "bytes", "sha256"))
		}
	}
	files = append(files, rows.offered...)
	person, _, err := p.rights(personID, key, "view")
	if err != nil {
		return nil, err
	}
	messages := rows.messages
	if !full {
		messages = messages[max(0, len(messages)-100):]
	}
	out := res.view(str(obj(person["permissions"])[key]))
	out["messages"], out["tasks"], out["approvals"], out["files"] = messages, rows.tasks, rows.approvals, files
	return out, nil
}

// shareablePath is a presented file a granted conversation may hand out: an
// absolute path, inside the folder its Bot or group works in, outside Godbot's data
// and every private Bot's folder.
func (p *people) shareablePath(ctx context.Context, res shareResource, sessionID string, seq, index int64) (string, error) {
	events, err := p.r.db.Read(ctx, sessionID, seq)
	if err != nil || len(events) == 0 || events[0].Seq != seq || events[0].Type != "deliverables/presented" {
		return "", shareDenied()
	}
	var data struct {
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if json.Unmarshal(events[0].Data, &data) != nil || index < 0 || index >= int64(len(data.Files)) {
		return "", shareDenied()
	}
	path := data.Files[index].Path
	if path == "" || !filepath.IsAbs(path) {
		return "", shareDenied()
	}
	owner := teamView{p.r}.Owner(sessionID)
	switch {
	case res.Kind == "bot" && (owner.BotID != res.Subject || owner.RoomID != "" ||
		(owner.Kind != turns.PrivateChat && owner.Kind != turns.PastPart)):
		return "", shareDenied()
	case res.Kind == "room" && owner.RoomID != res.Subject:
		return "", shareDenied()
	}
	folder := p.r.cwdFor(sessionID)
	root, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return "", shareDenied()
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", shareDenied()
	}
	rel, err := filepath.Rel(root, actual)
	if err != nil || rel == "." || !filepath.IsLocal(rel) || p.inData(actual) || p.privateClash(actual) {
		return "", shareDenied()
	}
	return actual, nil
}

// within reports a path inside (or equal to) a folder.
func within(path, folder string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// inData is folders.js inData: Godbot's data, except the team workspace inside it.
func (p *people) inData(path string) bool {
	data, err := filepath.EvalSymlinks(p.r.home.Dir)
	if err != nil {
		return true
	}
	if !within(path, data) {
		return false
	}
	team, err := filepath.EvalSymlinks(p.r.cfg.WorkDir)
	return err != nil || !(within(path, team) && team != data && within(team, data))
}

// privateClash is privacy.js privateClash: a path in or around a private Bot's folder.
func (p *people) privateClash(path string) bool {
	var dirs []string
	p.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			if yes(bot["private"]) && str(bot["workDir"]) != "" {
				dirs = append(dirs, str(bot["workDir"]))
			}
		}
	})
	for _, dir := range dirs {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			real = dir
		}
		if within(path, real) || within(real, path) {
			return true
		}
	}
	return false
}

// download sends a granted file: one a person uploaded, or one the conversation
// presented, read without following a link and checked again after the read.
func (p *people) download(w http.ResponseWriter, r *http.Request, personID, key, id string) error {
	_, res, err := p.rights(personID, key, "view")
	if err != nil {
		return err
	}
	var data []byte
	var name string
	if raw, ok := strings.CutPrefix(id, "presented-"); ok {
		view, err := p.detail(r.Context(), personID, key, true)
		if err != nil {
			return err
		}
		var file object
		for _, item := range objects(view["files"]) {
			if str(item["id"]) == id {
				file = item
			}
		}
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		var ref []any
		if file == nil || err != nil || json.Unmarshal(decoded, &ref) != nil || len(ref) != 3 {
			return shareDenied()
		}
		seq, seqOK := ref[1].(float64)
		index, indexOK := ref[2].(float64)
		if !seqOK || !indexOK {
			return shareDenied()
		}
		data, err = p.readPresented(r.Context(), res, str(ref[0]), int64(seq), int64(index))
		if err != nil {
			return shareDenied()
		}
		name = str(file["name"])
	} else {
		meta := p.r.record("humanFileMeta", id)
		if meta == nil || str(meta["teamId"]) != botWorkspaceID || str(meta["resource"]) != key {
			return shareDenied()
		}
		stored := p.r.record("humanFileBytes", id)
		if stored == nil {
			return shareDenied()
		}
		data, err = base64.StdEncoding.DecodeString(str(stored["data"]))
		if err != nil {
			return shareDenied()
		}
		name = str(meta["name"])
	}
	if _, _, err := p.rights(personID, key, "view"); err != nil {
		return err
	}
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+encodeURIComponent(name))
	shareSend(w, 200, "application/octet-stream", data)
	return nil
}

func (p *people) readPresented(ctx context.Context, res shareResource, sessionID string, seq, index int64) ([]byte, error) {
	path, err := p.shareablePath(ctx, res, sessionID, seq, index)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > sharePresentedLimit {
		return nil, shareDenied()
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, shareDenied()
	}
	again, err := p.shareablePath(ctx, res, sessionID, seq, index)
	if err != nil {
		return nil, err
	}
	current, err := os.Stat(again)
	if err != nil || !os.SameFile(current, info) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return nil, shareDenied()
	}
	return data, nil
}

// encodeURIComponent is JavaScript's encodeURIComponent.
func encodeURIComponent(value string) string {
	var b strings.Builder
	for _, c := range []byte(value) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
	}
	return b.String()
}

// mutate is what a person does in a resource: chat and upload (chat), answer
// approvals and review tasks (manage).
func (p *people) mutate(r *http.Request, key, action string, input object) (any, error) {
	p.grants.Lock()
	defer p.grants.Unlock()
	// Recheck the credential inside the grant lock so an owner can invalidate
	// a pending request's session as part of a permission change.
	person, err := p.user(r)
	if err != nil {
		return nil, err
	}
	personID, ctx := str(person["id"]), r.Context()
	role := "chat"
	if action == "approve" || action == "review" {
		role = "manage"
	}
	person, res, err := p.rights(personID, key, role)
	if err != nil {
		return nil, err
	}
	switch action {
	case "files":
		name, err := cleanName(input["name"])
		if err != nil {
			return nil, err
		}
		encoded, ok := input["data"].(string)
		if !ok || !base64Text.MatchString(encoded) {
			return nil, badShare(400, "无效附件")
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(data) > shareFileLimit || base64.StdEncoding.EncodeToString(data) != encoded {
			return nil, badShare(400, "附件超过限制或编码有误")
		}
		meta := object{"id": p.r.cfg.NewID(), "createdAt": isoMillis(p.r.now()), "resource": key, "teamId": botWorkspaceID,
			"name": name, "bytes": float64(len(data)), "sha256": digestHex(data)}
		err = p.r.transact(func(t *btx) {
			requireSharePermission(t, personID, key, role)
			t.put("humanFileMeta", meta)
			t.put("humanFileBytes", object{"id": meta["id"], "data": encoded})
			p.audit(t, personID, "file", key, str(meta["id"]))
		})
		if err != nil {
			return nil, err
		}
		return pickFields(meta, "id", "name", "bytes", "sha256"), nil
	case "review":
		task := p.r.record("tasks", str(input["id"]))
		if !sharedTaskBelongs(task, res) {
			return nil, shareDenied()
		}
		approve, isBool := input["approve"].(bool)
		revision, _ := integer(task["revision"])
		evidence, _ := integer(task["evidenceRevision"])
		inputRevision, revOK := integer(input["revision"])
		inputEvidence, evOK := integer(input["evidenceRevision"])
		if !isBool || !revOK || inputRevision != revision || str(task["status"]) != "reported" || !evOK || inputEvidence != evidence {
			return nil, badShare(409, "任务证据或状态已更改")
		}
		req := object{"action": "task.review", "taskId": task["id"], "approve": approve, "expectedRevision": task["revision"],
			"expectedEvidenceRevision": task["evidenceRevision"]}
		if !approve {
			reason := strings.TrimSpace(str(input["reason"]))
			if reason == "" {
				return nil, badShare(400, "退回原因 is required")
			}
			req["evidence"] = reason
		}
		decision := "review.reject"
		if approve {
			decision = "review.accept"
		}
		tasks := p.r.board.tasks
		value, err := tasks.mutateWith(ctx, req, func(t *btx, env *boardEnv, req object) object {
			requireSharePermission(t, personID, key, role)
			if !sharedTaskBelongs(t.get("tasks", str(task["id"])), res) {
				throw(shareDenied())
			}
			result := tasks.apply(t, env, req)
			p.audit(t, personID, decision, key, str(result["reviewMessageId"]))
			return result
		})
		if err != nil {
			return nil, err
		}
		result := obj(value)
		return object{"id": task["id"], "status": result["status"]}, nil
	case "approve":
		choice := str(input["choice"])
		if choice != "allow" && choice != "reject" {
			return nil, badShare(400, "无效决定")
		}
		var request object
		for _, raw := range p.r.approvalsView() {
			card := raw.(object)
			if str(card["id"]) != str(input["id"]) || !yes(card["answerable"]) || str(card["tool"]) == nativeWindowToolName {
				continue
			}
			if res.Kind == "room" && str(card["roomId"]) == res.Subject ||
				res.Kind == "bot" && str(card["botId"]) == res.Subject && str(card["roomId"]) == "" {
				request = card
			}
		}
		if request == nil {
			return nil, shareDenied()
		}
		// The in-memory approval consumes the card outside SQLite. Persist the
		// intent first so a failed receipt cannot erase the attempted decision.
		audit := p.auditRecord(personID, "approval."+choice, key, str(request["id"]))
		audit["status"] = "pending"
		if err := p.r.transact(func(t *btx) {
			requireSharePermission(t, personID, key, role)
			t.put("humanAudit", audit)
		}); err != nil {
			return nil, err
		}
		answer := p.r.answerApproval(ctx, team.RemotePeer, str(request["id"]), choice)
		status := "applied"
		if !answer.OK {
			status = "stale"
		}
		if err := p.r.transact(func(t *btx) {
			t.update("humanAudit", str(audit["id"]), object{"status": status})
		}); err != nil {
			return nil, err
		}
		if !answer.OK {
			return nil, shareDenied()
		}
		return object{"ok": true}, nil
	case "chat":
		text, ok := input["text"].(string)
		text = strings.TrimSpace(text)
		if !ok || text == "" {
			return nil, badShare(400, "消息 is required")
		}
		requestID, _ := input["requestId"].(string)
		if utf16Length(text) > shareTextLimit || !requestShape.MatchString(requestID) {
			return nil, badShare(400, "消息或请求编号无效")
		}
		labeled := "[" + str(person["name"]) + "] " + text
		id := "shared-" + personID + "-" + requestID
		fingerprint := digestHex(jsonText([]any{key, text}))
		var sent bool
		err := p.r.transact(func(t *btx) {
			requireSharePermission(t, personID, key, role)
			previous := t.get("humanAudit", id)
			switch {
			case previous != nil && (str(previous["teamId"]) != botWorkspaceID || str(previous["actor"]) != personID ||
				str(previous["resource"]) != key || str(previous["fingerprint"]) != fingerprint):
				throw(badShare(409, "请求编号已被使用"))
			case previous != nil && str(previous["status"]) == "sent":
				sent = true
				return
			case previous != nil:
				throw(badShare(409, "上一条消息等待核对"))
			}
			t.put("humanAudit", object{"id": id, "createdAt": isoMillis(p.r.now()), "actor": personID, "teamId": botWorkspaceID,
				"action": "chat", "resource": key, "fingerprint": fingerprint, "status": "sending"})
		})
		if err != nil || sent {
			return object{"ok": true}, err
		}
		sessionID := p.sessionOf(res)
		if err := p.r.ensureSession(ctx, sessionID); err != nil {
			return nil, err
		}
		p.r.engine.RegisterPrompt(id, turns.Origin{Kind: "person", Actor: personID})
		if err := p.r.engine.Prompt(ctx, turns.PromptRequest{RequestID: id, SessionID: sessionID, Mode: turns.ModeQueue,
			Content: []llm.Block{llm.Text(labeled)}}); err != nil {
			return nil, err
		}
		if err := p.r.transact(func(t *btx) { t.update("humanAudit", id, object{"status": "sent"}) }); err != nil {
			return nil, err
		}
		return object{"ok": true}, nil
	}
	return nil, shareDenied()
}

// search finds a text in what a person may read.
func (p *people) search(w http.ResponseWriter, r *http.Request, person object) error {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	q = string([]rune(q)[:min(len([]rune(q)), 200)])
	results := []object{}
	if q != "" {
		needle := []rune(q)
		for _, raw := range p.list(person) {
			key := str(raw.(object)["id"])
			view, err := p.detail(r.Context(), str(person["id"]), key, true)
			if err != nil {
				continue
			}
			for _, item := range append(objects(view["messages"]), objects(view["tasks"])...) {
				var parts []string
				for _, field := range []string{"title", "criteria", "evidence", "text"} {
					if text := str(item[field]); text != "" {
						parts = append(parts, text)
					}
				}
				text := []rune(strings.Join(parts, " "))
				lower := make([]rune, len(text))
				for i, c := range text {
					lower[i] = unicode.ToLower(c)
				}
				at := indexRunes(lower, needle)
				if at >= 0 && len(results) < 100 {
					results = append(results, object{"resource": key, "text": string(text[max(0, at-80):min(len(text), at+220)])})
				}
			}
		}
	}
	out := []any{}
	for _, row := range results {
		if _, _, err := p.rights(str(person["id"]), str(row["resource"]), "view"); err == nil {
			out = append(out, row)
		}
	}
	shareJSON(w, 200, out)
	return nil
}

func indexRunes(text, needle []rune) int {
	for i := 0; i+len(needle) <= len(text); i++ {
		if slices.Equal(text[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

// --- the events stream -------------------------------------------------------------------

type shareStream struct{ wake chan struct{} }

// subscribe streams a person's visible resources: an invalidation when they change
// (and every third tick), and revoked when the person may no longer sign in.
func (p *people) subscribe(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	stream := &shareStream{wake: make(chan struct{}, 1)}
	p.mu.Lock()
	p.streams[stream] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.streams, stream)
		p.mu.Unlock()
	}()
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()
	previous, keep := "", 0
	for {
		person, err := p.user(r)
		if err != nil {
			_, _ = io.WriteString(w, "event: revoked\ndata: {}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		resources := p.list(person)
		value := jsStringify(resources)
		keep++
		if value != previous || keep >= 3 {
			previous, keep = value, 0
			if _, err := io.WriteString(w, "event: refresh\ndata: "+jsStringify(object{"resources": resources})+"\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-p.r.ctx.Done():
			return
		case <-ticker.C:
		case <-stream.wake:
		}
	}
}

// notify wakes every open stream now.
func (p *people) notify() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for stream := range p.streams {
		select {
		case stream.wake <- struct{}{}:
		default:
		}
	}
}

var _ = strconv.Itoa
