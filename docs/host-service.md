# The host service and how the app reaches it

`handline` is one program on the user's computer. It gives the user's own
devices files, terminals and the IDE. There is no password: getting past its
checks is equal to a shell as the user, so this file is the contract for who
gets past.

    app: web view, URLSession
      -> the app's SOCKS proxy on 127.0.0.1 (username and password)
      -> forwarder, in the app's process, no listening port (core/tn)
      -> tailnet, plain HTTP inside WireGuard
      -> <computer's tailnet IPv4>:8790, `handline serve`
           /__gate/v1/...      the gate itself
           /__ide/v1/...       files (files/API.md)
           /__ide/term/v1/...  terminals (term/API.md), by unix socket
                               to `handline term`, a process of its own
           everything else     code-server, by unix socket, --auth none

## Addresses in the app

Each computer has an origin of its own: `http://<label>.localhost`, port 80,
where `<label>` is its Tailscale stable node ID in lower case. Nothing listens
there. The web view and URLSession send every `localhost` name to the app's
SOCKS proxy, and the proxy hands `<label>.localhost:80` to the forwarder
instead of dialling. `localhost` is in `WKAppBoundDomains`, and WebKit treats
these names as a secure context, so VS Code gets service workers and the
clipboard. Tried on an iPad, 2026-12-17.

Why not a listener on localhost:8791, as in the first trial: every app on the
device could connect to it, so it needed a token in a cookie, and WebKit sends
cookies to any port of a host, and to `[::1]` too. And all computers shared one
origin: a service worker or storage from one was alive on the page of another.

Forwarder rules:

- Serves only labels the app has registered with a tailnet address. Any other
  `localhost` name, or port, is refused by the proxy and nothing is dialled.
  Registering is idempotent and says only "label -> address", so switching
  computers has no order to get wrong.
- Refuses (403, nothing dialled) a request whose `Host` is not exactly the
  label's name, whose `Origin`, if present, is not `http://` + `Host`, or whose
  `Sec-Fetch-Site`, if present, is neither `same-origin` nor `none`.
- Dials a label's address only while the node says that address belongs to the
  node with that stable ID, asked before every new connection. Connections are
  kept per label, never shared between two. So an address that has moved to
  another machine, or another account signed in since, gets nothing.
- Answers for the computer, with an empty body, only when it has no answer:
  502 when no connection was made, so the computer never saw the request; 504
  when the connection failed later, so it may have acted on it. The app treats
  a 504 to a save as "not known whether it was saved".
- Sets `X-IDE-Client: 1` itself, whatever the client sent.
- Survives a freeze as the proxy does: old connections reset, patient dials.
- After iOS killed the proxy's listener, another app may have been on its port
  and been told the password. So every new listener gets a new password, on the
  old port or not, and the check that the listener is alive asks whether this
  process's own accept loop got the connection, not whether someone did.
- Logs no URL, header, cookie or text from an upstream's answer: errors are
  mapped to a few fixed words.

## The gate

Every request passes all checks, in this order, or is refused:

1. The source is a tailnet address, and not this computer.
2. Tailscale says the node belongs to the same user as this computer, is not
   tagged and not shared in. If this computer is tagged, everyone is refused.
   Any error asking is a refusal.
3. Exactly one `X-IDE-Client: 1`, in that spelling. Other spellings (`_` for
   `-`) are refused, not read.
4. `Host` is `<label>.localhost`, with or without `:80`; `Origin`, if present,
   is `http://` + `Host`; `Sec-Fetch-Site`, if present, is `same-origin` or
   `none`.
5. The node is **approved** on this computer (below).

A refusal at 1 to 4 is a bare 403. `OPTIONS *` is refused like the rest, and
so is any request-target that is not a path (absolute-form, CONNECT). At 5
the answer is 403 with `{"error":"needs_approval","message":"…","device":"…"}`,
and the node is put on the waiting list. `device` is the name the node waits
under, as `handline devices allow` will ask about it ("Allow <device>?"): the
node's own Tailscale name, cleaned, so it says nothing about this computer.
It is left out when the node could not be listed. Rule 2 also refuses a node whose stable ID is
this computer's, and everyone while this computer has no node ID or user.

Answers from Tailscale are kept 5 s at most. Every request or WebSocket still
open is checked again, approval included, every 30 s, and ended at a clear
"no": another node at the address, no node at all, another user, tagged,
shared in, this computer tagged, or not approved. Ended means the
connection is closed, mid-answer if need be. A lookup that fails does not
end what is open, but lets nothing new in; what this computer knows by itself
(not approved any more) counts whether or not the lookup works.

What passes has `X-IDE-Client` and the identity headers (`Tailscale-*`,
`X-Forwarded-*`, `Forwarded`, `X-Real-IP`, in any spelling) removed. Other
paths under `/__ide` than the two APIs are 404, never passed on.

### Approval

