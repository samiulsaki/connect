package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
)

type eventKind int

const (
	logEvent eventKind = iota
	exitEvent
	stopEvent
	stopTimeoutEvent
	signalEvent
	proxyLogEvent
	proxyReadyEvent
	proxyExitEvent
	reconnectEvent
	remoteStopEvent
	sharedStatusEvent
	switchReadyEvent
)

type appEvent struct {
	kind   eventKind
	id     int
	text   string
	err    error
	status vpnStatus
}

type app struct {
	screen              tcell.Screen
	profileDir          string
	profiles            []string
	selected            int
	process             *os.Process
	control             chan struct{}
	runID               int
	activeName          string
	stopping            bool
	disconnectRequested bool
	quitting            bool
	message             string
	log                 string
	events              chan appEvent
	done                chan struct{}
	tab                 int
	proxyStop           chan struct{}
	proxyID             int
	proxyState          string
	proxyLog            string
	proxyHost           string
	proxyURL            string
	proxyForm           int
	autoReconnect       bool
	reconnectPending    bool
	reconnectAttempts   int
	vpnConnected        bool
	logScroll           int
	coordinator         coordinator
	owner               *vpnOwner
	shared              vpnStatus
	switchTarget        string
	switchSession       vpnStatus
	switching           bool
	readyTarget         string
}

func discoverProfiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read profiles: %w", err)
	}
	var profiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".conf") {
			profiles = append(profiles, strings.TrimSuffix(entry.Name(), ".conf"))
		}
	}
	sort.Strings(profiles)
	return profiles, nil
}

func (a *app) emit(e appEvent) {
	select {
	case a.events <- e:
		a.screen.PostEvent(tcell.NewEventInterrupt(nil))
	case <-a.done:
	}
}

type eventWriter struct {
	app *app
	id  int
}

func (w eventWriter) Write(p []byte) (int, error) {
	w.app.emit(appEvent{kind: logEvent, id: w.id, text: string(p)})
	return len(p), nil
}

type proxyEventWriter struct {
	app *app
	id  int
}

func (w proxyEventWriter) Write(p []byte) (int, error) {
	w.app.emit(appEvent{kind: proxyLogEvent, id: w.id, text: string(p)})
	return len(p), nil
}

func (a *app) startProxy() {
	if err := validateProxyInput(a.proxyHost, a.proxyURL); err != nil {
		a.message = err.Error()
		return
	}
	a.proxyID++
	id := a.proxyID
	stop := make(chan struct{})
	a.proxyStop = stop
	a.proxyState = "starting"
	a.proxyLog = ""
	a.proxyForm = 0
	a.message = "Starting SSH proxy..."
	host, target := a.proxyHost, a.proxyURL
	go func() {
		err := runProxy(host, target, stop, proxyEventWriter{app: a, id: id}, func(port int) {
			a.emit(appEvent{kind: proxyReadyEvent, id: id, text: fmt.Sprintf("127.0.0.1:%d", port)})
		})
		a.emit(appEvent{kind: proxyExitEvent, id: id, err: err})
	}()
}

func (a *app) stopProxy() {
	if a.proxyStop != nil && a.proxyState != "stopping" {
		a.proxyState = "stopping"
		a.message = "Stopping proxy and Firefox..."
		close(a.proxyStop)
	}
}

func (a *app) quit() bool {
	a.switching = false
	a.switchTarget = ""
	a.readyTarget = ""
	a.cancelReconnect()
	if a.process == nil && a.proxyStop == nil {
		return true
	}
	a.quitting = true
	if a.process != nil {
		a.stop(true)
	}
	a.stopProxy()
	return false
}

