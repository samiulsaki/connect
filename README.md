# connect

A Go terminal interface for OpenConnect VPN profiles and SSH SOCKS proxies.
It uses [tcell](https://github.com/gdamore/tcell) for its k9s-inspired
interface. VPN connections require OpenConnect and sudo; proxy sessions
require OpenSSH and Firefox.

## Profiles

For each profile, create these files in `~/.config/openconnect/`:

- `NAME.conf`: OpenConnect configuration, including the server and user.
- `NAME.password`: the VPN password, readable only by your user.

Configure certificate trust in the profile. For a certificate pin, verify the
pin with your VPN administrator through a separate trusted channel before
adding `servercert=pin-sha256:...` to the configuration. Never commit profile
credentials to this project.

The password file is passed to OpenConnect on standard input. Authentication
flows that need additional interactive input are not supported.

## Running

The `connect` command in `~/.local/bin` is a symlink to `bin/connect` in this
directory. Ensure `~/.local/bin` is on your `PATH`.

The program uses `sudo -A` to start a privileged connection supervisor.
Configure a trusted `SUDO_ASKPASS` helper, or authenticate sudo in the same
terminal before starting. Disconnecting uses the existing supervisor and does
not require another sudo prompt. Sudo policy must permit running the connect
executable as root.

```sh
connect       # Select a profile
connect work  # Start the work profile immediately
connect --help
```

Use Tab to switch between VPN and Proxy. In VPN, use the arrow keys or `j`/`k`
to select a profile and Enter to start or stop it. Press `q` to stop active
connections and quit. If disconnecting fails, the interface stays open and
displays the error.

## SSH SOCKS proxy

On the Proxy tab, press `n` or Enter to create a session. Enter an SSH host
(such as `user@host` or an SSH config alias), then an optional full HTTP or
HTTPS URL. Leave the URL blank for an empty tab. Enter stops an active session.
One proxy can run independently alongside a VPN connection; VPN profiles are
not required to use it. Press Esc to cancel the input form before quitting.

Connect starts `ssh` as your user with dynamic forwarding on a free
`127.0.0.1` port, waits for the tunnel, and opens an isolated temporary Firefox
profile using SOCKS v5 and remote DNS. It searches for `firefox` on `PATH`,
then `/Applications/Firefox.app/Contents/MacOS/firefox`. The temporary profile
does not contain your normal bookmarks, extensions, or sessions. The proxy
applies to that Firefox profile, not your whole system; localhost is excluded.

SSH uses your existing configuration and agent with `BatchMode=yes`: password,
key-passphrase, and host-key approval prompts cannot be answered inside
Connect. Set up an unlocked key and verify the host key through a trusted
channel before connecting. Errors appear in the proxy log. The SSH host must
be able to reach the destination, and may itself require the VPN. SSH encrypts
traffic to that host; HTTP traffic from the host to the destination is not
encrypted by the tunnel.

Closing the isolated Firefox session stops the tunnel. Stopping the proxy or
quitting Connect closes both processes and removes the temporary profile. A
forced termination or power loss can leave processes or temporary files behind.

## Development

Go is required to build and test. After editing [`main.go`](./src/main.go),
rebuild the executable for changes to take effect:

```sh
go test -race ./...
go build -o bin/connect ./src
```

Connecting to a real VPN requires valid profiles, certificate trust, and sudo
authorization. The tests simulate OpenConnect, SSH, and Firefox; they do not
connect to a VPN or SSH server.
