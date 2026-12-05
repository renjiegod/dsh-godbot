package relayaccount

import (
	"crypto/ed25519"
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