func (a *app) start() {
	if len(a.profiles) == 0 {
		a.message = "No VPN profiles found in " + a.profileDir
		return
	}
	name := a.profiles[a.selected]
	password, warnings, err := checkProfile(a.profileDir, name)
	if err != nil {
		a.message = fmt.Sprintf("Cannot start %s: %v", name, err)
		return
	}
	a.runID++
	id := a.runID
	owner, err := a.coordinator.claim(name, func() {
		a.emit(appEvent{kind: remoteStopEvent, id: id})
	})
	if err != nil {
		a.message = fmt.Sprintf("Cannot start %s: %v", name, err)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		owner.close()
		a.message = fmt.Sprintf("Cannot locate connect executable: %v", err)
		return
	}

	cmd := exec.Command("sudo", "-A", executable, "--internal-supervise",
		filepath.Join(a.profileDir, name+".conf"), a.coordinator.guardPath())
	input, err := cmd.StdinPipe()
	if err != nil {
		owner.close()
		a.message = fmt.Sprintf("Cannot create control pipe: %v", err)
		return
	}
	writer := eventWriter{app: a, id: id}
	cmd.Stdout = writer
	cmd.Stderr = writer
	if err := cmd.Start(); err != nil {
		input.Close()
		owner.close()
		a.message = fmt.Sprintf("Cannot start %s: %v", name, err)
		return
	}
	control := make(chan struct{}, 1)
	sessionDone := make(chan struct{})
	a.control = control
	a.owner = owner
	a.shared = owner.snapshot()
	a.process = cmd.Process
	a.activeName = name
	a.stopping = false
	a.disconnectRequested = false
	a.quitting = false
	a.log = ""
	a.logScroll = 0
	for _, warning := range warnings {
		a.log += "Profile warning: " + warning + "\n"
	}
	a.vpnConnected = false
	a.message = fmt.Sprintf("Starting %s (PID %d)", name, cmd.Process.Pid)
	go func() {
		encoder := json.NewEncoder(input)
		writeErr := encoder.Encode(supervisorRequest{Password: password})
		if writeErr != nil {
			a.emit(appEvent{kind: logEvent, id: id, text: fmt.Sprintf("Cannot send VPN password: %v\n", writeErr)})
		}
		for {
			select {
			case <-control:
				if writeErr == nil {
					writeErr = encoder.Encode(supervisorRequest{Stop: true})
				}
				a.emit(appEvent{kind: stopEvent, id: id, err: writeErr})
			case <-sessionDone:
				return
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		close(sessionDone)
		input.Close()
		if closeErr := owner.close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("release connection ownership: %w", closeErr))
		}
		a.emit(appEvent{kind: exitEvent, id: id, err: err})
	}()
}

func (a *app) cancelReconnect() {
	if a.reconnectPending {
		a.reconnectPending = false
		a.runID++
	}
	a.reconnectAttempts = 0
}

func (a *app) startProfile(target string) {
	for i, name := range a.profiles {
		if name == target {
			a.selected = i
			a.start()
			return
		}
	}
	a.message = "Cannot start profile: " + target + " is no longer available."
}

func (a *app) stop(quit bool) {
	if a.process == nil {
		return
	}
	if a.stopping {
		if quit {
			a.quitting = true
		}
		return
	}
	a.stopping = true
	a.disconnectRequested = true
	if a.owner != nil {
		a.owner.setState("stopping")
	}
	a.quitting = quit
	a.message = "Requesting disconnect..."
	select {
	case a.control <- struct{}{}:
	default:
		a.stopping = false
		a.disconnectRequested = false
		if a.owner != nil {
			a.owner.stopFailed(a.vpnConnected)
		}
		a.quitting = false
		a.message = "Disconnect request is already pending."
	}
}

func (a *app) activateSelected(stopCurrent bool) {
	if len(a.profiles) == 0 {
		a.message = "No VPN profiles found in " + a.profileDir
		return
	}
	if a.switching {
		a.message = "A profile switch is already in progress."
		return
	}
	status, err := a.coordinator.status()
	if err != nil {
		a.message = "Cannot check VPN status: " + err.Error()
		return
	}
	a.shared = status
	target := a.profiles[a.selected]
	if status.ID == "" {
		if a.process != nil {
			a.message = "Waiting for the previous VPN process to exit."
			return
		}
		a.reconnectAttempts = 0
		a.start()
		return
	}
	if status.Profile == target {
		if !stopCurrent {
			a.message = target + " is already " + status.State + " in another terminal."
			return
		}
		if a.process != nil && a.owner != nil && a.owner.snapshot().ID == status.ID {
			a.stop(false)
			return
		}
		go func() {
			_, err := a.coordinator.request(coordinationRequest{Action: "stop", ID: status.ID})
			a.emit(appEvent{kind: switchReadyEvent, err: err})
		}()
		a.message = "Requesting disconnect in the owning terminal..."
		return
	}
	if _, _, err := checkProfile(a.profileDir, target); err != nil {
		a.message = fmt.Sprintf("Cannot switch to %s: %v", target, err)
		return
	}
	a.switchTarget = target
	a.switchSession = status
	a.message = fmt.Sprintf("Switch from %s to %s? [y/N]", status.Profile, target)
}

