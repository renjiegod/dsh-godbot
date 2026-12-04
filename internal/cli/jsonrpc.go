// Ported from src/drivers/external/jsonrpc.js, which adapts DS Bot's local agent
// JSON-RPC peer (Apache-2.0). See THIRD_PARTY_NOTICES.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// RPCError is a JSON-RPC error response.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return e.Message }

// errMethodNotFound refuses a request this client does not serve.
func errMethodNotFound(method string) *RPCError {
	return &RPCError{Code: -32601, Message: "method not found: " + method}
}

// deliveryUnknown marks a failure after which nobody knows whether the CLI took
// the request: the connection closed or the answer timed out.
type deliveryUnknown struct{ err error }

func (e deliveryUnknown) Error() string { return e.err.Error() }
func (e deliveryUnknown) Unwrap() error { return e.err }

// DeliveryUnknown reports whether err leaves it open whether the CLI received what
// was sent.
func DeliveryUnknown(err error) bool {
	var unknown deliveryUnknown
	return errors.As(err, &unknown)
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

// peer is newline-delimited JSON-RPC over a CLI's stdio: requests we send, the
// answers, and the requests and notifications the CLI sends us.
type peer struct {
	write func([]byte) error

	mu      sync.Mutex
	next    int64
	pending map[string]chan rpcResult
	closed  error

	// onRequest receives a request from the CLI in the reader goroutine, in wire
	// order, and answers it through respond, at once or later: an approval waits
	// on a person.
	onRequest func(method string, params json.RawMessage, respond func(result any, err error))
	// onNotify runs in the reader goroutine, in wire order.
	onNotify func(method string, params json.RawMessage)
}

func newPeer(write func([]byte) error) *peer {
	return &peer{write: write, pending: map[string]chan rpcResult{}}
}

type wireMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
}

func (p *peer) handleLine(line []byte) {
	var msg wireMessage
	if json.Unmarshal(line, &msg) != nil {
		return
	}
	hasID := len(msg.ID) > 0 && !bytes.Equal(msg.ID, []byte("null"))
	if hasID && msg.Method == "" && (msg.Result != nil || msg.Error != nil) {
		key := string(msg.ID)
		p.mu.Lock()
		ch := p.pending[key]
		delete(p.pending, key)
		p.mu.Unlock()
		if ch == nil {
			return
		}
		if msg.Error != nil {
			ch <- rpcResult{err: msg.Error}
		} else {
			ch <- rpcResult{result: msg.Result}
		}
		return
	}
	if msg.Method == "" {
		return
	}
	if hasID {
		id := msg.ID
		var once sync.Once
		respond := func(result any, err error) {
			once.Do(func() {
				reply := map[string]any{"jsonrpc": "2.0", "id": id}
				if err != nil {
					var rpcErr *RPCError
					if !errors.As(err, &rpcErr) {
						rpcErr = &RPCError{Code: -32603, Message: err.Error()}
					}
					reply["error"] = rpcErr
				} else {
					if result == nil {
						result = struct{}{}
					}
					reply["result"] = result
				}
				if raw, err := json.Marshal(reply); err == nil {
					_ = p.write(raw)
				}
			})
		}
		if p.onRequest == nil {
			respond(nil, errMethodNotFound(msg.Method))
			return
		}
		p.onRequest(msg.Method, msg.Params, respond)
		return
	}
	if p.onNotify != nil {
		p.onNotify(msg.Method, msg.Params)
	}
}

// request sends a request and waits for its answer. A zero timeout waits as long
// as ctx allows.
func (p *peer) request(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	wait, err := p.send(method, params)
	if err != nil {
		return nil, err
	}
	return wait(ctx, timeout)
}

// send writes a request now and returns how to wait for its answer: what is
// written after it reaches the CLI after it.
func (p *peer) send(method string, params any) (func(context.Context, time.Duration) (json.RawMessage, error), error) {
	p.mu.Lock()
	if p.closed != nil {
		err := p.closed
		p.mu.Unlock()
		return nil, deliveryUnknown{err}
	}
	p.next++
	number := p.next
	id := strconv.FormatInt(number, 10)
	ch := make(chan rpcResult, 1)
	p.pending[id] = ch
	p.mu.Unlock()
	message := map[string]any{"jsonrpc": "2.0", "id": number, "method": method}
	if params != nil {
		message["params"] = params
	}
	raw, err := json.Marshal(message)
	if err == nil {
		err = p.write(raw)
	}
	if err != nil {
		p.forget(id)
		return nil, deliveryUnknown{err}
	}
	return func(ctx context.Context, timeout time.Duration) (json.RawMessage, error) {
		var expire <-chan time.Time
		if timeout > 0 {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			expire = timer.C
		}
		select {
		case res := <-ch:
			return res.result, res.err
		case <-expire:
			p.forget(id)
			return nil, deliveryUnknown{fmt.Errorf("%s timed out: %w", method, context.DeadlineExceeded)}
		case <-ctx.Done():
			p.forget(id)
			return nil, deliveryUnknown{context.Cause(ctx)}
		}
	}, nil
}

func (p *peer) forget(id string) {
	p.mu.Lock()
	delete(p.pending, id)
	p.mu.Unlock()
}

func (p *peer) notify(method string, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return p.write(raw)
}

// close fails every request still waiting: the process ended.
func (p *peer) close(err error) {
	if err == nil {
		err = errors.New("the connection closed")
	}
	p.mu.Lock()
	if p.closed == nil {
		p.closed = err
	}
	pending := p.pending
	p.pending = map[string]chan rpcResult{}
	p.mu.Unlock()
	for _, ch := range pending {
		ch <- rpcResult{err: deliveryUnknown{err}}
	}
}

// decode reads a JSON value into a fresh T; a malformed one gives the zero value.
func decode[T any](raw json.RawMessage) T {
	var out T
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}
