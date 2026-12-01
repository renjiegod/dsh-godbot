// Ported from src/drivers/external/claude-turns.js. See THIRD_PARTY_NOTICES.

package cli

import "slices"

// claudeTurns tells which prompt a Claude Code turn answers.
//
// Claude Code also runs turns nobody sent it. A background task that ends or a
// Monitor event wakes the model, and a resumed process first reports the tasks its
// predecessor left running. Each such turn streams its own output and ends with a
// `result` of its own (with an `origin`), sometimes while a prompt waits behind
// it. Read as an answer, that result closes the prompt early and the real reply
// lands on the next one. Every user message written to the CLI carries a uuid the
// CLI reports back (command_lifecycle queued/started/completed, a replayed message,
// the messages a request is made for), so a turn answers a prompt only once one of
// the prompt's messages has started in it. A CLI that reports none of this is read
// as before: a `result` answers whatever was written since the previous one.
type claudeTurns struct {
	order    []string                  // written and not yet answered, in write order
	messages map[string]*claudeMessage // by uuid
	reported bool                      // the CLI says what it does with each message
	current  string                    // the prompt the CLI's current turn answers
	latest   string                    // the latest prompt; a steer joins it while it waits
}

type claudeMessage struct {
	turn    string
	started bool
}

// claudeFinal are the states after which a written message no longer waits in the
// CLI's queue.
var claudeFinal = map[string]bool{"completed": true, "cancelled": true, "canceled": true, "failed": true,
	"dropped": true, "discarded": true, "aborted": true, "rejected": true}

func newClaudeTurns() *claudeTurns { return &claudeTurns{messages: map[string]*claudeMessage{}} }

// write records a user message written to the CLI and returns the prompt it
// belongs to: its own uuid, or for a steer, the prompt it joins.
func (t *claudeTurns) write(uuid string, steer bool) string {
	turn := uuid
	if steer && t.latest != "" && t.waits(t.latest) {
		turn = t.latest
	}
	t.latest = turn
	t.messages[uuid] = &claudeMessage{turn: turn}
	t.order = append(t.order, uuid)
	return turn
}

func (t *claudeTurns) remove(uuid string) {
	delete(t.messages, uuid)
	if i := slices.Index(t.order, uuid); i >= 0 {
		t.order = slices.Delete(t.order, i, i+1)
	}
}

func (t *claudeTurns) waits(turn string) bool {
	for _, message := range t.messages {
		if message.turn == turn {
			return true
		}
	}
	return false
}

// busy: the latest prompt is still unanswered, so a steer can join it. A stopped
// prompt whose turn has not ended yet does not count.
func (t *claudeTurns) busy() bool { return t.latest != "" && t.waits(t.latest) }

func (t *claudeTurns) start(uuid string) {
	message := t.messages[uuid]
	if message == nil {
		return
	}
	t.reported = true
	message.started = true
	t.current = message.turn
}

// observe reads what the CLI reports about the messages it got. It returns a
// prompt with nothing left to wait for that no result will close (its last
// message left the queue without running), or "".
func (t *claudeTurns) observe(line *claudeLine) string {
	switch {
	case line.Type == "command_lifecycle":
		message := t.messages[line.CommandUUID]
		if message == nil {
			return ""
		}
		t.reported = true
		if line.State == "started" {
			t.start(line.CommandUUID)
		} else if claudeFinal[line.State] {
			t.remove(line.CommandUUID)
			// A message that ran, or one folded into the running turn, is answered by
			// that turn's result.
			if !message.started && t.current != message.turn && !t.waits(message.turn) {
				return message.turn
			}
		}
	case line.Type == "user" && line.IsReplay:
		t.start(line.UUID)
	case line.Type == "system" && line.Subtype == "status" && line.UserMessageUUIDs != nil:
		for _, uuid := range line.UserMessageUUIDs {
			t.start(uuid)
		}
	}
	return ""
}

// settle reads a `result`. It reports false for a turn nobody sent; otherwise the
// prompt it answers and the prompts that have nothing left to wait for, the one it
// answered last. A steer the CLI queued behind the turn keeps its prompt open
// until its own turn ends.
func (t *claudeTurns) settle(hasOrigin bool) (string, []string, bool) {
	turn := t.current
	t.current = ""
	if turn == "" {
		if len(t.messages) == 0 || (t.reported && hasOrigin) {
			return "", nil, false
		}
		// Nothing said which message ran: the result answers all of them.
		turn = t.latest
		for _, message := range t.messages {
			message.started = true
		}
	}
	answered := []string{turn}
	for _, uuid := range slices.Clone(t.order) {
		message := t.messages[uuid]
		if !message.started {
			continue
		}
		t.remove(uuid)
		if !slices.Contains(answered, message.turn) {
			answered = append(answered, message.turn)
		}
	}
	var finished []string
	for _, id := range answered[1:] {
		if !t.waits(id) {
			finished = append(finished, id)
		}
	}
	if !t.waits(turn) {
		finished = append(finished, turn)
	}
	return turn, finished, true
}

// owner is the prompt output belongs to now; "" while the CLI runs a turn of its
// own.
func (t *claudeTurns) owner() string {
	if t.current != "" {
		return t.current
	}
	if t.reported || len(t.messages) == 0 {
		return ""
	}
	return t.latest
}