func (a *app) confirmSwitch() {
	target, old := a.switchTarget, a.switchSession
	a.switchTarget = ""
	a.switching = true
	a.message = "Stopping " + old.Profile + " before switching to " + target + "..."
	go func() {
		_, err := a.coordinator.request(coordinationRequest{Action: "stop", ID: old.ID})
		if err != nil {
			a.emit(appEvent{kind: switchReadyEvent, text: target, err: err})
			return
		}
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-a.done:
				return
			case <-deadline.C:
				a.emit(appEvent{kind: switchReadyEvent, text: target, err: errors.New("timed out waiting for the previous VPN to stop")})
				return
			case <-ticker.C:
				status, err := a.coordinator.status()
				if err != nil {
					continue
				}
				if status.ID == "" {
					a.emit(appEvent{kind: switchReadyEvent, text: target})
					return
				}
				if status.ID != old.ID {
					a.emit(appEvent{kind: switchReadyEvent, text: target, err: errors.New("another VPN session started; select the profile again")})
					return
				}
				if status.State != "stopping" {
					a.emit(appEvent{kind: switchReadyEvent, text: target, err: errors.New("the previous VPN did not stop")})
					return
				}
			}
		}
	}()
}

func (a *app) handle(e appEvent) bool {
	if (e.kind == proxyLogEvent || e.kind == proxyReadyEvent || e.kind == proxyExitEvent) && e.id != a.proxyID {
		return false
	}
	if e.kind != signalEvent && e.kind != proxyLogEvent && e.kind != proxyReadyEvent && e.kind != proxyExitEvent && e.kind != sharedStatusEvent && e.kind != switchReadyEvent && e.id != a.runID {
		return false
	}
	switch e.kind {
	case logEvent:
		a.log += e.text
		if strings.Contains(a.log, "Configured as ") {
			a.vpnConnected = true
			a.reconnectAttempts = 0
			if a.owner != nil {
				a.owner.setState("connected")
			}
		}
		if len(a.log) > 16000 {
			a.log = a.log[len(a.log)-16000:]
			for len(a.log) > 0 && !utf8.RuneStart(a.log[0]) {
				a.log = a.log[1:]
			}
		}
	case exitEvent:
		wasStopping := a.disconnectRequested || a.quitting
		a.process = nil
		a.control = nil
		a.owner = nil
		a.stopping = false
		if !wasStopping {
			advice, failure := vpnFailureAdvice(a.log)
			if a.autoReconnect && a.reconnectAttempts < 3 && failure != permanentFailure && (a.vpnConnected || a.reconnectAttempts > 0 && failure == networkFailure) {
				a.reconnectAttempts++
				a.reconnectPending = true
				id := a.runID
				delay := time.Duration(a.reconnectAttempts*5) * time.Second
				a.message = fmt.Sprintf("Connection lost; retry %d/3 in %s. Press r to cancel.", a.reconnectAttempts, delay)
				time.AfterFunc(delay, func() { a.emit(appEvent{kind: reconnectEvent, id: id}) })
			} else {
				if e.err != nil {
					a.message = fmt.Sprintf("OpenConnect exited: %v. See log for guidance.", e.err)
					a.log += "\n" + advice + "\n"
				} else {
					a.message = "OpenConnect exited unexpectedly."
				}
				a.reconnectAttempts = 0
			}
		} else if e.err != nil {
			a.message = fmt.Sprintf("OpenConnect exited: %v", e.err)
			a.reconnectAttempts = 0
		} else {
			a.message = "OpenConnect exited."
			a.reconnectAttempts = 0
		}
		if a.quitting && a.proxyStop == nil {
			return true
		}
		if a.readyTarget != "" && !a.quitting {
			target := a.readyTarget
			a.readyTarget = ""
			a.startProfile(target)
		}
	case reconnectEvent:
		if a.reconnectPending && a.autoReconnect && a.process == nil {
			a.reconnectPending = false
			a.startProfile(a.activeName)
		}
	case remoteStopEvent:
		a.cancelReconnect()
		a.stop(false)
	case sharedStatusEvent:
		if e.err != nil {
			a.shared = vpnStatus{State: "unknown"}
			a.message = "VPN status unavailable: " + e.err.Error()
		} else {
			if strings.HasPrefix(a.message, "VPN status unavailable: ") {
				a.message = "VPN status is available."
			}
			a.shared = e.status
		}
	case switchReadyEvent:
		if e.text == "" {
			if e.err != nil {
				a.message = "Disconnect failed: " + e.err.Error()
			} else {
				a.message = "Disconnect requested in the owning terminal."
			}
			break
		}
		if !a.switching {
			break
		}
		a.switching = false
		if e.err != nil {
			a.message = "Profile switch failed: " + e.err.Error()
			break
		}
		if a.process != nil {
			a.readyTarget = e.text
			a.message = "Waiting for the previous VPN process to exit."
		} else {
			a.startProfile(e.text)
		}
	case stopEvent:
		if a.process == nil {
			return false
		}
		if e.err != nil {
			a.stopping = false
			a.disconnectRequested = false
			if a.owner != nil {
				a.owner.stopFailed(a.vpnConnected)
			}
			a.quitting = false
			detail := e.text
			if detail == "" {
				detail = e.err.Error()
			}
			a.message = "Disconnect failed: " + detail
		} else {
			a.message = "Disconnect requested; waiting for OpenConnect to exit."
			id := e.id
			time.AfterFunc(10*time.Second, func() {
				a.emit(appEvent{kind: stopTimeoutEvent, id: id})
			})
		}
	case stopTimeoutEvent:
		if a.process != nil && a.stopping {
			a.stopping = false
			a.quitting = false
			a.message = "Still running; press Enter or q to retry disconnecting."
		}
	case signalEvent:
		return a.quit()
	case proxyLogEvent:
		a.proxyLog += e.text
		if len(a.proxyLog) > 16000 {
			a.proxyLog = a.proxyLog[len(a.proxyLog)-16000:]
			for len(a.proxyLog) > 0 && !utf8.RuneStart(a.proxyLog[0]) {
				a.proxyLog = a.proxyLog[1:]
			}
		}
	case proxyReadyEvent:
		if a.proxyState != "stopping" {
			a.proxyState = "running"
			a.message = "SOCKS proxy listening on " + e.text
		}
	case proxyExitEvent:
		a.proxyStop = nil
		a.proxyState = ""
		if e.err != nil {
			a.message = "Proxy stopped: " + e.err.Error()
			a.quitting = false
		} else {
			a.message = "Proxy stopped."
		}
		if a.quitting && a.process == nil {
			return true
		}
	}
	return false
}

