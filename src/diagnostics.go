package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var proposedPin = regexp.MustCompile(`--servercert[ =]+(pin-sha256:[A-Za-z0-9+/]+={0,2})`)

func checkProfile(dir, name string) ([]byte, []string, error) {
	configPath := filepath.Join(dir, name+".conf")
	config, err := os.ReadFile(configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read profile: %w", err)
	}
	passwordPath := filepath.Join(dir, name+".password")
	password, err := os.ReadFile(passwordPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read password file: %w", err)
	}
	info, err := os.Stat(passwordPath)
	if err != nil {
		return nil, nil, fmt.Errorf("check password file: %w", err)
	}
	var warnings []string
	if info.Mode().Perm()&0077 != 0 {
		warnings = append(warnings, fmt.Sprintf("Password file is accessible to other users; run chmod 600 %q.", passwordPath))
	}
	if len(strings.TrimSpace(string(password))) == 0 {
		warnings = append(warnings, "Password file is empty; check whether this profile requires a password.")
	}
	hasServer := false
	for _, line := range strings.Split(string(config), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		option := strings.TrimLeft(line, "-")
		parts := strings.FieldsFunc(option, func(r rune) bool { return r == '=' || r == ' ' || r == '\t' })
		if len(parts) >= 2 && (parts[0] == "server" || parts[0] == "config") {
			hasServer = true
		}
	}
	if !hasServer {
		warnings = append(warnings, "No server or included config found; check that the VPN server is configured.")
	}
	return password, warnings, nil
}

type failureKind int

const (
	unknownFailure failureKind = iota
	networkFailure
	permanentFailure
)

func vpnFailureAdvice(log string) (string, failureKind) {
	lower := strings.ToLower(log)
	switch {
	case strings.Contains(lower, "certificate verify failed"),
		strings.Contains(lower, "certificate from vpn server"),
		strings.Contains(lower, "fingerprint(s) specified via --servercert"):
		advice := "Certificate verification failed. Verify the proposed pin with your VPN administrator through a separate trusted channel."
		if match := proposedPin.FindStringSubmatch(log); len(match) == 2 {
			advice += "\nAfter verification, add to the profile:\nservercert=" + match[1]
		} else {
			advice += "\nCheck the OpenConnect log for the proposed pin."
		}
		return advice + "\nNever replace an existing pin without verifying the change.", permanentFailure
	case strings.Contains(lower, "user input required in non-interactive mode"):
		return "Additional authentication input is required. This app currently supports non-interactive authentication only.", permanentFailure
	case strings.Contains(lower, "authentication failed"),
		strings.Contains(lower, "login failed"),
		strings.Contains(lower, "failed to complete authentication"):
		return "Authentication failed. Check your credentials and whether the VPN requires interactive authentication.", permanentFailure
	case strings.Contains(lower, "sudo:"):
		return "Sudo authorization failed. Check your sudo permissions and SUDO_ASKPASS configuration.", permanentFailure
	case strings.Contains(lower, "getaddrinfo failed"),
		strings.Contains(lower, "could not resolve"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "connection timed out"),
		strings.Contains(lower, "connection refused"):
		return "Network connection failed. Check DNS, connectivity, and the VPN server address.", networkFailure
	default:
		return "Check the OpenConnect log for details.", unknownFailure
	}
}
