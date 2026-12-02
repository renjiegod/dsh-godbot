package browser

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// dockerWire routes only this browser connection to an unexported port inside
// its container. The host never listens for HTTP or CDP.
type dockerWire struct {
	input, output *os.File
	exited        chan struct{}
	cancel        context.CancelFunc
	done          sync.Once
}

func (d docker) browserWire(instance string) (*dockerWire, error) {
	childInput, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer childInput.Close()
	output, childOutput, err := os.Pipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	defer childOutput.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := d.process(ctx, "exec", "-i", instance, "socat", "-", "TCP4:127.0.0.1:9222")
	cmd.Stdin, cmd.Stdout = childInput, childOutput
	wire := &dockerWire{input: input, output: output, exited: make(chan struct{}), cancel: cancel}
	if err := cmd.Start(); err != nil {
		wire.Close()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		close(wire.exited)
	}()
	return wire, nil
}

func (w *dockerWire) Read(p []byte) (int, error)  { return w.output.Read(p) }
func (w *dockerWire) Write(p []byte) (int, error) { return w.input.Write(p) }

func (w *dockerWire) Close() error {
	w.done.Do(func() {
		_ = w.input.Close()
		_ = w.output.Close()
		w.cancel()
	})
	return nil
}

func (w *dockerWire) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (w *dockerWire) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9222}
}

func (w *dockerWire) SetDeadline(t time.Time) error {
	return errors.Join(w.SetWriteDeadline(t), w.SetReadDeadline(t))
}

func (w *dockerWire) SetReadDeadline(t time.Time) error  { return w.output.SetReadDeadline(t) }
func (w *dockerWire) SetWriteDeadline(t time.Time) error { return w.input.SetWriteDeadline(t) }

func (d docker) connectBrowser(ctx context.Context, instance string) (*Chromium, error) {
	path, err := d.browserPath(ctx, instance)
	if err != nil {
		return nil, err
	}
	wire, err := d.browserWire(instance)
	if err != nil {
		return nil, err
	}
	var opened bool
	transport := &http.Transport{DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
		if opened || network != "tcp" || address != "127.0.0.1:9222" {
			return nil, ErrDisconnected
		}
		opened = true
		return wire, nil
	}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	socket, _, err := websocket.Dial(ctx, "ws://127.0.0.1:9222"+path, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	})
	if err != nil {
		wire.Close()
		return nil, errors.New("无法连接容器 Chromium 会话")
	}
	socket.SetReadLimit(maxMessage)
	chromium := &Chromium{socket: socket, exited: wire.exited}
	if err := chromium.attach(ctx); err != nil {
		chromium.Close()
		return nil, err
	}
	return chromium, nil
}