var (
	baseStyle     = tcell.StyleDefault.Foreground(tcell.ColorWhite).Background(tcell.ColorDefault)
	accentStyle   = baseStyle.Foreground(tcell.ColorAqua).Bold(true)
	mutedStyle    = baseStyle.Foreground(tcell.ColorGray)
	selectedStyle = baseStyle.Background(tcell.ColorDarkSlateGray).Bold(true)
)

func text(screen tcell.Screen, x, y, width int, value string, style tcell.Style) {
	w, h := screen.Size()
	if y < 0 || y >= h || x >= w || width <= 0 {
		return
	}
	for _, r := range value {
		if x >= w || width <= 0 {
			break
		}
		if r < 32 || r == 127 {
			r = ' '
		}
		screen.SetContent(x, y, r, nil, style)
		x++
		width--
	}
}

func box(screen tcell.Screen, x, y, width, height int, title string) {
	if width < 2 || height < 2 {
		return
	}
	horizontal := strings.Repeat("─", width-2)
	text(screen, x, y, width, "┌"+horizontal+"┐", accentStyle)
	for row := y + 1; row < y+height-1; row++ {
		text(screen, x, row, 1, "│", accentStyle)
		text(screen, x+width-1, row, 1, "│", accentStyle)
	}
	text(screen, x, y+height-1, width, "└"+horizontal+"┘", accentStyle)
	text(screen, x+2, y, width-4, " "+title+" ", accentStyle)
}

