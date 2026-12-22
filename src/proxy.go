package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const proxyPort = 1080

func validateProxyInput(server string) error {
	if server == "" || strings.HasPrefix(server, "-") || strings.ContainsFunc(server, unicode.IsSpace) {
		return errors.New("enter an SSH host or user@host without spaces")
	}
	return nil
}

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

func runProxy(server string, stop <-chan struct{}, output io.Writer, ready func(int)) (result error) {
	if err := validateProxyInput(server); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "connect-proxy-")
	if err != nil {
		return fmt.Errorf("create temporary SSH control directory: %w", err)
	}
	cleanupOK := true
	defer func() {
		if !cleanupOK {
			result = errors.Join(result, fmt.Errorf("temporary SSH control directory retained at %s; check proxy processes manually", dir))
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, fmt.Errorf("remove temporary SSH control directory %s: %w", dir, err))
		}
	}()
	stopProcess := func(cmd *exec.Cmd, done <-chan error) error {
		err := stopProxyProcess(cmd, done)
		if err != nil {
			cleanupOK = false
		}
		return err
	}

	socket := filepath.Join(dir, "ssh-control")
	ssh := exec.Command("ssh", "-N", "-M", "-S", socket,
		"-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-o", "ControlPersist=no", "-o", "ForkAfterAuthentication=no",
		"-D", net.JoinHostPort("127.0.0.1", strconv.Itoa(proxyPort)), "--", server)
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

	ready(proxyPort)
	select {
	case <-stop:
		return stopProcess(ssh, sshDone)
	case err := <-sshDone:
		if err == nil {
			err = errors.New("SSH exited unexpectedly")
		}
		return fmt.Errorf("SSH tunnel exited: %w", err)
	}
}
