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
	if os.Getenv("CONNECT_TEST_HELPER") == "1" && filepath.Base(os.Args[0]) == "firefox" {
		dir := os.Getenv("CONNECT_PROXY_TEST_DIR")
		args, _ := json.Marshal(os.Args[1:])
		if len(os.Args) != 5 {
			os.Exit(1)
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		prefs, err := os.ReadFile(filepath.Join(os.Args[3], "user.js"))
		if err != nil || os.WriteFile(filepath.Join(dir, "firefox-prefs"), prefs, 0600) != nil ||
			os.WriteFile(filepath.Join(dir, "firefox-args"), args, 0600) != nil {
			os.Exit(1)
		}
		if os.Getenv("CONNECT_FIREFOX_EXIT") == "1" {
			os.Exit(0)
		}
		<-signals
		os.Exit(0)
	}
	if filepath.Base(os.Args[0]) == "sudo" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		count, err := os.OpenFile(os.Getenv("CONNECT_SUDO_COUNT"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(1)
		}
		_, _ = count.WriteString("sudo\n")
		count.Close()
		if len(os.Args) == 5 && os.Args[1] == "-A" && os.Args[3] == "--internal-supervise" {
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
	if len(os.Args) == 3 && os.Args[1] == "--internal-supervise" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		if err := supervise(os.Args[2], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if filepath.Base(os.Args[0]) == "openconnect" && os.Getenv("CONNECT_TEST_HELPER") == "1" {
		password, err := io.ReadAll(os.Stdin)
		if err != nil || string(password) != "test-password\n" {
			fmt.Fprintln(os.Stderr, "incorrect password input")
			os.Exit(1)
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt)
		fmt.Fprintln(os.Stdout, "VPN_READY")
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
	a := &app{
		screen: screen, profileDir: dir, profiles: []string{"work"},
		events: make(chan appEvent, 128), done: make(chan struct{}),
	}
	t.Cleanup(func() {
		if a.process != nil {
			_ = a.process.Kill()
		}
		close(a.done)
		screen.Fini()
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
	reader, writer := io.Pipe()
	logReader, logWriter := io.Pipe()
	result := make(chan error, 1)
	go func() {
		result <- supervise(filepath.Join(a.profileDir, "work.conf"), reader, logWriter, logWriter)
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
		t.Fatalf("expected both connections running: proxy=%s, VPN=%v", a.proxyState, a.process)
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
