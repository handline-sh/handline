<p align="center">
  <img src="docs/brand/handline-icon.svg" width="96" height="96" alt="Handline" />
</p>

<h1 align="center">Handline</h1>

<p align="center">
  Host service for the Handline iPhone and iPad app over Tailscale.
</p>

`handline` runs on your Mac or Linux computer, listens only on your Tailscale network, and gives your approved devices access to files, persistent terminals, and VS Code (`code-server`) without passwords or open public ports.

## Requirements

- **Tailscale** installed and signed in on your computer.
- **ripgrep** (`rg`, optional) for fast file and folder search.
- **code-server** (optional) for the browser-based VS Code IDE; Files and Terminal work without it. `handline ide install` (or the prompt during `handline up`) installs the latest official standalone `code-server` release into `~/.handline/ide` directly from GitHub Releases with SHA-256 verification, avoiding Homebrew's deprecated `code-server` formula; `handline ide upgrade` updates it later.

## Install

### macOS (Homebrew)

```bash
brew install handline-sh/tap/handline
handline up
```

### Linux

```bash
curl -fsSL https://raw.githubusercontent.com/handline-sh/handline/main/install.sh | sh
handline up
```

You can inspect `install.sh` before running it, or install a specific release tag:

```bash
curl -fsSLO https://raw.githubusercontent.com/handline-sh/handline/main/install.sh
sh install.sh --version v0.1.0-rc.1
```

### From source

```bash
go install github.com/handline-sh/handline/cmd/handline@latest
handline up
```

## Usage

```bash
handline up                       # install and start the background services
handline up --restart-terminal    # restart the terminal service too (ends open shells)
handline status                   # show service status, folders, and approved devices
handline devices                  # list approved and waiting devices
handline devices allow [device]   # approve a waiting device
handline devices remove <device>  # revoke a device and close its open sessions
handline folders                  # list shared folders
handline folders add <path>       # share another folder
handline folders remove <path>    # stop sharing a folder
handline ide                      # show which code-server handline uses
handline ide install              # install the latest official code-server into ~/.handline/ide
handline ide install --version <tag>  # install a specific release tag
handline ide upgrade              # update handline's code-server to the latest release
handline down                     # stop the services (keeps settings and approved devices)
handline uninstall                # stop and remove services and ~/.handline state
```

## Security model

Access to `handline` is equivalent to a shell as your user, so every request must pass all gate checks:

1. Arrives over Tailscale from another node on the tailnet.
2. Tailscale LocalAPI confirms the peer belongs to the same user, is not tagged, and is not shared in (tagged hosts refuse everyone).
3. Carries exact client and origin headers (`X-IDE-Client: 1`, `<label>.localhost`, same-origin/none).
4. The peer's stable Tailscale node ID is explicitly approved in `~/.handline/devices.json` (`0600`). Unreadable or unsafe approval state fails closed and approves nobody.

Open connections and WebSockets are rechecked periodically and closed immediately when a device is revoked.

See [docs/host-service.md](docs/host-service.md), [files/API.md](files/API.md), [term/API.md](term/API.md), and [SECURITY.md](SECURITY.md) for the full contracts.

## Development

```bash
go vet ./...
go test -race ./...
GOOS=linux go vet ./...
shellcheck -s sh install.sh
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
