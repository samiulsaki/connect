package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
)

func otherApp(t *testing.T, owner *app) *app {
	t.Helper()
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	a := &app{
		screen: screen, profileDir: owner.profileDir, coordinator: owner.coordinator,
		profiles: []string{"work", "other"}, selected: 1,
		events: make(chan appEvent, 128), done: make(chan struct{}),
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
	})
	for _, file := range []struct{ name, data string }{
		{"other.conf", "server=test\n"}, {"other.password", "test-password\n"},
	} {
		if err := os.WriteFile(filepath.Join(a.profileDir, file.name), []byte(file.data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func screenText(screen tcell.SimulationScreen) string {
	width, height := screen.Size()
	var text strings.Builder
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, _, _, _ := screen.GetContent(x, y)
			if r == 0 {
				r = ' '
			}
			text.WriteRune(r)
		}
		text.WriteByte('\n')
	}
	return text.String()
}

func waitForScreen(t *testing.T, screen tcell.SimulationScreen, want string) {
	t.Helper()
	timeout := time.After(8 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if strings.Contains(screenText(screen), want) {
			return
		}
		select {
		case <-ticker.C:
		case <-timeout:
			t.Fatalf("screen did not show %q:\n%s", want, screenText(screen))
		}
	}
}

func TestTwoTerminalInterfaceSwitch(t *testing.T) {
	first := testApp(t)
	second := otherApp(t, first)
	first.profiles = []string{"work", "other"}
	t.Setenv("CONNECT_OVERLAP_LOCK", filepath.Join(first.profileDir, "openconnect.lock"))
	firstScreen := first.screen.(tcell.SimulationScreen)
	secondScreen := second.screen.(tcell.SimulationScreen)
	firstScreen.SetSize(120, 25)
	secondScreen.SetSize(120, 25)
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	go func() { firstDone <- first.run("") }()
	go func() { secondDone <- second.run("") }()
	firstFinished, secondFinished := false, false
	defer func() {
		if !firstFinished {
			firstScreen.InjectKey(tcell.KeyCtrlC, 0, 0)
			select {
			case <-firstDone:
			case <-time.After(5 * time.Second):
			}
		}
		if !secondFinished {
			secondScreen.InjectKey(tcell.KeyCtrlC, 0, 0)
			select {
			case <-secondDone:
			case <-time.After(5 * time.Second):
			}
		}
	}()
	firstScreen.InjectKey(tcell.KeyEnter, 0, 0)
	waitForScreen(t, firstScreen, "connected")
	waitForScreen(t, secondScreen, "connected (other terminal)")
	secondScreen.InjectKey(tcell.KeyEnter, 0, 0)
	waitForScreen(t, secondScreen, "Switch from work to other? [y/N]")
	secondScreen.InjectKey(tcell.KeyRune, 'y', 0)
	waitForScreen(t, secondScreen, "other                        connected")
	waitForScreen(t, firstScreen, "connected (other terminal)")
	secondScreen.InjectKey(tcell.KeyUp, 0, 0)
	secondScreen.InjectKey(tcell.KeyEnter, 0, 0)
	waitForScreen(t, secondScreen, "Switch from other to work? [y/N]")
	secondScreen.InjectKey(tcell.KeyRune, 'y', 0)
	waitForScreen(t, secondScreen, "work                         connected")
	if _, err := os.Stat(filepath.Join(first.profileDir, "openconnect.lock.overlap")); !os.IsNotExist(err) {
		t.Fatalf("VPN processes overlapped: %v", err)
	}
	firstScreen.InjectKey(tcell.KeyRune, 'q', 0)
	select {
	case err := <-firstDone:
		firstFinished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("observer did not quit")
	}
	secondScreen.InjectKey(tcell.KeyRune, 'q', 0)
	select {
	case err := <-secondDone:
		secondFinished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owner did not disconnect and quit")
	}
}

func TestSharedStatusAndConfirmedSwitch(t *testing.T) {
	first := testApp(t)
	second := otherApp(t, first)
	t.Setenv("CONNECT_OVERLAP_LOCK", filepath.Join(first.profileDir, "openconnect.lock"))
	first.start()
	first.handle(nextEvent(t, first, logEvent))
	status, err := second.coordinator.status()
	if err != nil || status.Profile != "work" || status.State != "connected" {
		t.Fatalf("shared status = %+v, %v", status, err)
	}
	if !second.quit() || first.process == nil {
		t.Fatal("quitting an observing terminal should not stop the owner")
	}
	second.selected = 0
	second.activateSelected(false)
	if !strings.Contains(second.message, "already connected") || first.process == nil {
		t.Fatalf("opening an already-connected profile should not disconnect it: %s", second.message)
	}
	second.selected = 1
	second.start()
	if second.process != nil || !strings.Contains(second.message, "another Connect terminal") {
		t.Fatalf("simultaneous start not blocked: %s", second.message)
	}
	second.activateSelected(true)
	if second.switchTarget != "other" || first.process == nil {
		t.Fatalf("switch must require confirmation: %s", second.message)
	}
	second.confirmSwitch()
	timeout := time.After(8 * time.Second)
	for second.process == nil || !second.vpnConnected || first.process != nil {
		select {
		case e := <-first.events:
			first.handle(e)
		case e := <-second.events:
			second.handle(e)
		case <-timeout:
			t.Fatalf("switch failed: first=%s second=%s log=%s", first.message, second.message, second.log)
		}
	}
	if first.process != nil {
		t.Fatal("new profile started before the first exited")
	}
	if _, err := os.Stat(filepath.Join(first.profileDir, "openconnect.lock.overlap")); !os.IsNotExist(err) {
		t.Fatalf("VPN processes overlapped: %v", err)
	}
	status, err = first.coordinator.status()
	if err != nil || status.Profile != "other" || status.State != "connected" {
		t.Fatalf("switched status = %+v, %v", status, err)
	}
	second.stop(true)
	for {
		select {
		case e := <-second.events:
			if second.handle(e) {
				return
			}
		case <-timeout:
			t.Fatal("switched VPN did not stop")
		}
	}
}

func TestConcurrentClaimsAndStaleStop(t *testing.T) {
	a := testApp(t)
	results := make(chan *vpnOwner, 2)
	errors := make(chan error, 2)
	start := make(chan struct{})
	stopped := make(chan struct{}, 1)
	for _, profile := range []string{"work", "other"} {
		go func(profile string) {
			<-start
			owner, err := a.coordinator.claim(profile, func() { stopped <- struct{}{} })
			results <- owner
			errors <- err
		}(profile)
	}
	close(start)
	first, second := <-results, <-results
	err1, err2 := <-errors, <-errors
	if (first == nil) == (second == nil) || (err1 == nil) == (err2 == nil) {
		t.Fatalf("expected exactly one owner: %v, %v", err1, err2)
	}
	owner := first
	if owner == nil {
		owner = second
	}
	defer owner.close()
	if _, err := a.coordinator.request(coordinationRequest{Action: "stop", ID: "stale-session"}); err == nil {
		t.Fatal("stale stop was accepted")
	}
	select {
	case <-stopped:
		t.Fatal("stale stop reached the active session")
	default:
	}
	if _, err := a.coordinator.request(coordinationRequest{Action: "stop", ID: owner.snapshot().ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("valid stop did not reach the active session")
	}
}

func TestSwitchDoesNotStartWhenDisconnectFails(t *testing.T) {
	first := testApp(t)
	second := otherApp(t, first)
	t.Setenv("CONNECT_CLOSE_CONTROL", "1")
	first.start()
	nextEvent(t, first, logEvent)
	second.activateSelected(true)
	second.confirmSwitch()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-first.events:
			first.handle(e)
		case e := <-second.events:
			second.handle(e)
			if e.kind == switchReadyEvent {
				if e.err == nil || second.process != nil || first.process == nil {
					t.Fatalf("switch should fail without starting: %s", second.message)
				}
				return
			}
		case <-timeout:
			t.Fatal("failed disconnect was not reported")
		}
	}
}