Without it, any program on any of the user's machines (a VPS, a laptop with a
bad package) could open a shell here, since they all are "the same user". The
app has a Tailscale node of its own, so approving that node approves the app
and not the other apps on the phone.

- `handline up` waits for the first device and asks for it in the terminal.
- Later ones: `handline devices allow`, which the app tells people to run: with
  one device waiting it asks "Allow <name>? [Y/n]", with none it waits for
  one, with several it lists them. Without a terminal it never approves; it
  prints the full command with the node ID instead.
- `handline devices` lists approved and waiting ones, `handline devices
  allow <name|id>` and `handline devices remove <name|id>`. Both work at once,
  without a restart; removing also ends what is open.
- Kept by stable node ID in `devices.json` (0600), written to a new file
  and renamed over the old one. It is read again when it changes, so an edit
  by hand counts too. One that cannot be read (corrupt, cut short, a link,
  writable by others) approves nobody, and is not written over. The waiting
  list is in memory, 32 at most, oldest dropped, names shown with control
  and formatting characters removed. `allow` takes only a node on the
  waiting list, so it needs `serve` running; `remove` works without it.

### Gate API

Under `/__gate/v1`, JSON, `Cache-Control: no-store`, never passed on:

- `GET /hello`: `{"ok":true,"name":"<host name>","version":"…","files":true,
  "terminal":true,"ide":"ready|missing|starting|failed"}`. `terminal` is
  whether `handline term` answers. `ide` is `ready` also while code-server has
  not been started yet: the first request starts it.

## Processes

- `handline serve`: the gate and the files; starts code-server when the IDE is
  first asked for, and starts it again if it dies. A shared folder's root
  id in the file API depends on its own path only, so it never passes to
  another folder; the app keeps unsaved drafts by it. Listens only on the
  computer's own tailnet IPv4, waits for Tailscale when it is not up yet, and
  moves when the address changes.
  While Tailscale is down the listener stays, so that everything goes on by
  itself when it is back; nothing gets through meanwhile, and
  `handline status` says that instead of "tailnet only".
- `handline term`: holds the shells, so that restarting `serve` for an update
  does not end them. Reached over a unix socket, 0600 in a 0700 folder; another
  process of the same user could run a shell anyway. `/healthz` on the socket
  says how many shells run, its pid and its version.
- State in `~/.handline` (0700), or `HANDLINE_HOME`: `config.json` (folders, port,
  code-server's path), `devices.json`, sockets (`serve.sock` for the
  commands, `term.sock`, `ide.sock`, all 0600, peers checked to be this
  user), lock files, `logs/`, and code-server's own settings, extensions
  and data in `code-server/`. A folder that is a link, belongs to someone
  else, may be changed by others, or sits in a parent others may change
  (unless sticky, as /tmp) is refused. Unix socket paths have a limit of
  about 104 bytes on macOS; a longer one is refused.
- code-server runs with `--auth none` on `ide.sock` (`--socket-mode 600`,
  checked before use), its own config file and XDG folders, no telemetry,
  no update check, and chat/AI features off in its default settings. The
  IDE opens what `?folder=` names, as code-server does. Logs say reasons
  only: no URLs, cookies, file or folder names, node names or terminal
  content. Two exceptions, both 0600 and only on this computer:
  `logs/code-server.log` is code-server's own output, and a start that fails
  over a path in the configuration names it, since the user has to fix it.

If code-server is not installed, the IDE answers 503 `ide_missing`; files and
terminals work without it. So does a computer without ripgrep, minus search.
While it starts (60 s at most) a request waits; then 503 `ide_starting`, or
`ide_failed` for 5 s after a failed start, after which the next request
tries again.

## `handline status`

Says whether `serve` runs, its address, Tailscale, the shells, the IDE, the
folders and the devices. If this computer is tagged it says that nobody gets
in and what to do about it (`tagged` in the status JSON). `serve` asks
Tailscale for this, and asks once more after a moment when the question
fails, so that one bad answer is not shown as an outage; Tailscale's own
"not running" counts at once.

`status`, the lists of `devices` and `folders`, `devices allow` and `remove`,
`down` and `uninstall` make no state folder: where there is none, they
answer as for an empty one. Only `serve`, `term`, `up` and
`folders add` and `remove` make it, and `up` only once it knows that it can
install.

## Installing: `handline up`, `down`, `uninstall`

