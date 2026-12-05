package relayaccount

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestAccountDerivationMatchesAndroid(t *testing.T) {
	server, err := ServerURL("wss://RELAY.example.test:443")
	if err != nil || server != "wss://relay.example.test/v1/link" {
		t.Fatalf("canonical relay = %q, %v", server, err)
	}
	proof, signer, err := derive(server, "dev.fixture", "example-test-password")
	if err != nil {
		t.Fatal(err)
	}
	key := wireEncoding.EncodeToString(signer.Public().(ed25519.PublicKey))
	if proof != "LcX8C_XEcmigopqwvZrn5YVRYIHy-0RqqOI8tH_sVdw" || key != "qQN8rl_cLk-RL99BXGCrOTOmbI81LCKE0ow7vdekSFM" {
		t.Fatal("the Go KDF differs from the shared TypeScript client")
	}
	other, _, err := derive("wss://other.example.test/v1/link", "dev.fixture", "example-test-password")
	if err != nil || other == proof {
		t.Fatal("a login proof can be replayed across relay origins")
	}
}

func TestDeviceProofBindsScopeAndIdentity(t *testing.T) {
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := newCredentials()
	if err != nil {
		t.Fatal(err)
	}
	session := Session{AccountID: "10000000-0000-4000-8000-000000000000", AccountKey: wireEncoding.EncodeToString(public)}
	device := "20000000-0000-4000-8000-000000000000"
	link := Link{DeviceID: credentials.DeviceID, IdentityKey: credentials.PublicKey, Role: "client", Kind: WorkbenchClient}
	link.Signature = wireEncoding.EncodeToString(ed25519.Sign(signer, linkMessage(session.AccountID, device, link)))
	if !session.VerifyLink(device, link) {
		t.Fatal("valid device proof rejected")
	}
	link.Kind = ComputerClient
	if session.VerifyLink(device, link) {
		t.Fatal("a workbench proof authorized computer control")
	}
	link.Kind = WorkbenchClient
	if session.VerifyLink("30000000-0000-4000-8000-000000000000", link) {
		t.Fatal("a proof enrolled on a different device")
	}
}

func TestCompanionCredentialsStaySeparate(t *testing.T) {
	local := t.TempDir()
	session := Session{
		Server: "wss://relay.example.test/v1/link", AccountID: "10000000-0000-4000-8000-000000000000",
		DeviceID: "20000000-0000-4000-8000-000000000000", Username: "fixture",
		AccountKey: wireEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize)), Token: "00000000000000000000000000000000",
		Links: map[string]Credentials{TeamHost: {}, WorkbenchClient: {}, ComputerHost: {}, ComputerClient: {}},
	}
	if err := save(local, fileName, session); err != nil {
		t.Fatal(err)
	}
	if err := SaveCompanion(local, session); err != nil {
		t.Fatal(err)
	}
	companion, err := LoadCompanion(local)
	if err != nil || len(companion.Links) != 1 {
		t.Fatalf("Computer Host was given more than its own credentials: %v", err)
	}
	manager, err := New(local)
	if err != nil || len(manager.Session().Links) != 4 {
		t.Fatalf("the main host's credentials were overwritten: %v", err)
	}
}

func TestRenameUpdatesAccountDiscovery(t *testing.T) {
	const accountID = "10000000-0000-4000-8000-000000000000"
	const deviceID = "20000000-0000-4000-8000-000000000000"
	const localID = "30000000-0000-4000-8000-000000000000"
	const token = "account-test-token"
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := newCredentials()
	if err != nil {
		t.Fatal(err)
	}
	link := Link{DeviceID: credentials.DeviceID, IdentityKey: credentials.PublicKey, Kind: TeamHost, Role: "host", Online: true}
	link.Signature = wireEncoding.EncodeToString(ed25519.Sign(signer, linkMessage(accountID, deviceID, link)))
	device := Device{ID: deviceID, Name: "Original", Links: []Link{link}, LastSeen: 5}
	var mu sync.Mutex
	patches := 0
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("request is missing the account bearer token")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/account/devices/"+deviceID:
			var body map[string]string
			if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 {
				t.Error("rename request must contain only a JSON name")
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			device.Name = body["name"]
			patches++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/account/devices":
			if err := json.NewEncoder(w).Encode(map[string][]Device{"devices": {device}}); err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer relay.Close()
	manager := Manager{session: Session{AccountID: accountID, AccountKey: wireEncoding.EncodeToString(public), DeviceID: localID,
		Token: token, Server: "ws" + strings.TrimPrefix(relay.URL, "http") + "/v1/link"}}
	ctx := t.Context()
	before, err := manager.Session().Targets(ctx, TeamHost)
	if err != nil || len(before) != 1 || before[0].Name != "Original" {
		t.Fatalf("original workbench targets = %+v, %v", before, err)
	}
	for _, invalid := range []string{"   ", strings.Repeat("界", 43), "two\nlines", "invalid\xff"} {
		if err := manager.Rename(ctx, deviceID, invalid); err == nil {
			t.Fatal("invalid device name was accepted")
		}
	}
	const newName = "客厅 Mac"
	if err := manager.Rename(ctx, deviceID, "  "+newName+"  "); err != nil {
		t.Fatal(err)
	}
	session := manager.Session()
	if session.Token != token || session.DeviceID != localID {
		t.Fatal("renaming another device changed the signed-in session")
	}
	after, err := session.Targets(ctx, TeamHost)
	if err != nil || len(after) != 1 || after[0].Name != newName || after[0].Link != before[0].Link {
		t.Fatalf("renamed workbench targets = %+v, %v", after, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if patches != 1 {
		t.Fatalf("rename requests received = %d, want 1", patches)
	}
}
