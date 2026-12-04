package cli

import (
	"errors"

	"github.com/renjiegod/godbot/internal/llm"
)

const codeACPPreparationFailed = "ACP_PREPARATION_FAILED"

// ACPPreparationFailed reports that the candidate failed before the dispatch
// hook was entered. Acceptance remains unknown for every other failure.
func ACPPreparationFailed(err error) bool {
	var failure *llm.Failure
	return errors.As(err, &failure) && failure.Code == codeACPPreparationFailed
}

func acpPreparationFailure(err error, signIn string) error {
	failure := *Classify(err, signIn)
	failure.Code = codeACPPreparationFailed
	return &failure
}

type acpTeamServer struct {
	key    string
	server *TeamServer
}

func (x *Executor) serverForBinding(sessionID string, b Binding) (*TeamServer, error) {
	x.mu.Lock()
	prior := x.acpServers[sessionID]
	if !b.StrictACP {
		delete(x.acpServers, sessionID)
		x.mu.Unlock()
		if prior.server != nil {
			prior.server.Close()
		}
		return x.server(sessionID)
	}
	if x.closed {
		x.mu.Unlock()
		return nil, errServerClosed
	}
	if prior.server != nil && prior.key == b.ACPProfileKey {
		x.mu.Unlock()
		return prior.server, nil
	}
	server, err := x.startTeamServer(sessionID, b.ACPProfileKey)
	if err == nil {
		x.acpServers[sessionID] = acpTeamServer{key: b.ACPProfileKey, server: server}
	}
	x.mu.Unlock()
	if err == nil && prior.server != nil {
		prior.server.Close()
	}
	return server, err
}

func (x *Executor) revokeACPServer(sessionID string, server *TeamServer) {
	x.mu.Lock()
	if live := x.acpServers[sessionID]; live.server == server {
		delete(x.acpServers, sessionID)
	}
	x.mu.Unlock()
	server.Close()
}

func (lt *liveTurn) acceptsTool(acpKey string) bool {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return !lt.ended && !lt.acpEnding && lt.acpKey == acpKey && (acpKey == "" || lt.acpArmed)
}

// EndACPTurn withdraws the ended Godbot turn's tool access immediately and
// cancels its native attempt asynchronously. It may be called under the turns lock.
func (x *Executor) EndACPTurn(sessionID string, turn int64, cause error) {
	x.mu.Lock()
	lt := x.turns[sessionID]
	x.mu.Unlock()
	if lt == nil || lt.acpKey == "" || lt.turn != turn {
		return
	}
	lt.mu.Lock()
	if lt.ended || lt.acpEnding {
		lt.mu.Unlock()
		return
	}
	lt.acpEnding = true
	lt.mu.Unlock()
	go x.abandonTurn(lt, cause)
}