No sudo: everything runs as the user. `serve` and `term` are background
services of their own, named from one constant (`serviceLabel`, next to the
program's name):

- macOS: LaunchAgents `handline.serve` and `handline.term` in
  `~/Library/LaunchAgents`, loaded with `launchctl bootstrap gui/<uid>`;
  `RunAtLoad` and `KeepAlive` (started at login, restarted 10 s after it
  ends), `Umask` 077, logs in `logs/serve.log` and `logs/term.log`.
- Linux: systemd user units `handline-serve.service` and `handline-term.service`
  in `~/.config/systemd/user`, `Restart=always` after 5 s,
  `WantedBy=default.target`. Without lingering the user's manager, and the
  service and its shells, stop at logout; `up` says so and names `loginctl
  enable-linger`, and does not run it. This comes last, below the status, so
  that it is not missed; with lingering on it says nothing.
  Where `systemctl` is there but reaches no systemd of the user's, `up`
  installs nothing and says what to do: after `su` or `sudo`, log in as the
  user directly; where systemd is not running at all (a container), run
  `handline serve` by hand.

Why `term` is a service of its own and not a process `serve` starts: a
restart of `serve` ends its process group under launchd (`kickstart -k`) and
its whole cgroup under systemd, and a `term` started by `serve` would go too,
with the shells. Started by the manager with `--managed`, `serve` does not
start `term`, and either one waits for an instance that runs already (one
started by hand or by an earlier version) to stop, instead of exiting and
being restarted every few seconds.

The services run the program by the path a package manager links
(`$(brew --prefix)/bin/handline`, or `handline` on PATH when it is this program),
not the versioned one it resolves to, so an upgrade does not break them; a
versioned path with no such link, or a program in a temporary folder, is
refused. Their environment is set, not copied: PATH is the folders of
`handline`, `code-server` and `rg` as found at `up`, Homebrew's and
`~/.local/bin` if they exist, then the system's, leaving out folders others
may change; `HANDLINE_HOME` when it is not the default. `term` gets the system
PATH only: its shells take PATH from their profile, and a definition that
does not change need not be reloaded, which would end them.

`handline up` is safe to run again, and is how an update is applied:

1. Says what it will do: the background service, only your own approved
   devices, that such a device can do what the user can (the folders limit
   the app's Files, not the terminal or VS Code), how to remove it.
2. Says what is wrong with Tailscale, if anything: not installed, not
   running, signed out, waiting for the admin, or this computer tagged
   (then nobody can connect). The service is installed anyway and waits.
3. Asks for the folders, the first time only (Enter: the home folder).
4. Writes the definitions; starts `term` and `serve`, or restarts `serve`
   on the program as it is now. A `term` of another version is restarted
   only if no shell is open; otherwise it is left and `up` says so, and
   `up --restart-terminal` replaces it, naming the shells that end. One that
   runs but does not answer may hold shells, so it is left the same way.
5. Says if port 8790 is taken by another program, and, on macOS, which of
   the folders (and the guarded folders inside them that people keep work
   in: Desktop, Documents, Downloads and iCloud Drive, `Library/Mobile
   Documents`) `serve` cannot read for lack of Full Disk Access, with where
   to give it. Only if it happens. Mail, Messages and Safari are not looked
   at: nobody needs them here, and with the home folder as the default
   everyone would be told to give Full Disk Access for them.
   Looking at a folder can make macOS ask, on the computer's screen,
   whether handline may read it, and the look waits for the answer. Once one
   look has taken over 2 s, status says which folder (`asking` in the
   status JSON, an `Asking:` line in `handline status`), and `up`, if that is
   still so when it stops waiting for `serve` to settle, says macOS is
   asking and to answer there. Meanwhile the app's `/roots` says
   `"pending": true` (files/API.md), with the folders that can be
   read listed as usual. It goes away when answered: allowed, it says
   nothing more; refused, the folder is listed as blocked.
   Only one look at a folder runs at a time: changing the folders while
   macOS holds one does not start another at it, and a folder added
   meanwhile is looked at at once. A folder removed meanwhile is not
   named, and its answer does not count.
6. With no device approved yet, waits for one and asks "Allow <name>?
   [Y/n]". Ctrl-C stops waiting and leaves the service running.
7. Prints the status, and on Linux without lingering how to turn it on.

Without a terminal, or with `--yes`: the default folders, and no device is
ever approved by itself.

`handline down` stops both services and keeps them from starting at login
(macOS: boots them out and removes the plists; Linux: `disable --now`). If
shells are open, or `term` runs but does not say, it says so and asks; without
a terminal it needs `--yes`. A definition whose job is not loaded is dealt with
the same way, since it would start at the next login. `handline uninstall` lists what it removes (the definitions and the
state folder, with its size), asks (or `--yes`), stops, and removes them. It
removes the state folder only if handline made it: Open writes the marker
`.handline-state` into a folder it creates, never into one that was there; a
folder without it, `~/.handline` included, is left, and said so. It also leaves the folder
while a `serve` or `term` started by hand still runs from it. The program
itself stays; `uninstall` says where it is, or, if Homebrew installed it, the
`brew` command that removes it.

The service manager is behind an interface; tests use a fake and never
run launchctl or systemctl.

## What stays for now

`host/start.sh`, code-server's password and Tailscale Serve keep working
unchanged, for a browser. The app does not open them any more: it connects
only to a computer that runs `handline`.
