package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const (
	backgroundStop = 'X'
	backgroundAck  = 'K'
)

type backgroundService struct {
	home string
}

func (b backgroundService) file() string {
	return filepath.Join(b.home, "background-service.json")
}

// Serialize CLI mutations, including the time between spawning a supervisor
// and accepting control requests. Keep the lock inode across restarts.
func (b backgroundService) lock() (*os.File, error) {
	if err := os.MkdirAll(b.home, 0o700); err != nil {
		return nil, err
	}
	lock, err := openPrivateFile(filepath.Join(b.home, "service-control.lock"))
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func openPrivateFile(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_APPEND|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("expected a regular file")
	}
	if err == nil {
		err = file.Chmod(0o600)
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return file, nil
}

func (b backgroundService) read() (Spec, error) {
	var spec Spec
	data, err := os.ReadFile(b.file())
	if err != nil {
		return spec, err
	}
	err = json.Unmarshal(data, &spec)
	return spec, err
}

func (b backgroundService) write(spec Spec) error {
	file, err := os.CreateTemp(b.home, ".background-service-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := errors.Join(json.NewEncoder(file).Encode(spec), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), b.file())
}

func (b backgroundService) state() (State, error) {
	if _, err := b.read(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Uninstalled, nil
		}
		return Stopped, err
	}
	conn, err := b.connect()
	if conn == nil {
		return Stopped, err
	}
	conn.Close()
	return Running, nil
}

func (b backgroundService) start(spec Spec) error {
	saved, err := b.read()
	switch {
	case err == nil:
		spec = saved
	case errors.Is(err, os.ErrNotExist):
		if err := b.write(spec); err != nil {
			return err
		}
	default:
		return err
	}
	conn, err := b.connect()
	if err != nil {
		return err
	}
	if conn != nil {
		conn.Close()
		return nil
	}
	return b.launch(spec)
}

func (b backgroundService) launch(spec Spec) error {
	logs := filepath.Join(b.home, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return err
	}
	path := filepath.Join(logs, "service.log")
	log, err := openPrivateFile(path)
	if err != nil {
		return err
	}
	defer log.Close()

	cmd := exec.Command(spec.Bin, "service", "supervise", "--listen", spec.Listen, "--background")
	cmd.Dir = b.home
	cmd.Env = make([]string, 0, len(spec.Env))
	for key, value := range spec.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	probe := time.NewTicker(25 * time.Millisecond)
	defer probe.Stop()
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("the Godbot supervisor exited during startup (%v). See %s", err, path)
		case <-probe.C:
			conn, err := b.connect()
			if conn != nil {
				conn.Close()
				return nil
			}
			if err == nil {
				continue
			}
			_ = cmd.Process.Kill()
			<-exited
			return err
		case <-deadline.C:
			_ = cmd.Process.Kill()
			<-exited
			return fmt.Errorf("the Godbot supervisor did not start. See %s", path)
		}
	}
}

func (b backgroundService) address() (string, error) {
	home, err := filepath.EvalSymlinks(b.home)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(home))
	// Linux abstract Unix sockets are released by the kernel on process exit.
	// Their names are public, so both sides check the connecting UID.
	return fmt.Sprintf("@godbot-supervisor-%d-%x", os.Geteuid(), digest[:16]), nil
}

func (b backgroundService) connect() (*net.UnixConn, error) {
	address, err := b.address()
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unix", address, time.Second)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	peer := conn.(*net.UnixConn)
	if !sameBackgroundUser(peer) {
		peer.Close()
		return nil, errors.New("the local Godbot supervisor belongs to another user")
	}
	return peer, nil
}

func (b backgroundService) stop() error {
	conn, err := b.connect()
	if conn == nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{backgroundStop}); err != nil {
		return err
	}
	var response [1]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return err
	}
	if response[0] != backgroundAck {
		return errors.New("the Godbot supervisor did not acknowledge shutdown")
	}
	// The supervisor closes the connection after it releases the home lock.
	_, err = conn.Read(response[:])
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return errors.New("the Godbot supervisor returned an unexpected shutdown response")
	}
	return err
}

// ListenBackgroundControl registers the detached supervisor for CLI control.
// The caller closes it after its worker and workspace locks have shut down.
func ListenBackgroundControl(home string, stop context.CancelFunc) (func(), error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("detached service control is supported only on Linux")
	}
	address, err := (backgroundService{home: home}).address()
	if err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: address})
	if err != nil {
		return nil, err
	}
	closing, closed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(closed)
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			if acceptBackgroundStop(conn) {
				stop()
				<-closing
				conn.Close()
				return
			}
			conn.Close()
		}
	}()
	return func() {
		listener.Close()
		close(closing)
		<-closed
	}, nil
}

func acceptBackgroundStop(conn *net.UnixConn) bool {
	if !sameBackgroundUser(conn) {
		return false
	}
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	var request [1]byte
	_, err := io.ReadFull(conn, request[:])
	if err != nil || request[0] != backgroundStop {
		return false
	}
	_, err = conn.Write([]byte{backgroundAck})
	return err == nil
}
