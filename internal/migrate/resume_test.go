package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

var fixtureVersions = []string{"v0.1.0", "v0.2.70", "v0.2.71"}

const bridgeFixtureVersion = "v0.3.0-bridge"

func resumeFixtures() []string {
	if os.Getenv("GODBOT_TEST_BRIDGE_DSH_HOME") == "" {
		return fixtureVersions
	}
	return append(append([]string{}, fixtureVersions...), bridgeFixtureVersion)
}

func resumeFixtureSource(t *testing.T, version string) Source {
	t.Helper()
	if version == bridgeFixtureVersion {
		return Source{DshHome: os.Getenv("GODBOT_TEST_BRIDGE_DSH_HOME"),
			ShareHome: os.Getenv("GODBOT_TEST_BRIDGE_SHARE_HOME"), Profile: "web"}
	}
	src, _ := fixture(t, version)
	return src
}

// Release condition 3: for every fixture generation, an import stopped before any
// step, or partway through the sessions, resumes to exactly what one uninterrupted
// import writes, and verifies with no blocking finding.
func TestEveryInterruptionResumesIdentically(t *testing.T) {
	for _, version := range resumeFixtures() {
		t.Run(version, func(t *testing.T) {
			src := resumeFixtureSource(t, version)
			dir := t.TempDir()
			migration := filepath.Join(dir, "migration")
			if _, err := Snapshot(src, migration); err != nil {
				t.Fatal(err)
			}
			// One straight import, recording every point where the import can stop.
			var points []string
			vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
			straight := filepath.Join(dir, "straight")
			if _, err := Import(context.Background(), migration, straight, Options{Vault: vault, Interrupt: func(step string, n int) bool {
				points = append(points, fmt.Sprintf("%s#%d", step, n))
				return false
			}}); err != nil {
				t.Fatal(err)
			}
			want := logicalDump(t, straight)
			sessions := 0
			for _, p := range points {
				if len(p) > 8 && p[:8] == "session#" {
					sessions++
				}
			}
			if sessions < 2 {
				t.Fatalf("the fixture should import several sessions: %v", points)
			}
			for i, point := range points {
				t.Run(point, func(t *testing.T) {
					home := filepath.Join(dir, fmt.Sprintf("home-%d", i))
					seen := 0
					_, err := Import(context.Background(), migration, home, Options{Vault: vault, Interrupt: func(step string, n int) bool {
						seen++
						return seen == i+1
					}})
					if !errors.Is(err, ErrInterrupted) {
						t.Fatalf("expected an interruption at %s, got %v", point, err)
					}
					if v, _ := Verify(context.Background(), migration, home, vault, 1); len(v.Blocking) == 0 {
						t.Fatal("an interrupted import must not verify")
					}
					if _, err := Import(context.Background(), migration, home, Options{Vault: vault}); err != nil {
						t.Fatalf("resume after %s: %v", point, err)
					}
					if got := logicalDump(t, home); got != want {
						t.Fatalf("resuming after %s gave a different home", point)
					}
					if v, err := Verify(context.Background(), migration, home, vault, 1); err != nil || len(v.Blocking) != 0 || version == bridgeFixtureVersion && v.Checks["bridgeReadings"] == 0 {
						t.Fatalf("resumed import after %s: %v %v", point, err, v.Blocking)
					}
				})
			}
			t.Logf("verified-interruption-points=%d", len(points))
		})
	}
}

// Two snapshots of one source import to the same content, and importing again over
// a finished home changes nothing, for every fixture generation.
func TestRepeatedImportIsIdenticalForEachVersion(t *testing.T) {
	for _, version := range resumeFixtures() {
		t.Run(version, func(t *testing.T) {
			src := resumeFixtureSource(t, version)
			_, homeA, _, _ := run(t, src)
			dir, homeB, vault, _ := run(t, src)
			first := logicalDump(t, homeA)
			if logicalDump(t, homeB) != first {
				t.Fatal("two imports of the same source differ")
			}
			report, err := Import(context.Background(), filepath.Join(dir, "migration"), homeB, Options{Vault: vault})
			if err != nil {
				t.Fatal(err)
			}
			if report.SessionsImported != 0 || logicalDump(t, homeB) != first {
				t.Fatalf("a repeated import changed the home: %+v", report)
			}
			if v, err := Verify(context.Background(), filepath.Join(dir, "migration"), homeB, vault, 7); err != nil || len(v.Blocking) != 0 || version == bridgeFixtureVersion && v.Checks["bridgeReadings"] == 0 {
				t.Fatalf("verify after a repeated import: %v %v", err, v.Blocking)
			}
		})
	}
}
