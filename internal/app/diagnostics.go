package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/renjiegod/godbot/internal/team"
)

// diagnosticsHandler keeps every warning and error the host logs as a diagnostics
// entry too (cleaned there), so the report shows what actually went wrong in this
// run. Records still reach the process log unchanged.
type diagnosticsHandler struct {
	slog.Handler
	diagnostics *team.Diagnostics
	attrs       []slog.Attr
}

func (h diagnosticsHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		var parts []string
		code := ""
		add := func(a slog.Attr) bool {
			if a.Key == "code" {
				code = a.Value.String()
				return true
			}
			parts = append(parts, fmt.Sprintf("%s=%s", a.Key, a.Value.String()))
			return true
		}
		for _, a := range h.attrs {
			add(a)
		}
		record.Attrs(add)
		text := record.Message
		if len(parts) > 0 {
			text += ": " + strings.Join(parts, " ")
		}
		level := "warn"
		if record.Level >= slog.LevelError {
			level = "error"
		}
		h.diagnostics.Note(text, map[string]any{"level": level, "source": "host", "code": code})
	}
	return h.Handler.Handle(ctx, record)
}

func (h diagnosticsHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return diagnosticsHandler{Handler: h.Handler.WithAttrs(attrs), diagnostics: h.diagnostics, attrs: append(append([]slog.Attr{}, h.attrs...), attrs...)}
}

func (h diagnosticsHandler) WithGroup(name string) slog.Handler {
	return diagnosticsHandler{Handler: h.Handler.WithGroup(name), diagnostics: h.diagnostics, attrs: h.attrs}
}
