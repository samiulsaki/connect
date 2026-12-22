package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type vpnStatus struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
	State   string `json:"state"`
}

type coordinationRequest struct {
	Action string `json:"action"`
	ID     string `json:"id,omitempty"`
}

type coordinationResponse struct {
	Status vpnStatus `json:"status"`
	Error  string    `json:"error,omitempty"`
}

type coordinator struct {
	dir string
}

type vpnOwner struct {
	lock     *os.File
	listener *net.UnixListener
	mu       sync.Mutex
	status   vpnStatus
	stop     func()
}

func (c coordinator) prepare() error {
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return fmt.Errorf("create coordination directory: %w", err)
	}
	info, err := os.Lstat(c.dir)
	if err != nil {
		return fmt.Errorf("check coordination directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm()&0077 != 0 || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("coordination directory %s must be owned by you and accessible only to you", c.dir)
	}
	return nil
}

func openLock(path string, create bool) (*os.File, error) {
	flags := syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW
	if create {
		flags |= syscall.O_CREAT
	}
	fd, err := syscall.Open(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func isLocked(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func (c coordinator) guardPath() string {
	return filepath.Join(c.dir, "vpn.guard")
}

func (c coordinator) claim(profile string, stop func()) (*vpnOwner, error) {
	if err := c.prepare(); err != nil {
		return nil, err
	}
	lock, err := openLock(filepath.Join(c.dir, "owner.lock"), true)
	if err != nil {
		return nil, fmt.Errorf("open connection lock: %w", err)
	}
	if err := lockFile(lock); err != nil {
		lock.Close()
		if isLocked(err) {
			return nil, errors.New("another Connect terminal owns the VPN")
		}
		return nil, fmt.Errorf("lock connection: %w", err)
	}
	guard, err := openLock(c.guardPath(), true)
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("open VPN guard: %w", err)
	}
	err = lockFile(guard)
	guard.Close()
	if err != nil {
		lock.Close()
		if isLocked(err) {
			return nil, errors.New("a previous VPN is still stopping; try again after it exits")
		}
		return nil, fmt.Errorf("check VPN guard: %w", err)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		lock.Close()
		return nil, fmt.Errorf("create session ID: %w", err)
	}
	path := filepath.Join(c.dir, "vpn.sock")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return nil, fmt.Errorf("remove stale connection socket: %w", err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("listen for Connect sessions: %w", err)
	}
	owner := &vpnOwner{
		lock: lock, listener: listener,
		status: vpnStatus{ID: hex.EncodeToString(nonce[:]), Profile: profile, State: "starting"},
		stop:   stop,
	}
	go owner.serve()
	return owner, nil
}

func (o *vpnOwner) serve() {
	for {
		conn, err := o.listener.Accept()
		if err != nil {
			return
		}
		go o.handle(conn)
	}
}

func (o *vpnOwner) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	var request coordinationRequest
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&request); err != nil {
		return
	}
	o.mu.Lock()
	status := o.status
	response := coordinationResponse{Status: status}
	switch {
	case request.Action == "status":
	case request.Action != "stop":
		response.Error = "unknown request"
	case request.ID != status.ID:
		response.Error = "VPN session changed; select the profile again"
	case status.State == "stopping":
	default:
		o.status.State = "stopping"
		response.Status = o.status
		o.stop()
	}
	o.mu.Unlock()
	_ = json.NewEncoder(conn).Encode(response)
}

func (o *vpnOwner) setState(state string) {
	o.mu.Lock()
	if o.status.State != "stopping" {
		o.status.State = state
	}
	o.mu.Unlock()
}

func (o *vpnOwner) snapshot() vpnStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

func (o *vpnOwner) stopFailed(connected bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status.State = "starting"
	if connected {
		o.status.State = "connected"
	}
}

func (o *vpnOwner) close() error {
	listenerErr := o.listener.Close()
	lockErr := o.lock.Close()
	return errors.Join(listenerErr, lockErr)
}

func (c coordinator) request(request coordinationRequest) (vpnStatus, error) {
	conn, err := net.DialTimeout("unix", filepath.Join(c.dir, "vpn.sock"), time.Second)
	if err != nil {
		return vpnStatus{}, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return vpnStatus{}, err
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return vpnStatus{}, err
	}
	var response coordinationResponse
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&response); err != nil {
		return vpnStatus{}, err
	}
	if response.Error != "" {
		return response.Status, errors.New(response.Error)
	}
	return response.Status, nil
}

func (c coordinator) status() (vpnStatus, error) {
	if err := c.prepare(); err != nil {
		return vpnStatus{}, err
	}
	status, err := c.request(coordinationRequest{Action: "status"})
	if err == nil {
		return status, nil
	}
	lock, lockErr := openLock(filepath.Join(c.dir, "owner.lock"), true)
	if lockErr != nil {
		return vpnStatus{}, fmt.Errorf("check connection lock: %w", lockErr)
	}
	defer lock.Close()
	if lockErr = lockFile(lock); lockErr != nil {
		if isLocked(lockErr) {
			return vpnStatus{}, errors.New("VPN owner is unavailable; cannot determine its status")
		}
		return vpnStatus{}, fmt.Errorf("check connection lock: %w", lockErr)
	}
	guard, guardErr := openLock(c.guardPath(), true)
	if guardErr != nil {
		return vpnStatus{}, fmt.Errorf("check VPN guard: %w", guardErr)
	}
	defer guard.Close()
	if guardErr = lockFile(guard); guardErr != nil {
		if isLocked(guardErr) {
			return vpnStatus{}, errors.New("a previous VPN is still stopping; its status is unavailable")
		}
		return vpnStatus{}, fmt.Errorf("check VPN guard: %w", guardErr)
	}
	return vpnStatus{}, nil
}
