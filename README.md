# connect

A Go terminal interface for starting and stopping OpenConnect VPN profiles.
It uses [tcell](https://github.com/gdamore/tcell) for its k9s-inspired
interface and requires OpenConnect and sudo.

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

Use the arrow keys to select a profile, Enter to start or stop it, and `q` to
disconnect and quit. If disconnecting fails, the interface stays open and
displays the error.

## Development

Go is required to build and test. After editing [`main.go`](./src/main.go),
rebuild the executable for changes to take effect:

```sh
go test -race ./...
go build -o bin/connect ./src
```

Connecting to a real VPN requires valid profiles, certificate trust, and sudo
authorization. The tests simulate OpenConnect and do not connect to a VPN.