func TestGuardSurvivesSupervisorDeath(t *testing.T) {
	a := testApp(t)
	guard, err := openLock(a.coordinator.guardPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	guard.Close()
	childPath := filepath.Join(a.profileDir, "child-pid")
	t.Setenv("CONNECT_CHILD_PID", childPath)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "--internal-supervise", filepath.Join(a.profileDir, "work.conf"), a.coordinator.guardPath())
	cmd.Env = os.Environ()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(stdin).Encode(supervisorRequest{Password: []byte("test-password\n")}); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || !strings.Contains(line, "VPN_READY") {
		t.Fatalf("unexpected child output %q: %v", line, err)
	}
	data, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	childDone := false
	t.Cleanup(func() {
		if !childDone {
			_ = child.Kill()
		}
	})
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	probe, err := openLock(a.coordinator.guardPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := lockFile(probe); !isLocked(err) {
		t.Fatalf("guard released while VPN child is alive: %v", err)
	}
	if _, err := a.coordinator.claim("other", func() {}); err == nil {
		t.Fatal("new connection claimed while previous VPN child is alive")
	}
	if err := child.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := lockFile(probe); err == nil {
			childDone = true
			return
		} else if !isLocked(err) {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal(fmt.Errorf("VPN guard remained locked after child exited"))
		}
	}
}