func wrappedLines(value string, width int) []string {
	var result []string
	if width <= 0 {
		return result
	}
	for _, line := range strings.Split(strings.ReplaceAll(value, "\r", ""), "\n") {
		runes := []rune(line)
		for len(runes) > width {
			result = append(result, string(runes[:width]))
			runes = runes[width:]
		}
		result = append(result, string(runes))
	}
	return result
}

func (a *app) draw() {
	s := a.screen
	s.Clear()
	w, h := s.Size()
	if a.tab == 1 {
		a.drawProxy()
		return
	}
	text(s, 1, 0, w-2, " CONNECT  |  [VPN]  Proxy  (Tab to switch)", accentStyle)
	reconnect := "off"
	if a.autoReconnect {
		reconnect = "on"
	}
	text(s, 1, 1, w-2, "<↑↓/j/k> Select <Enter> Start/Stop <r> Retry: "+reconnect+" <[ ]> Log <q> Quit", mutedStyle)
	if w < 20 || h < 10 {
		text(s, 1, 3, w-2, "Terminal too small", baseStyle)
		s.Show()
		return
	}
	tableHeight := h / 2
	if tableHeight < 5 {
		tableHeight = 5
	}
	box(s, 0, 3, w, tableHeight, fmt.Sprintf("Profiles (%d)", len(a.profiles)))
	text(s, 2, 4, w-4, fmt.Sprintf("%-28s %s", "NAME", "STATUS"), mutedStyle)
	visible := tableHeight - 3
	first := 0
	if a.selected >= visible {
		first = a.selected - visible + 1
	}
	for i := first; i < len(a.profiles) && i < first+visible; i++ {
		status := "idle"
		if a.shared.Profile == a.profiles[i] {
			status = a.shared.State
			if a.process == nil {
				status += " (other terminal)"
			}
		}
		if a.reconnectPending && a.profiles[i] == a.activeName {
			status = "retrying"
		}
		if a.process != nil && a.profiles[i] == a.activeName {
			status = "starting"
			if a.vpnConnected {
				status = "connected"
			}
			if a.stopping {
				status = "stopping"
			}
		}
		style := baseStyle
		if i == a.selected {
			style = selectedStyle
		}
		text(s, 2, 5+i-first, w-4, fmt.Sprintf("%-28s %s", a.profiles[i], status), style)
	}
	if len(a.profiles) == 0 {
		text(s, 2, 5, w-4, "No VPN profiles found.", mutedStyle)
	}
	logY := 3 + tableHeight
	logHeight := h - logY - 1
	box(s, 0, logY, w, logHeight, "OpenConnect log")
	lines := wrappedLines(a.log, w-4)
	available := logHeight - 2
	if available > 0 {
		maxScroll := len(lines) - available
		if maxScroll < 0 {
			maxScroll = 0
		}
		if a.logScroll > maxScroll {
			a.logScroll = maxScroll
		}
		end := len(lines) - a.logScroll
		firstLine := end - available
		if firstLine < 0 {
			firstLine = 0
		}
		for i, line := range lines[firstLine:end] {
			text(s, 2, logY+1+i, w-4, line, baseStyle)
		}
	}
	text(s, 1, h-1, w-2, a.message, accentStyle)
	s.Show()
}

