# AGENTS.md

`handline` is the Go host service for the Handline iPhone and iPad app. It runs on macOS and Linux, listens on the computer's Tailscale IP (`:8790`), and serves files, persistent terminals, and `code-server` to explicitly approved devices of the same Tailscale user.

## Map

| Where | What |
|---|---|
| `cmd/handline` | Single CLI and background services (`handline serve`, `handline term`, `up`, `down`, `uninstall`, `status`, `devices`, `folders`); specified in `docs/host-service.md` |
| `internal/gate` | Tailnet identity verification, browser-origin checks, approval enforcement, periodic revocation |
| `internal/state` | `~/.handline` directory safety, `0600` atomic files, Unix socket ownership/peer-UID checks, `devices.json` and `config.json` |
| `files` | File browsing, fuzzy file/folder search, reading, and conflict-safe `PUT /file`; specified in `files/API.md` |
| `term` | Login shells on a PTY over WebSocket; specified in `term/API.md` |
| `internal/cookieauth` | Loopback/cookie auth helpers used by service unit tests |
| `install.sh` | POSIX `sh` release installer with SHA-256 verification |

## Verification

```bash
go vet ./...
go test -race ./...
GOOS=linux go vet ./...
GOOS=darwin go vet ./...
shellcheck -s sh install.sh
```

## Invariants

- Change `docs/host-service.md`, `files/API.md`, or `term/API.md` before changing the corresponding behavior.
- Access to `handline` is equivalent to a shell. All admission checks live in `internal/gate` as pure functions; every new route goes behind it. Unreadable or unsafe `devices.json` approves nobody.
- Never log terminal content, titles, paths, file contents, or passwords.
- `handline up` does not restart `handline term` while shells are open unless `--restart-terminal` is passed.
- Keep all code, comments, docs, and commit messages in English.
