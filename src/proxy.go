package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

func validateProxyInput(server, target string) error {
	if server == "" || strings.HasPrefix(server, "-") || strings.ContainsFunc(server, unicode.IsSpace) {
		return errors.New("enter an SSH host or user@host without spaces")
	}
	if target != "" {
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return errors.New("enter a full http:// or https:// URL, or leave it blank")
		}
	}
	return nil
}

func firefoxExecutable() (string, error) {
	if path, err := exec.LookPath("firefox"); err == nil {
		return path, nil
	}
	const macFirefox = "/Applications/Firefox.app/Contents/MacOS/firefox"
	if info, err := os.Stat(macFirefox); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
		return macFirefox, nil
	}
	return "", errors.New("Firefox executable not found on PATH or in /Applications")
}

// stopProxyProcess waits for the process so its temporary profile can be removed safely.
func stopProxyProcess(cmd *exec.Cmd, done <-chan error) error {
	signalErr := cmd.Process.Signal(syscall.SIGTERM)
	if errors.Is(signalErr, os.ErrProcessDone) {
		signalErr = nil
	}
	if signalErr != nil {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.Join(fmt.Errorf("signal %s: %w", cmd.Path, signalErr), fmt.Errorf("kill %s (PID %d): %w", cmd.Path, cmd.Process.Pid, err))
		}
	}
	select {
	case <-done:
		if signalErr != nil {
			return fmt.Errorf("signal %s: %w", cmd.Path, signalErr)
		}
		return nil
	case <-time.After(3 * time.Second):
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("stop %s: %w", cmd.Path, err)
		}
		<-done
		if signalErr != nil {
			return fmt.Errorf("signal %s: %w", cmd.Path, signalErr)
		}
		return nil
	}
}

func runProxy(server, target string, stop <-chan struct{}, output io.Writer, ready func(int)) (result error) {
	if err := validateProxyInput(server, target); err != nil {
		return err
	}
	firefox, err := firefoxExecutable()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "connect-proxy-")
	if err != nil {
		return fmt.Errorf("create temporary Firefox profile: %w", err)
	}
	cleanupOK := true
	defer func() {
		if !cleanupOK {
			result = errors.Join(result, fmt.Errorf("temporary profile retained at %s; check proxy processes manually", dir))
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, fmt.Errorf("remove temporary profile %s: %w", dir, err))
		}
	}()
	stopProcess := func(cmd *exec.Cmd, done <-chan error) error {
		err := stopProxyProcess(cmd, done)
		if err != nil {
			cleanupOK = false
		}
		return err
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("choose local proxy port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return fmt.Errorf("release local proxy port: %w", err)
	}
	prefs := fmt.Sprintf("user_pref(\"network.proxy.type\", 1);\n"+
		"user_pref(\"network.proxy.socks\", \"127.0.0.1\");\n"+
		"user_pref(\"network.proxy.socks_port\", %d);\n"+
		"user_pref(\"network.proxy.socks_version\", 5);\n"+
		"user_pref(\"network.proxy.socks_remote_dns\", true);\n"+
		"user_pref(\"network.proxy.no_proxies_on\", \"localhost, 127.0.0.1\");\n", port)
	if err := os.WriteFile(filepath.Join(dir, "user.js"), []byte(prefs), 0600); err != nil {
		return fmt.Errorf("configure Firefox profile: %w", err)
	}
	socket := filepath.Join(dir, "ssh-control")
	ssh := exec.Command("ssh", "-N", "-M", "-S", socket,
		"-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-o", "ControlPersist=no", "-o", "ForkAfterAuthentication=no",
		"-D", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), "--", server)
	ssh.Stdout, ssh.Stderr = output, output
	if err := ssh.Start(); err != nil {
		return fmt.Errorf("start SSH: %w", err)
	}
	sshDone := make(chan error, 1)
	go func() { sshDone <- ssh.Wait() }()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case <-stop:
			return stopProcess(ssh, sshDone)
		case err := <-sshDone:
			if err == nil {
				err = errors.New("SSH exited before the tunnel was ready")
			}
			return fmt.Errorf("SSH tunnel failed: %w", err)
		case <-timeout.C:
			return errors.Join(errors.New("timed out waiting for the SSH tunnel"), stopProcess(ssh, sshDone))
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			check := exec.CommandContext(ctx, "ssh", "-S", socket, "-O", "check", "--", server)
			err := check.Run()
			cancel()
			if err != nil {
				continue
			}
		}
		break
	}

	if target == "" {
		target = "about:blank"
	}
	browser := exec.Command(firefox, "--no-remote", "--profile", dir, target)
	browser.Stdout, browser.Stderr = output, output
	if err := browser.Start(); err != nil {
		return errors.Join(fmt.Errorf("start Firefox: %w", err), stopProcess(ssh, sshDone))
	}
	browserDone := make(chan error, 1)
	go func() { browserDone <- browser.Wait() }()
	ready(port)
	select {
	case <-stop:
		return errors.Join(stopProcess(browser, browserDone), stopProcess(ssh, sshDone))
	case err := <-browserDone:
		if err != nil {
			err = fmt.Errorf("Firefox exited: %w", err)
		}
		return errors.Join(err, stopProcess(ssh, sshDone))
	case err := <-sshDone:
		if err == nil {
			err = errors.New("SSH exited unexpectedly")
		}
		return errors.Join(fmt.Errorf("SSH tunnel exited: %w", err), stopProcess(browser, browserDone))
	}
}
