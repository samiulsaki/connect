package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
)

func TestMain(m *testing.M) {
	if os.Getenv("CONNECT_TEST_HELPER") == "1" && filepath.Base(os.Args[0]) == "ssh" {
		dir := os.Getenv("CONNECT_PROXY_TEST_DIR")
		socket := ""
		check := false
		for i, arg := range os.Args[1:] {
			if arg == "-S" && i+2 < len(os.Args) {
				socket = os.Args[i+2]
			}
			if arg == "-O" {
				check = true
			}
		}
		if check {
			if _, err := os.Stat(socket); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
		if os.Getenv("CONNECT_SSH_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "authentication failed")
			os.Exit(1)
		}
		if os.Getenv("CONNECT_SSH_PORT_IN_USE") == "1" {
			fmt.Fprintln(os.Stderr, "bind [127.0.0.1]:1080: Address already in use")
			os.Exit(1)
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		args, _ := json.Marshal(os.Args[1:])
		if os.WriteFile(filepath.Join(dir, "ssh-args"), args, 0600) != nil ||
			os.WriteFile(filepath.Join(dir, "ssh-running"), nil, 0600) != nil ||
			os.WriteFile(socket, nil, 0600) != nil {
			os.Exit(1)
		}
		<-signals
		os.Remove(filepath.Join(dir, "ssh-running"))
		os.Exit(0)
	}
	if os.Getenv("CONNECT_TEST_HELPER") == "1" && filepath.Base(os.Args[0]) == "osascript" {
		if os.Getenv("CONNECT_BROWSER_LOOKUP_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "browser lookup failed")
			os.Exit(1)
		}
		args, _ := json.Marshal(os.Args[1:])
		if err := os.WriteFile(filepath.Join(os.Getenv("CONNECT_PROXY_TEST_DIR"), "lookup-args"), args, 0600); err != nil {
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, "/Applications/Example Browser.app")
		os.Exit(0)
	}
	if os.Getenv("CONNECT_TEST_HELPER") == "1" && filepath.Base(os.Args[0]) == "open" {
		dir := os.Getenv("CONNECT_PROXY_TEST_DIR")
		args, _ := json.Marshal(os.Args[1:])
		if os.WriteFile(filepath.Join(dir, "open-args"), args, 0600) != nil {
			os.Exit(1)
		}
		if os.Getenv("CONNECT_OPEN_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "browser launch failed")
			os.Exit(1)
		}
		os.Exit(0)
	}
	if filepath.Base(os.Args[0]) == "sudo" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		count, err := os.OpenFile(os.Getenv("CONNECT_SUDO_COUNT"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(1)
		}
		_, _ = count.WriteString("sudo\n")
		count.Close()
		if len(os.Args) == 6 && os.Args[1] == "-A" && os.Args[3] == "--internal-supervise" {
			if os.Getenv("CONNECT_CLOSE_CONTROL") == "1" {
				var request supervisorRequest
				if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
					os.Exit(1)
				}
				os.Stdin.Close()
				fmt.Fprintln(os.Stdout, "VPN_READY")
				for {
					time.Sleep(time.Second)
				}
			}
			if err := syscall.Exec(os.Args[2], os.Args[2:], os.Environ()); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		os.Exit(2)
	}
	if len(os.Args) == 4 && os.Args[1] == "--internal-supervise" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		if err := supervise(os.Args[2], os.Args[3], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if filepath.Base(os.Args[0]) == "openconnect" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		if !strings.Contains(strings.Join(os.Args[1:], " "), "--non-inter") {
			fmt.Fprintln(os.Stderr, "non-interactive mode not enabled")
			os.Exit(1)
		}
		password, err := io.ReadAll(os.Stdin)
		if err != nil || string(password) != "test-password\n" {
			fmt.Fprintln(os.Stderr, "incorrect password input")
			os.Exit(1)
		}
		if path := os.Getenv("CONNECT_CHILD_PID"); path != "" {
			if err := os.WriteFile(path, []byte(fmt.Sprint(os.Getpid())), 0600); err != nil {
				os.Exit(1)
			}
		}
		if path := os.Getenv("CONNECT_OVERLAP_LOCK"); path != "" {
			lock, err := openLock(path, true)
			if err != nil || lockFile(lock) != nil {
				os.WriteFile(path+".overlap", nil, 0600)
				os.Exit(1)
			}
			defer lock.Close()
		}
		if os.Getenv("CONNECT_DISCONNECT_ONCE") == "1" {
			marker := filepath.Join(filepath.Dir(os.Getenv("CONNECT_SUDO_COUNT")), "disconnected-once")
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				if err := os.WriteFile(marker, nil, 0600); err != nil {
					os.Exit(1)
				}
				fmt.Fprintln(os.Stdout, "Configured as 192.0.2.1")
				os.Exit(1)
			}
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt)
		fmt.Fprintln(os.Stdout, "Configured as 192.0.2.1 VPN_READY")
		<-signals
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testApp(t *testing.T) *app {
	t.Helper()
	dir := t.TempDir()
	sudo := filepath.Join(dir, "sudo")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, sudo); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "openconnect")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONNECT_TEST_HELPER", "1")
	t.Setenv("CONNECT_SUDO_COUNT", filepath.Join(dir, "sudo-count"))
	if err := os.WriteFile(filepath.Join(dir, "work.conf"), []byte("server=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work.password"), []byte("test-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	coordDir, err := os.MkdirTemp("/tmp", "connect-test-")
	if err != nil {
		t.Fatal(err)
	}
	a := &app{
		screen: screen, profileDir: dir, profiles: []string{"work"},
		events: make(chan appEvent, 128), done: make(chan struct{}),
		coordinator: coordinator{dir: coordDir},
	}
	t.Cleanup(func() {
		if a.process != nil {
			_ = a.process.Kill()
		}
		select {
		case <-a.done:
		default:
			close(a.done)
		}
		screen.Fini()
		os.RemoveAll(coordDir)
	})
	return a
}

func nextEvent(t *testing.T, a *app, kind eventKind) appEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-a.events:
			if e.kind == kind {
				return e
			}
			a.handle(e)
		case <-timeout:
			t.Fatalf("timed out waiting for event %d", kind)
		}
	}
}

