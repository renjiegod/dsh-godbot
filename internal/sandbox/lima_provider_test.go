package sandbox

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func checkManagedProviderProbes(t *testing.T, scope LimaScope, account Account, db *sql.DB) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(signer)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	knownHosts := filepath.Join(scope.ProfileHome, "fixture-known-hosts")
	if err := os.WriteFile(knownHosts, fmt.Appendf(nil, "[127.0.0.1]:%d %s", port, ssh.MarshalAuthorizedKey(signer.PublicKey())), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Appendf(nil, "Host lima-%s\n HostName 127.0.0.1\n Port %d\n User fixture\n UserKnownHostsFile %s\n StrictHostKeyChecking yes\n PubkeyAuthentication no\n PasswordAuthentication no\n LogLevel ERROR\n", account.ID, port, knownHosts)
	if err := os.WriteFile(account.SSH[2], raw, 0o600); err != nil {
		t.Fatal(err)
	}

	activeUsage := make(chan chan struct{}, 1)
	count := func() (int, error) {
		var n int
		err := db.QueryRow("SELECT count(*) FROM leases WHERE id = ? AND pid = ?", account.ID, os.Getpid()).Scan(&n)
		return n, err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveLimaProviderProbe(conn, server, func(command string) (string, uint32) {
				leases, err := count()
				if err != nil || leases != 1 || !strings.Contains(command, `"program":"/usr/bin/true"`) {
					return "without the declared program and a committed lease", 10
				}
				switch {
				case strings.Contains(command, "'identity' '") && strings.Contains(command, "'codex' "):
					return `{"status":"signed-in","email":"fixture@example.test","unprojected":"private"}`, 0
				case strings.Contains(command, "'usage' '") && strings.Contains(command, "'codex' "):
					continueProbe := make(chan struct{})
					activeUsage <- continueProbe
					select {
					case <-continueProbe:
						return `{"status":"ok","fixture":true}`, 0
					case <-t.Context().Done():
						return "", 11
					case <-time.After(10 * time.Second):
						return "", 11
					}
				default:
					return "unexpected command", 12
				}
			})
		}
	}()

	expected := Identity{Status: "signed-in", Email: "fixture@example.test"}
	if identity := account.CheckIdentity(t.Context(), "codex", scope); identity != expected {
		t.Fatalf("managed session did not return its pinned identity: %+v", identity)
	}
	if leases, err := count(); err != nil || leases != 0 {
		t.Fatalf("identity probe did not release its usage lease: %d %v", leases, err)
	}
	type quotaResult struct {
		raw string
		err error
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	quota := make(chan quotaResult, 1)
	go func() {
		raw, err := account.CheckUsage(ctx, "codex", scope)
		quota <- quotaResult{string(raw), err}
	}()
	var firstProbe chan struct{}
	select {
	case firstProbe = <-activeUsage:
	case noUsage := <-quota:
		t.Fatalf("quota probe did not launch: %v", noUsage.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for quota probe")
	}
	if leases, err := count(); err != nil || leases != 1 {
		t.Fatalf("active quota did not hold a usage lease: %d %v", leases, err)
	}
	cancel()
	if canceled := <-quota; canceled.err == nil {
		t.Fatal("canceled quota probe was reported as successful")
	}
	close(firstProbe)
	if leases, err := count(); err != nil || leases != 0 {
		t.Fatalf("canceled quota probe did not release its usage lease: %d %v", leases, err)
	}

	go func() {
		raw, err := account.CheckUsage(t.Context(), "codex", scope)
		quota <- quotaResult{string(raw), err}
	}()
	select {
	case continueProbe := <-activeUsage:
		close(continueProbe)
	case noUsage := <-quota:
		t.Fatalf("quota retry did not launch: %v", noUsage.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for quota retry")
	}
	if settled := <-quota; settled.err != nil || settled.raw != `{"status":"ok","fixture":true}` {
		t.Fatalf("quota retry did not return the expected probe data: %v", settled.err)
	}
	if leases, err := count(); err != nil || leases != 0 {
		t.Fatalf("quota retry did not release its usage lease: %d %v", leases, err)
	}
}

func serveLimaProviderProbe(conn net.Conn, server *ssh.ServerConfig, handle func(string) (string, uint32)) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	session, channels, requests, err := ssh.NewServerConn(conn, server)
	if err != nil {
		return
	}
	defer session.Close()
	go ssh.DiscardRequests(requests)
	for incoming := range channels {
		if incoming.ChannelType() != "session" {
			_ = incoming.Reject(ssh.UnknownChannelType, "expected a session")
			continue
		}
		channel, commands, err := incoming.Accept()
		if err != nil {
			return
		}
		for request := range commands {
			var requestBody struct{ Command string }
			if request.Type != "exec" || ssh.Unmarshal(request.Payload, &requestBody) != nil {
				_ = request.Reply(false, nil)
				continue
			}
			_ = request.Reply(true, nil)
			output, exit := handle(requestBody.Command)
			_, _ = channel.Write([]byte(output))
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Exit uint32 }{exit}))
			_ = channel.Close()
			return
		}
		_ = channel.Close()
	}
}
