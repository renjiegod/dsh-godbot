package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestHostWarningsReachDiagnostics(t *testing.T) {
	var processLog bytes.Buffer
	diagnostics := team.OpenDiagnostics("")
	logger := slog.New(diagnosticsHandler{
		Handler:     slog.NewTextHandler(&processLog, nil),
		diagnostics: diagnostics,
	}).With("code", "fixture")
	logger.Info("Host started")
	logger.Warn("Browser unavailable", "attempt", 1)
	logger.Error("Request failed")

	for _, message := range []string{"Host started", "Browser unavailable", "Request failed"} {
		if !strings.Contains(processLog.String(), message) {
			t.Errorf("process log missing %q", message)
		}
	}
	export := diagnostics.LogText()
	if len(diagnostics.Entries()) != 2 ||
		!strings.Contains(export, "WARN host [fixture] Browser unavailable: attempt=1") ||
		!strings.Contains(export, "ERROR host [fixture] Request failed") {
		t.Errorf("unexpected diagnostics export: %q", export)
	}
}