func (a *app) drawProxy() {
	s := a.screen
	w, h := s.Size()
	text(s, 1, 0, w-2, " CONNECT  |  VPN  [Proxy]  (Tab to switch)", accentStyle)
	text(s, 1, 1, w-2, "<n/Enter> New/Stop   <q> Quit", mutedStyle)
	if w < 20 || h < 10 {
		text(s, 1, 3, w-2, "Terminal too small", baseStyle)
		s.Show()
		return
	}
	box(s, 0, 3, w, 6, "SSH SOCKS proxy")
	state := a.proxyState
	if state == "" {
		state = "idle"
	}
	text(s, 2, 4, w-4, "Status: "+state, baseStyle)
	text(s, 2, 5, w-4, "SSH server: "+a.proxyHost, baseStyle)
	text(s, 2, 6, w-4, "URL (optional): "+a.proxyURL, baseStyle)
	if a.proxyForm != 0 {
		prompt := "Enter SSH host or user@host; Enter to continue, Esc to cancel"
		if a.proxyForm == 2 {
			prompt = "Enter URL or leave blank; Enter to start, Esc to cancel"
		}
		text(s, 2, 7, w-4, prompt, accentStyle)
	}
	logY := 9
	logHeight := h - logY - 1
	box(s, 0, logY, w, logHeight, "SSH / Firefox log")
	lines := strings.Split(strings.ReplaceAll(a.proxyLog, "\r", ""), "\n")
	available := logHeight - 2
	if available > 0 {
		first := len(lines) - available
		if first < 0 {
			first = 0
		}
		for i, line := range lines[first:] {
			text(s, 2, logY+1+i, w-4, line, baseStyle)
		}
	}
	text(s, 1, h-1, w-2, a.message, accentStyle)
	s.Show()
}

func (a *app) proxyFormKey(ev *tcell.EventKey) {
	field := &a.proxyHost
	if a.proxyForm == 2 {
		field = &a.proxyURL
	}
	switch ev.Key() {
	case tcell.KeyEscape:
		a.proxyForm = 0
		a.message = "Proxy setup cancelled."
	case tcell.KeyEnter:
		if a.proxyForm == 1 {
			if err := validateProxyInput(a.proxyHost, ""); err != nil {
				a.message = err.Error()
			} else {
				a.proxyForm = 2
			}
		} else {
			a.startProxy()
		}
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		if len(*field) > 0 {
			_, size := utf8.DecodeLastRuneInString(*field)
			*field = (*field)[:len(*field)-size]
		}
	case tcell.KeyRune:
		*field += string(ev.Rune())
	}
}

