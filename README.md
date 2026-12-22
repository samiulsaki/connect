# connect

A Go terminal interface for OpenConnect VPN profiles and SSH SOCKS proxies. It uses [tcell](https://github.com/gdamore/tcell) for its k9s-inspired interface. VPN connections require OpenConnect and sudo; proxy sessions require OpenSSH.

## Profiles

For each profile, create these files in `~/.config/openconnect/`:

- `NAME.conf`: OpenConnect configuration, including the server, user, and certificate trust settings.
- `NAME.password`: the VPN password, readable only by your user.

For example, `~/.config/openconnect/work.conf` could contain:

```ini
server=vpn.example.com
user=your-username
servercert=pin-sha256:YOUR_VERIFIED_CERTIFICATE_PIN
```

Put the password alone in `~/.config/openconnect/work.password`:

```text
YOUR_VPN_PASSWORD
```

Replace the example values with your own, then restrict access to the password:

```sh
chmod 600 ~/.config/openconnect/work.password
```

Configure certificate trust in the profile. For a certificate pin, verify the pin with your VPN administrator through a separate trusted channel before adding `servercert=pin-sha256:...` to the configuration. Never commit profile credentials to this project.

The password file is passed to OpenConnect on standard input. Authentication flows that need additional interactive input, such as an MFA prompt, are not supported. Connect runs OpenConnect in non-interactive mode and reports when additional input is required.

Before connecting, Connect checks the profile and password file and shows warnings in the VPN log. Certificate errors include manual pin setup guidance; the app never changes or automatically trusts a pin. Use `[` and `]` to scroll the VPN log.

## Running

The `connect` command in `~/.local/bin` is a symlink to `bin/connect` in this directory. Ensure `~/.local/bin` is on your `PATH`.

The program uses `sudo -A` to start a privileged connection supervisor. Configure a trusted `SUDO_ASKPASS` helper, or authenticate sudo in the same terminal before starting. Disconnecting uses the existing supervisor and does not require another sudo prompt. Sudo policy must permit running the connect executable as root.

```sh
connect       # Select a profile
connect work  # Start the work profile immediately
connect --help
```

Use Tab to switch between VPN and Proxy. In VPN, use the arrow keys or `j`/`k` to select a profile and Enter to start or stop it.

Connect terminals for the same macOS user share VPN status and permit only one Connect-managed VPN at a time. Selecting a different profile asks for confirmation, then stops the existing VPN and waits for it to exit before starting the new one. If it cannot stop, the new profile is not started. An already-connected profile passed on the command line is shown without stopping it. Status updates may take a second to appear in other terminals.

The terminal that started a VPN owns it: `q` there disconnects it; `q` in an observing terminal leaves it running. Enter on the connected profile can request its disconnection from another terminal. If disconnecting fails, the owning interface stays open and displays the error. A lock also prevents a new Connect-managed VPN while a previous VPN process is still shutting down after its terminal or supervisor exits unexpectedly. In that case status may be unavailable until the old process exits. `connected` means OpenConnect reported that it configured the tunnel; it is not an independent connectivity check.

This coordination does not control VPNs started outside Connect, by another macOS user, or by older Connect versions. Close older Connect sessions before using this feature. Do not configure OpenConnect's `background` option in profiles; Connect must supervise the foreground VPN process.

Press `r` on the VPN tab to enable or disable app-level automatic reconnect for the current session (off by default). After an established connection exits unexpectedly, Connect retries at most three times with increasing delays; subsequent retries require a recognized network failure. Certificate, authentication, and sudo failures are not retried. Press Enter or `r` to cancel a pending retry. OpenConnect also has its own in-process reconnect behavior, controlled by its `reconnect-timeout` option.

### How VPN sessions coordinate

Connect keeps coordination files in `~/.config/openconnect/.connect-runtime/`. The directory must be owned by the current user and inaccessible to other users (normally mode `0700`). Each Connect terminal uses:

- `owner.lock`: the terminal starting a VPN takes an exclusive, non-blocking OS file lock and holds it until its supervisor exits. Other terminals cannot start a second Connect-managed VPN while that lock is held.
- `vpn.sock`: the owning terminal serves local JSON status and stop requests over a Unix socket. It keeps the profile name, a random session ID, and the `starting`, `connected`, or `stopping` state in memory; no password is sent over this socket. Other terminals poll it approximately once per second. `connected` is inferred from OpenConnect's `Configured as` log message, not from a separate network health check.
- `vpn.guard`: the privileged supervisor locks this file before starting OpenConnect and passes its open descriptor to the child. If the terminal or supervisor dies, the guard remains locked while an inherited descriptor is still open, preventing a new managed VPN from starting prematurely. 

On a confirmed profile switch, the requesting terminal sends a stop request with the current session ID, so a stale request cannot stop a replacement session. It waits up to 15 seconds for the previous owner and guard to release, then attempts to acquire ownership for the new profile. If stopping fails, times out, or another session takes ownership first, the switch fails rather than starting another VPN.

The OS releases locks when their last associated descriptors close; the `owner.lock` and `vpn.guard` files can remain on disk without indicating an active connection. If the socket is unavailable, Connect checks the locks and reports unavailable status when either is held. Do not remove or replace the coordination files while Connect is running: a replacement file would not share the old file's lock. The implementation is in [`coordination.go`](./src/coordination.go) and [`supervisor.go`](./src/supervisor.go).

## SSH SOCKS proxy (WIP - Does not really work as intended)

On the Proxy tab, press `n` or Enter, enter an SSH host (such as `netadmin@host` or an SSH config alias), and press Enter to start the tunnel. Press Esc to cancel the input form. One proxy can run independently alongside a VPN connection; VPN profiles are not required to use it.

Connect starts `ssh` as your user with SOCKS5 forwarding on `127.0.0.1:1080` and displays the address. It does not open a browser. Configure the address in your browser once, then open any URL there while the proxy is running. If another process is using port `1080`, the tunnel fails to start and the SSH log shows the error.

For Firefox, open `about:preferences`, scroll to **Network Settings**, and click **Settings**. Select **Manual proxy configuration**, enter `127.0.0.1` as the **SOCKS Host** and `1080` as the port, and select **SOCKS v5**. Enable **Proxy DNS when using SOCKS v5** if shown, then click **OK**. The SOCKS address is a proxy setting, not a webpage.

**Connect does not configure or verify browser proxy settings.** Traffic or DNS may bypass the tunnel, including when a browser ignores the setting or falls back to a direct connection. Verify your browser's settings and routing before using sensitive sites. This uses the browser's normal settings and data, not an isolated profile, and does not change macOS proxy settings.

SSH uses your existing configuration and agent with `BatchMode=yes`: password, key-passphrase, and host-key approval prompts cannot be answered inside Connect. Set up an unlocked key and verify the host key through a trusted channel before connecting. Errors appear in the proxy log. The SSH host must be able to reach the destination, and may itself require the VPN. SSH encrypts traffic to that host; HTTP traffic from the host to the destination is not encrypted by the tunnel.

The tunnel stays open until you press Enter (or `n`) on the Proxy tab or quit Connect. Closing the browser does not stop it, and stopping the tunnel does not close the browser. Remove or restore your browser's manual proxy settings after stopping it. A forced termination or power loss can leave SSH processes or temporary control files behind.

## Development

Go is required to build and test. After editing [`main.go`](./src/main.go), rebuild the executable for changes to take effect:

```sh
go test -race ./...
go build -o bin/connect ./src
```

Connecting to a real VPN requires valid profiles, certificate trust, and sudo authorization. The tests simulate OpenConnect and SSH; they do not connect to a VPN or SSH server.
