package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/turns"
)

// Ask runs a text-only auxiliary request on the session's local CLI route. Its
// temporary directory, read-only preset and lack of a team server keep it
// separate from the user's turn and native session.
func (x *Executor) Ask(ctx context.Context, sessionID, system, prompt string) (string, error) {
	binding, ok := x.cfg.Bind(ctx, sessionID)
	if !ok {
		return "", coded(CodeMissing, "this conversation does not run on a local agent")
	}
	def, ok := Lookup(binding.Route, x.cfg.Runner.Custom)
	if !ok {
		return "", coded(CodeMissing, "the local agent route is unavailable")
	}
	cwd, err := os.MkdirTemp("", "godbot-aux-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(cwd)
	launch := Launch{}
	if x.cfg.Runner.LaunchFor != nil {
		launch = x.cfg.Runner.LaunchFor(binding.Route, binding.Account)
	}
	if launch.Account == nil {
		launch.Account = binding.Account
	}
	if def.Kind == KindACP && system != "" {
		prompt = system + "\n\n" + prompt
		system = ""
	}
	opts := OpenOptions{Cwd: cwd, Preset: ReadOnly, Model: binding.Model, Instructions: system, Ephemeral: true}
	events := newQueue[Event]()
	side, err := Open(ctx, def, launch, opts, events.push)
	if err != nil {
		return "", err
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = side.Close(closing)
	}()
	turn := x.cfg.NewID()
	if err := side.Start(ctx, turn, []Input{TextInput(prompt)}, ""); err != nil {
		return "", err
	}
	var answer strings.Builder
	const maxAnswerBytes = 64 * 1024
	for {
		event, ok := events.next(ctx)
		if !ok {
			return "", context.Cause(ctx)
		}
		switch event.Type {
		case EventText:
			if answer.Len()+len(event.Text) > maxAnswerBytes {
				return "", errors.New("the local agent's auxiliary answer exceeded the size limit")
			}
			answer.WriteString(event.Text)
		case EventRequest:
			if event.Request != nil {
				_ = side.Respond(ctx, event.Request.ID, Answer{Cancel: true})
			}
		case EventDone:
			if event.End != nil && event.End.Kind == turns.EndCompleted {
				return answer.String(), nil
			}
			if event.End != nil && event.End.Error != nil {
				return "", event.End.Error
			}
			return "", errors.New("the local agent did not complete the auxiliary request")
		case EventDisconnected:
			return "", errors.New("the local agent disconnected during the auxiliary request")
		}
	}
}
