# Security Policy

## Security Model

`handline` exposes files, login shells, and `code-server` to your own devices over Tailscale. Every endpoint sits behind `internal/gate`, which requires:

- Tailscale WireGuard peer identity verified via the local Tailscale daemon (`WhoIs`) belonging to the same user account, without tags or node sharing.
- Explicit per-device approval recorded by stable node ID in `~/.handline/devices.json` (mode `0600`, strict ownership and ancestor directory checks; any parse or permission error fails closed).
- Exact client and browser-origin checks (`X-IDE-Client: 1`, `<label>.localhost`, `Origin` / `Sec-Fetch-Site`).
- Periodic re-verification of long-lived HTTP and WebSocket connections, plus immediate cancellation on `handline devices remove`.

See [docs/host-service.md](docs/host-service.md) for the complete trust boundary specification.

## Reporting a Vulnerability

Please do not open a public GitHub issue for security vulnerabilities.

Instead, report vulnerabilities privately through GitHub Security Advisories:

https://github.com/handline-sh/handline/security/advisories/new

Include a clear description of the issue, affected version or commit, reproduction steps, and potential impact. We will acknowledge receipt and coordinate a fix before public disclosure.