func (a *app) run(initial string) error {
	defer close(a.done)
	if a.coordinator.dir == "" {
		a.coordinator.dir = filepath.Join(a.profileDir, ".connect-runtime")
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			status, err := a.coordinator.status()
			a.emit(appEvent{kind: sharedStatusEvent, status: status, err: err})
			select {
			case <-ticker.C:
			case <-a.done:
				return
			}
		}
	}()
	if initial != "" {
		for i, name := range a.profiles {
			if name == initial {
				a.selected = i
				break
			}
		}
		a.activateSelected(false)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			a.emit(appEvent{kind: signalEvent})
		case <-a.done:
		}
	}()
	for {
	drain:
		for {
			select {
			case e := <-a.events:
				if a.handle(e) {
					return nil
				}
			default:
				break drain
			}
		}
		a.draw()
		event := a.screen.PollEvent()
		if event == nil {
			vpnRunning := a.process != nil
			if a.proxyStop != nil {
				a.stopProxy()
				timer := time.NewTimer(12 * time.Second)
				var cleanupErr error
				for a.proxyStop != nil {
					select {
					case e := <-a.events:
						a.handle(e)
						if e.kind == proxyExitEvent {
							cleanupErr = e.err
						}
					case <-timer.C:
						return errors.New("terminal closed and proxy cleanup timed out; check processes manually")
					}
				}
				timer.Stop()
				if cleanupErr != nil {
					return fmt.Errorf("terminal closed; proxy cleanup failed: %w", cleanupErr)
				}
			}
			if vpnRunning {
				return errors.New("terminal closed while OpenConnect was running; disconnect it manually")
			}
			return nil
		}
		switch ev := event.(type) {
		case *tcell.EventInterrupt:
			for draining := true; draining; {
				select {
				case e := <-a.events:
					if a.handle(e) {
						return nil
					}
				default:
					draining = false
				}
			}
		case *tcell.EventKey:
			if a.switchTarget != "" && ev.Key() != tcell.KeyCtrlC {
				if ev.Rune() == 'y' || ev.Rune() == 'Y' {
					a.confirmSwitch()
				} else if ev.Rune() == 'n' || ev.Rune() == 'N' || ev.Key() == tcell.KeyEscape {
					a.switchTarget = ""
					a.message = "Profile switch cancelled."
				}
				continue
			}
			if a.proxyForm != 0 && ev.Key() != tcell.KeyCtrlC {
				a.proxyFormKey(ev)
				continue
			}
			switch {
			case ev.Key() == tcell.KeyCtrlC || ev.Rune() == 'q' || ev.Rune() == 'Q':
				if a.quit() {
					return nil
				}
			case ev.Key() == tcell.KeyTab:
				a.tab = 1 - a.tab
			case a.tab == 0 && (ev.Rune() == 'r' || ev.Rune() == 'R'):
				a.autoReconnect = !a.autoReconnect
				if !a.autoReconnect {
					a.cancelReconnect()
					a.message = "Automatic reconnect off."
				} else {
					a.message = "Automatic reconnect on for this session."
				}
			case a.tab == 0 && ev.Rune() == '[':
				a.logScroll++
			case a.tab == 0 && ev.Rune() == ']':
				if a.logScroll > 0 {
					a.logScroll--
				}
			case a.tab == 1 && (ev.Key() == tcell.KeyEnter || ev.Rune() == 'n'):
				if a.proxyStop != nil {
					a.stopProxy()
				} else {
					a.proxyHost, a.proxyURL = "", ""
					a.proxyForm = 1
					a.message = "Enter SSH server."
				}
			case a.tab == 0 && ev.Key() == tcell.KeyEnter:
				if a.reconnectPending {
					a.cancelReconnect()
					a.message = "Reconnect cancelled."
				} else {
					a.activateSelected(true)
				}
			case a.tab == 0 && !a.reconnectPending && !a.switching && len(a.profiles) > 0 && (ev.Key() == tcell.KeyUp || ev.Rune() == 'k'):
				a.selected = (a.selected + len(a.profiles) - 1) % len(a.profiles)
			case a.tab == 0 && !a.reconnectPending && !a.switching && len(a.profiles) > 0 && (ev.Key() == tcell.KeyDown || ev.Rune() == 'j'):
				a.selected = (a.selected + 1) % len(a.profiles)
			}
		}
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("connect", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: connect [profile]")
		fmt.Fprintln(out, "Manage OpenConnect profiles and SSH SOCKS proxy sessions.")
		fmt.Fprintln(out, "Select an OpenConnect profile, or start one by name.")
		fmt.Fprintln(out, "Profiles use ~/.config/openconnect/NAME.conf and NAME.password.")
		fmt.Fprintln(out, "For VPN, authenticate sudo first, or configure SUDO_ASKPASS.")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("expected at most one profile")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".config", "openconnect")
	profiles, err := discoverProfiles(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	initial := flags.Arg(0)
	if initial != "" {
		found := false
		for _, name := range profiles {
			found = found || name == initial
		}
		if !found {
			return fmt.Errorf("unknown profile: %s", initial)
		}
	}
	screen, err := tcell.NewScreen()
	if err != nil {
		return fmt.Errorf("create terminal screen: %w", err)
	}
	if err := screen.Init(); err != nil {
		return fmt.Errorf("initialize terminal screen: %w", err)
	}
	defer screen.Fini()
	a := &app{
		screen: screen, profileDir: dir, profiles: profiles,
		message: "Select a profile and press Enter.",
		events:  make(chan appEvent, 128), done: make(chan struct{}),
		coordinator: coordinator{dir: filepath.Join(dir, ".connect-runtime")},
	}
	return a.run(initial)
}

func main() {
	if len(os.Args) == 4 && os.Args[1] == "--internal-supervise" {
		if err := supervise(os.Args[2], os.Args[3], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "connect supervisor:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:], os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
}
