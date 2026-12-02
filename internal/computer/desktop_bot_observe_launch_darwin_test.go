//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
	"unsafe"
)

func TestMacBotObservationLaunchUsesPrivateConnectionAndReturnsPNG(t *testing.T) {
	req := macBotObservationRequest{Bot: "bot-a", Session: "part-7", Turn: 18, Step: 4, Call: "call-3", Width: 2, Height: 1}
	_, appPeer := macObservationFixturePeers()
	served := make(chan error, 1)
	var socket string
	var observer macBotObserver
	source := macObservationLinkFixtureFrame(t, []byte{1, 2, 3, 255, 4, 5, 6, 255})
	wantSeal := macObservationSeal{17}
	hostPeer := func(_ *net.UnixConn, peer macObservationPeer) error {
		if peer != (macObservationPeer{pid: 321, identity: desktopBundleIdentity, signer: desktopBundleSigner, seal: wantSeal}) {
			return errMacObservationPeer
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	got, err := requestMacBotWindow(ctx, req, func(issued macObservationLaunch) (int, error) {
		socket = issued.socket
		lookup := map[string]string{
			macObservationSocketEnv: issued.socket,
			macObservationNonceEnv:  issued.nonce,
			macObservationPIDEnv:    strconv.Itoa(issued.hostPID),
		}
		launch, attached, err := readMacObservationLaunch(func(key string) (string, bool) {
			value, ok := lookup[key]
			return value, ok
		})
		if err != nil || !attached || launch != issued || launch.hostPID != os.Getpid() {
			t.Fatal("the per-launch parameters were not narrowly bound to this host")
		}
		stat, err := os.Lstat(launch.socket)
		if err != nil || !ownedSocket(stat) || stat.Mode().Perm() != 0600 ||
			validatePrivateDir(filepath.Dir(launch.socket)) != nil {
			t.Fatal("launch did not receive a private socket")
		}
		go func() {
			conn, err := launch.connect(ctx)
			if err != nil {
				served <- err
				return
			}
			served <- serveMacObservation(ctx, conn, launch.nonce, launch.hostPID, func(conn *net.UnixConn, peer macObservationPeer) error {
				if peer.pid != launch.hostPID {
					return errMacObservationPeer
				}
				peer.pid = 123
				return appPeer(conn, peer)
			}, func(ctx context.Context, request macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
				if request != req {
					t.Error("the app received a different conversation or call")
				}
				return observer.observe(ctx, request, authorize, approveOwnerWindow(macOwnerFixtureWindow(201, 440)), source)
			})
		}()
		return 321, nil
	}, func(conn *net.UnixConn, peer macObservationPeer) error {
		peer.seal = wantSeal
		return hostPeer(conn, peer)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(got.PNG))
	if err != nil || got.Width != 2 || got.Height != 1 || img.Bounds().Dx() != 2 || img.Bounds().Dy() != 1 ||
		color.RGBAModel.Convert(img.At(0, 0)) != (color.RGBA{R: 3, G: 2, B: 1, A: 255}) {
		t.Fatalf("incorrect PNG image from the approved window: %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launch left its socket behind: %v", err)
	}
}

func TestMacBotObservationLaunchRejectsInvalidHandoffAndUnmanagedService(t *testing.T) {
	for _, values := range []map[string]string{
		{macObservationSocketEnv: "/tmp/godbot-observe-x/observe.sock"},
		{macObservationSocketEnv: "/tmp/../var/godbot-observe-x/observe.sock", macObservationNonceEnv: "abcd", macObservationPIDEnv: "1"},
	} {
		if _, claimed, err := readMacObservationLaunch(func(key string) (string, bool) {
			value, ok := values[key]
			return value, ok
		}); !claimed || !errors.Is(err, errMacObservationLink) {
			t.Fatalf("accepted an incomplete or unsafe graphical launch: %v", err)
		}
	}
	if _, claimed, err := readMacObservationLaunch(func(string) (string, bool) { return "", false }); claimed || err != nil {
		t.Fatalf("the existing graphical entry was reinterpreted as an observation: %v", err)
	}
	if seal, err := macObservationBundleSeal(filepath.Join(t.TempDir(), "missing.app")); seal != (macObservationSeal{}) ||
		!errors.Is(err, errMacObservationPeer) {
		t.Fatalf("an absent app returned a signing identity: %v", err)
	}
	var service WebService
	if _, err := service.ObserveBotWindow(t.Context(), BotWindowObservationRequest{}); !errors.Is(err, ErrBotWindowObservationUnavailable) {
		t.Fatalf("an unmanaged service accepted a launch: %v", err)
	}
}

func TestMacBotObservationLaunchVerifiesSnapshotInsteadOfMutablePath(t *testing.T) {
	exec := []byte("synthetic candidate executable")
	app := desktopApplicationSnapshot{
		path: filepath.Join(t.TempDir(), "changed.app"),
		files: map[string][]byte{
			preparedDesktopBinary:                   exec,
			"Contents/Info.plist":                   []byte("fixture"),
			"Contents/_CodeSignature/CodeResources": []byte("fixture"),
		},
	}
	var checked string
	refusal := errors.New("synthetic signature refusal")
	if seal, err := app.observationSeal(t.Context(), func(_ context.Context, bundle string) error {
		checked = bundle
		data, err := os.ReadFile(filepath.Join(bundle, filepath.FromSlash(preparedDesktopBinary)))
		if err != nil || !bytes.Equal(data, exec) || bundle == app.path {
			t.Error("process attestation used a mutable installation path or the wrong executable")
		}
		return refusal
	}); seal != (macObservationSeal{}) || !errors.Is(err, refusal) {
		t.Fatalf("signature refusal produced a process seal: %v", err)
	}
	if _, err := os.Lstat(checked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("signature snapshot was not cleaned up: %v", err)
	}
}

type macReviewLoopFixture struct {
	shown  chan string
	ui     chan macReviewFixtureActions
	closed chan struct{}
}

type macReviewFixtureActions struct {
	click func(unsafe.Pointer)
	stop  func(macGraphicalAction)
}

func (loop macReviewLoopFixture) runObservation(action func(macGraphicalAction), click func(unsafe.Pointer)) error {
	loop.ui <- macReviewFixtureActions{click, action}
	<-loop.closed
	return nil
}
func (loop macReviewLoopFixture) showObservation(bot string) { loop.shown <- bot }
func (loop macReviewLoopFixture) exit()                      { close(loop.closed) }

func TestMacBotObservationReviewOnlyChoosesAfterLocalClick(t *testing.T) {
	for _, mode := range []string{"authenticate and click", "authenticate and cancel", "reject before opening"} {
		t.Run(mode, func(t *testing.T) {
			loop := macReviewLoopFixture{make(chan string, 1), make(chan macReviewFixtureActions, 1), make(chan struct{})}
			call := macBotObservationRequest{Bot: "bot-a", Session: "part-7", Turn: 18, Step: 4, Call: "call-3", Width: 2, Height: 1}
			started, released := make(chan struct{}, 1), make(chan unsafe.Pointer, 1)
			serve := func(ctx context.Context, capture macObservationCapture) error {
				if mode == "reject before opening" {
					return errMacObservationPeer
				}
				_, err := capture(ctx, call, func() macBotObservationGrant {
					return macBotObservationGrant{request: call, expires: time.Now().Add(time.Second)}
				})
				return err
			}
			window := unsafe.Pointer(new(byte))
			observe := func(_ context.Context, req macBotObservationRequest, authorize func() macBotObservationGrant, selected unsafe.Pointer) (macWindowFrame, error) {
				started <- struct{}{}
				if req != call || authorize().request != call || selected != window {
					t.Error("the local picker received the wrong approved invocation")
				}
				return macWindowFrame{}, nil
			}
			result := make(chan error, 1)
			go func() {
				result <- runMacObservationReview(t.Context(), loop, serve, observe, func(window unsafe.Pointer) {
					released <- window
				})
			}()
			ui := <-loop.ui
			if mode == "reject before opening" {
				if err := <-result; !errors.Is(err, errMacObservationPeer) || len(loop.shown) != 0 {
					t.Fatalf("unauthenticated request reached the UI: %v", err)
				}
				return
			}
			if bot := <-loop.shown; bot != call.Bot || len(started) != 0 {
				t.Fatalf("receiving a grant was allowed to open a window picker for %s", bot)
			}
			if mode == "authenticate and cancel" {
				ui.stop(macGraphicalCancel)
				if err := <-result; !errors.Is(err, errMacOwnerStopped) || len(started) != 0 {
					t.Fatalf("local cancel started the selection: %v", err)
				}
				return
			}
			ui.click(window)
			waitMacCapture(t, started)
			if err := <-result; err != nil || <-released != window {
				t.Fatalf("the explicit local action was not drained: %v", err)
			}
		})
	}
}
