package host

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
)

func TestSharedOIDCSecureCallback(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const signingID = "fixture-key"
	keySet := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: signingID, Algorithm: string(jose.ES256), Use: "sig"}}}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", signingID))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 2, 0, 0, 0, 0, time.UTC)
	clock := now
	const clientID = "isolated-share-client"
	var requests atomic.Int64
	var issued struct {
		sync.Mutex
		nonce, challenge string
	}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		issuer := "https://" + req.Host
		switch req.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
				"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"ES256"}})
		case "/keys":
			_ = json.NewEncoder(w).Encode(keySet)
		case "/token":
			requests.Add(1)
			issued.Lock()
			challenge, nonce := issued.challenge, issued.nonce
			issued.Unlock()
			id, secret, basic := req.BasicAuth()
			if err := req.ParseForm(); err != nil || !basic || id != clientID || secret != "isolated-client-secret" ||
				req.Form.Get("redirect_uri") != "https://share.example.test/share/oidc/callback" ||
				oauth2.S256ChallengeFromVerifier(req.Form.Get("code_verifier")) != challenge {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			claims := jwt.Claims{Issuer: issuer, Subject: "fixture-employee", Audience: jwt.Audience{clientID},
				Expiry: jwt.NewNumericDate(now.Add(time.Hour)), IssuedAt: jwt.NewNumericDate(now)}
			private := map[string]any{"nonce": nonce, "email": " Research@Example.Test ", "email_verified": true}
			switch req.Form.Get("code") {
			case "wrong-nonce":
				private["nonce"] = "not-the-browser-nonce"
			case "wrong-audience":
				claims.Audience = jwt.Audience{"some-other-client"}
			case "wrong-issuer":
				claims.Issuer = "https://different-issuer.example.test"
			case "unknown-party":
				claims.Audience = append(claims.Audience, "some-other-client")
				private["azp"] = "some-other-client"
			case "unverified":
				private["email_verified"] = false
			}
			signed, err := jwt.Signed(signer).Claims(claims).Claims(private).Serialize()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "isolated-access", "token_type": "Bearer", "id_token": signed})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer idp.Close()
	issuer := idp.URL
	config := shareConfig{PublicURL: "https://share.example.test"}
	config.OIDC.Issuer, config.OIDC.ClientID, config.OIDC.ClientSecretEnv = issuer, clientID, "FIXTURE_CLIENT_SECRET"
	provider := newSharedOIDC(config, func(key string) (string, bool) {
		return "isolated-client-secret", key == "FIXTURE_CLIENT_SECRET"
	}, func() time.Time { return clock })
	provider.http.Transport = idp.Client().Transport
	start := func(t *testing.T) (string, *http.Cookie) {
		t.Helper()
		resp := httptest.NewRecorder()
		if err := provider.begin(resp, httptest.NewRequest(http.MethodGet, "https://share.example.test/share/oidc/start", nil)); err != nil {
			t.Fatal(err)
		}
		redir, err := url.Parse(resp.Header().Get("Location"))
		cookies := resp.Result().Cookies()
		if err != nil || resp.Code != http.StatusSeeOther || !strings.HasPrefix(redir.String(), issuer+"/authorize?") ||
			resp.Header().Get("Cache-Control") != "no-store" || len(cookies) != 1 {
			t.Fatalf("begin status %d: %v", resp.Code, err)
		}
		cookie, query := cookies[0], redir.Query()
		if !cookie.Secure || !cookie.HttpOnly || cookie.Path != sharedOIDCPath || cookie.SameSite != http.SameSiteLaxMode ||
			query.Get("code_challenge_method") != "S256" || query.Get("nonce") == "" || query.Get("scope") != "openid email profile" {
			t.Fatal("browser binding, scope or PKCE missing")
		}
		issued.Lock()
		issued.nonce, issued.challenge = query.Get("nonce"), query.Get("code_challenge")
		issued.Unlock()
		return query.Get("state"), cookie
	}
	answer := func(state, code string, cookie *http.Cookie) (sharedIdentity, error) {
		query := url.Values{"state": {state}, "code": {code}, "iss": {issuer}}
		request := httptest.NewRequest(http.MethodGet, "https://share.example.test/share/oidc/callback?"+query.Encode(), nil)
		request.AddCookie(cookie)
		return provider.identity(request)
	}
	if err := provider.begin(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://unknown.example.test/share/oidc/start", nil)); err == nil {
		t.Fatal("started on an unrelated Host")
	}
	state, cookie := start(t)
	wrongCookie := *cookie
	wrongCookie.Value = "unchanged-by-the-server"
	if _, err := answer(state, "valid", &wrongCookie); err == nil || requests.Load() != 0 {
		t.Fatal("a different browser reached the token endpoint")
	}
	identity, err := answer(state, "valid", cookie)
	if err != nil || identity.email != "research@example.test" ||
		identity.subject != digestHex([]byte(jsStringify([]any{issuer, "fixture-employee"}))) {
		t.Fatalf("verified identity: %+v, %v", identity, err)
	}
	if _, err := answer(state, "valid", cookie); err == nil || requests.Load() != 1 {
		t.Fatal("the callback was accepted twice")
	}
	for _, code := range []string{"wrong-nonce", "wrong-audience", "wrong-issuer", "unknown-party", "unverified"} {
		t.Run(code, func(t *testing.T) {
			state, cookie := start(t)
			if _, err := answer(state, code, cookie); err == nil {
				t.Fatalf("accepted %s callback", code)
			}
		})
	}
	state, cookie = start(t)
	exchanged := requests.Load()
	clock = now.Add(sharedOIDCLifetime + time.Second)
	if _, err := answer(state, "valid", cookie); err == nil || requests.Load() != exchanged {
		t.Fatal("an expired state reached the token endpoint")
	}
}
