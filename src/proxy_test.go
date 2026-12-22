package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
)

func setupProxyHelpers(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ssh", "osascript", "open"} {
		if err := os.Symlink(executable, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONNECT_TEST_HELPER", "1")
	t.Setenv("CONNECT_PROXY_TEST_DIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	return dir
}

func waitForFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return data
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", path)
		case <-ticker.C:
		}
	}
}

func TestProxySessionLifecycle(t *testing.T) {
	dir := setupProxyHelpers(t)
	stop := make(chan struct{})
	ready := make(chan int, 1)
	result := make(chan error, 1)
	go func() {
		result <- runProxy("example", stop, io.Discard, func(port int) { ready <- port })
	}()
	var port int
	select {
	case port = <-ready:
	case err := <-result:
		t.Fatalf("proxy failed to start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not start")
	}
	if port != 1080 {
		t.Fatalf("proxy port = %d, want 1080", port)
	}
	for _, file := range []string{"open-args", "lookup-args"} {
		if _, err := os.Stat(filepath.Join(dir, file)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("proxy unexpectedly invoked browser command %s: %v", file, err)
		}
	}
	sshArgs := string(waitForFile(t, filepath.Join(dir, "ssh-args")))
	for _, want := range []string{"BatchMode=yes", "ExitOnForwardFailure=yes", "ControlPersist=no", "127.0.0.1:" + strconv.Itoa(port)} {
		if !strings.Contains(sshArgs, want) {
			t.Errorf("SSH args missing %q: %s", want, sshArgs)
		}
	}
	var sshArgList []string
	if err := json.Unmarshal([]byte(sshArgs), &sshArgList); err != nil {
		t.Fatal(err)
	}
	socket := ""
	for i := 0; i+1 < len(sshArgList); i++ {
		if sshArgList[i] == "-S" {
			socket = sshArgList[i+1]
			break
		}
	}
	if socket == "" {
		t.Fatal("SSH control socket not configured")
	}
	select {
	case err := <-result:
		t.Fatalf("proxy stopped unexpectedly: %v", err)
	default:
	}
	close(stop)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("proxy stop failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("proxy did not stop")
	}
	if _, err := os.Stat(filepath.Dir(socket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary SSH directory still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh-running")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SSH helper still running: %v", err)
	}
}

func TestProxyPortInUse(t *testing.T) {
	setupProxyHelpers(t)
	t.Setenv("CONNECT_SSH_PORT_IN_USE", "1")
	var output bytes.Buffer
	err := runProxy("example", make(chan struct{}), &output, func(int) {
		t.Error("proxy reported ready while its port was in use")
	})
	if err == nil || !strings.Contains(output.String(), "Address already in use") {
		t.Fatalf("expected the port conflict in the SSH log: err=%v, log=%q", err, output.String())
	}
}

func TestProxyFailureAndInputValidation(t *testing.T) {
	for _, tc := range []struct {
		host  string
		valid bool
	}{
		{"", false},
		{"-bad", false},
		{"user@host", true},
		{"host-alias", true},
	} {
		err := validateProxyInput(tc.host)
		if (err == nil) != tc.valid {
			t.Errorf("validateProxyInput(%q) = %v", tc.host, err)
		}

	}
	dir := setupProxyHelpers(t)
	t.Setenv("CONNECT_SSH_FAIL", "1")
	err := runProxy("example", make(chan struct{}), io.Discard, func(int) {
		t.Error("failed SSH tunnel was reported ready")
	})
	if err == nil || !strings.Contains(err.Error(), "SSH tunnel failed") {
		t.Fatalf("expected SSH startup failure, got %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "open-args")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("browser started despite SSH failure: %v", err)
	}
}

func TestProxyTabWithoutVPNProfiles(t *testing.T) {
	dir := setupProxyHelpers(t)
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	a := &app{screen: screen, profileDir: dir, events: make(chan appEvent, 128), done: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- a.run("") }()
	send := func(key tcell.Key, r rune) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			err := screen.PostEvent(tcell.NewEventKey(key, r, tcell.ModNone))
			if err == nil {
				return
			}
			if !errors.Is(err, tcell.ErrEventQFull) {
				t.Fatal(err)
			}
			select {
			case <-a.done:
				t.Fatal("app exited while sending keys")
			case <-deadline:
				t.Fatal("timed out sending keys")
			case <-time.After(time.Millisecond):
			}
		}
	}
	defer func() {
		select {
		case <-a.done:
		default:
			screen.PostEvent(tcell.NewEventKey(tcell.KeyCtrlC, 0, tcell.ModNone))
			select {
			case <-a.done:
			case <-time.After(10 * time.Second):
				return
			}
		}
		screen.Fini()
	}()
	send(tcell.KeyTab, 0)
	send(tcell.KeyRune, 'n')
	for _, r := range "qa@host" {
		send(tcell.KeyRune, r)
	}
	send(tcell.KeyEnter, 0)
	waitForScreen(t, screen, "SOCKS5:")
	for _, file := range []string{"open-args", "lookup-args"} {
		if _, err := os.Stat(filepath.Join(dir, file)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("proxy unexpectedly invoked browser command %s: %v", file, err)
		}
	}
	sshArgs := string(waitForFile(t, filepath.Join(dir, "ssh-args")))
	if !strings.Contains(sshArgs, "qa@host") {
		t.Fatalf("SSH host not passed: %s", sshArgs)
	}
	send(tcell.KeyEnter, 0)
	waitForScreen(t, screen, "Proxy stopped.")
	send(tcell.KeyRune, 'q')
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("proxy app did not quit")
	}
}