func TestStartAndQuit(t *testing.T) {
	a := testApp(t)
	a.start()
	if a.process == nil {
		t.Fatalf("start failed: %s", a.message)
	}
	log := nextEvent(t, a, logEvent)
	if !strings.Contains(log.text, "VPN_READY") {
		t.Fatalf("unexpected log: %s", log.text)
	}
	a.stop(true)
	for {
		select {
		case event := <-a.events:
			if a.handle(event) {
				if event.kind != exitEvent {
					t.Fatalf("quit before process exit: %v", event.kind)
				}
				count, err := os.ReadFile(filepath.Join(a.profileDir, "sudo-count"))
				if err != nil || string(count) != "sudo\n" {
					t.Fatalf("expected one sudo invocation, got %q: %v", count, err)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("VPN did not exit after quit")
		}
	}
}

func TestDisconnectFailureKeepsAppRunning(t *testing.T) {
	a := testApp(t)
	t.Setenv("CONNECT_CLOSE_CONTROL", "1")
	a.start()
	if a.process == nil {
		t.Fatalf("start failed: %s", a.message)
	}
	nextEvent(t, a, logEvent)
	a.stop(true)
	event := nextEvent(t, a, stopEvent)
	if a.handle(event) || a.process == nil || a.quitting || !strings.Contains(a.message, "Disconnect failed:") {
		t.Fatalf("disconnect failure not reported: %s", a.message)
	}
}

func TestMissingPasswordAndProfileDiscovery(t *testing.T) {
	a := testApp(t)
	profiles, err := discoverProfiles(a.profileDir)
	if err != nil || len(profiles) != 1 || profiles[0] != "work" {
		t.Fatalf("profiles = %v, error = %v", profiles, err)
	}

	if err := os.Remove(filepath.Join(a.profileDir, "work.password")); err != nil {
		t.Fatal(err)
	}
	a.start()
	if a.process != nil || !strings.Contains(a.message, "Cannot start work") {
		t.Fatalf("missing password not reported: %s", a.message)
	}
}

func TestSupervisorStopsWhenControlCloses(t *testing.T) {
	a := testApp(t)
	guard, err := openLock(a.coordinator.guardPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	guard.Close()
	reader, writer := io.Pipe()
	logReader, logWriter := io.Pipe()
	result := make(chan error, 1)
	go func() {
		result <- supervise(filepath.Join(a.profileDir, "work.conf"), a.coordinator.guardPath(), reader, logWriter, logWriter)
	}()
	if err := json.NewEncoder(writer).Encode(supervisorRequest{Password: []byte("test-password\n")}); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(logReader).ReadString('\n')
	if err != nil || !strings.Contains(line, "VPN_READY") {
		t.Fatalf("unexpected supervisor output %q: %v", line, err)
	}
	writer.Close()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("supervisor failed to stop OpenConnect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not stop OpenConnect after control closed")
	}
	logReader.Close()
	logWriter.Close()
}

func TestQuitStopsVPNAndProxy(t *testing.T) {
	a := testApp(t)
	setupProxyHelpers(t)
	a.start()
	if a.process == nil {
		t.Fatalf("VPN start failed: %s", a.message)
	}
	nextEvent(t, a, logEvent)
	a.proxyHost = "example"
	a.startProxy()
	a.handle(nextEvent(t, a, proxyReadyEvent))
	if a.proxyState != "running" || a.process == nil {
		t.Fatalf("expected both connections running: proxy=%s, VPN active=%t", a.proxyState, a.process != nil)
	}
	if a.quit() {
		t.Fatal("quit returned before connections stopped")
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-a.events:
			if a.handle(e) {
				if a.process != nil || a.proxyStop != nil {
					t.Fatal("quit returned with active connection")
				}
				return
			}
		case <-deadline:
			t.Fatalf("connections did not stop: %s", a.message)
		}
	}
}

func TestProfileHealth(t *testing.T) {
	a := testApp(t)
	passwordPath := filepath.Join(a.profileDir, "work.password")
	if err := os.Chmod(passwordPath, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.profileDir, "work.conf"), []byte("# no server\nuser=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, warnings, err := checkProfile(a.profileDir, "work")
	if err != nil || len(warnings) != 2 || !strings.Contains(warnings[0], "chmod 600") || !strings.Contains(warnings[1], "No server") {
		t.Fatalf("unexpected warnings %q, error %v", warnings, err)
	}
	if err := os.WriteFile(filepath.Join(a.profileDir, "work.conf"), []byte("config = other.conf\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, warnings, err = checkProfile(a.profileDir, "work")
	if err != nil || len(warnings) != 1 {
		t.Fatalf("included config should not report missing server: %q, %v", warnings, err)
	}
}

func TestVPNFailureAdvice(t *testing.T) {
	tests := []struct {
		log, want string
		kind      failureKind
	}{
		{"Certificate from VPN server failed verification\n    --servercert pin-sha256:abc123+/=\n", "servercert=pin-sha256:abc123+/=", permanentFailure},
		{"None of the 1 fingerprint(s) specified via --servercert match", "Never replace", permanentFailure},
		{"User input required in non-interactive mode", "interactive authentication", permanentFailure},
		{"Authentication failed", "credentials", permanentFailure},
		{"sudo: a password is required", "SUDO_ASKPASS", permanentFailure},
		{"getaddrinfo failed for host", "DNS", networkFailure},
		{"unrecognized error", "OpenConnect log", unknownFailure},
	}
	for _, tt := range tests {
		advice, kind := vpnFailureAdvice(tt.log)
		if kind != tt.kind || !strings.Contains(advice, tt.want) {
			t.Errorf("log %q: advice %q, kind %v", tt.log, advice, kind)
		}
	}
}

func TestReconnectOnlyAfterConnectionAndStopsOnPermanentFailure(t *testing.T) {
	a := testApp(t)
	a.autoReconnect = true
	a.runID = 1
	a.handle(appEvent{kind: exitEvent, id: 1, err: fmt.Errorf("exit")})
	if a.reconnectPending {
		t.Fatal("initial failure must not trigger reconnect")
	}
	a.handle(appEvent{kind: logEvent, id: 1, text: "Config"})
	a.handle(appEvent{kind: logEvent, id: 1, text: "ured as 192.0.2.1\n"})
	a.handle(appEvent{kind: exitEvent, id: 1, err: fmt.Errorf("exit")})
	if !a.reconnectPending || a.reconnectAttempts != 1 {
		t.Fatalf("expected reconnect after loss: pending=%v, attempts=%d", a.reconnectPending, a.reconnectAttempts)
	}
	a.cancelReconnect()
	a.handle(appEvent{kind: reconnectEvent, id: 1})
	if a.process != nil || a.reconnectPending {
		t.Fatal("cancelled retry restarted the VPN")
	}
	a.vpnConnected = true
	a.log = "Server certificate verify failed"
	a.handle(appEvent{kind: exitEvent, id: a.runID, err: fmt.Errorf("exit")})
	if a.reconnectPending || !strings.Contains(a.log, "Never replace") {
		t.Fatal("certificate failure should stop retries and show guidance")
	}
}

func TestReconnectLimitAndManualStop(t *testing.T) {
	a := testApp(t)
	a.autoReconnect = true
	a.runID = 1
	a.reconnectAttempts = 2
	a.log = "network is unreachable"
	a.handle(appEvent{kind: exitEvent, id: 1, err: fmt.Errorf("exit")})
	if !a.reconnectPending || a.reconnectAttempts != 3 {
		t.Fatalf("expected third retry: %s", a.message)
	}
	a.reconnectPending = false
	a.handle(appEvent{kind: exitEvent, id: 1, err: fmt.Errorf("exit")})
	if a.reconnectPending || !strings.Contains(a.message, "See log") {
		t.Fatalf("retry limit not enforced: %s", a.message)
	}
	a.vpnConnected = true
	a.disconnectRequested = true
	a.handle(appEvent{kind: exitEvent, id: 1, err: fmt.Errorf("exit")})
	if a.reconnectPending {
		t.Fatal("manual stop triggered reconnect")
	}
}

func TestReconnectAfterUnexpectedSuccessfulExit(t *testing.T) {
	a := testApp(t)
	a.autoReconnect = true
	a.vpnConnected = true
	a.handle(appEvent{kind: exitEvent})
	if !a.reconnectPending {
		t.Fatal("unexpected clean exit should schedule a reconnect")
	}
	a.cancelReconnect()
}

func TestReconnectStartsNewSupervisor(t *testing.T) {
	a := testApp(t)
	t.Setenv("CONNECT_DISCONNECT_ONCE", "1")
	a.autoReconnect = true
	a.start()
	for !a.reconnectPending {
		select {
		case e := <-a.events:
			a.handle(e)
		case <-time.After(5 * time.Second):
			t.Fatal("VPN did not schedule reconnect")
		}
	}
	id := a.runID
	a.handle(appEvent{kind: reconnectEvent, id: id})
	if a.process == nil || a.runID == id {
		t.Fatal("reconnect did not start a new supervisor")
	}
	nextEvent(t, a, logEvent)
	a.stop(true)
	for {
		select {
		case e := <-a.events:
			if a.handle(e) {
				count, err := os.ReadFile(filepath.Join(a.profileDir, "sudo-count"))
				if err != nil || string(count) != "sudo\nsudo\n" {
					t.Fatalf("expected two supervisor starts, got %q: %v", count, err)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reconnected VPN did not stop")
		}
	}
}

func TestWrappedLines(t *testing.T) {
	lines := wrappedLines("abcdef\nåbc", 3)
	if strings.Join(lines, "|") != "abc|def|åbc" {
		t.Fatalf("unexpected wrapped lines: %q", lines)
	}
}
