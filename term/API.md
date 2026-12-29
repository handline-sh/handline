# Terminal API

Served by `host/term` on 127.0.0.1 and published by Tailscale Serve under
`/__ide/term` on the same origin as code-server. All paths below start with
`/__ide/term/v1`, except `/healthz` and `POST /open-url`, which answer only
on the service's own socket and are never forwarded by Serve.

A session is a login shell in a pseudo-terminal on the computer. It lives in this
service, not in a connection: the app may be frozen, change networks or be
killed, and the shell goes on. It ends when the shell exits or a client
deletes it. All that the shell wrote is read first. A program it leaves
running does not hold the session open, and what that writes to the terminal
later is not read.

## Signing in

As in `host/files/API.md`: code-server's session cookie, plus the header
`X-IDE-Client: 1`, on every request including the WebSocket's. A request
with an `Origin` header is refused (403 `forbidden`): browsers always send
one on a WebSocket and cannot set the client header, so no web page can open
a shell. While a WebSocket is open the service asks code-server again every
60 s; a clear "no" closes it with 4401. An error asking does not.

Under `handline` (docs/host-service.md) the service is `handline term` on a unix
socket (0600, in a 0700 folder, peers checked to be the same user), behind
`handline serve`'s gate. There is no session: the gate has let the request in,
checked `X-IDE-Client` itself and removed it, and it checks what is open
again every 30 s, ending it at a clear "no" by closing the connection
(there is no 4401 then). The `Origin` refusal holds as written.

These refusals, and a bad parameter, are answered before the WebSocket
upgrade, as HTTP errors. A WebSocket to a session that does not exist (or
no longer) opens and is closed with 4404.

## Errors

JSON `{"error": "<code>", "message": "<English text>"}`: 400 `bad_request`,
401 `signed_out`, 403 `forbidden`, 404 `not_found`, 409 `too_many` (16
running sessions at most), 429 `rate_limited`, 502 `host_error`.

## Sessions

`GET /sessions` gives `{"sessions": [Session]}`, oldest first.

`POST /sessions` with JSON `{"cwd": "/abs/folder", "cols": 80, "rows": 24}`
gives 201 and a Session. `cwd` is optional, the home folder by default; a
folder that does not exist is 400.

`DELETE /sessions/ID` hangs up the shell (SIGHUP to its process group and
the terminal's foreground one, SIGKILL 3 s later to what is left of them)
and gives 204. It leaves the list at once. Background jobs in groups of
their own are not killed.

Session: `{"id": "…", "title": "zsh", "cwd": "/Users/me", "created": "…", "lastOutput": "…", "cols": 80, "rows": 24, "running": true, "exitCode": null, "clients": 1, "foreground": "vim"}`
`title` is what the program set with OSC 0/2, else the shell's name.
`foreground` is the name of the terminal's foreground process, else "".
`cwd` is the shell's current folder when it can be found, else where it
started. An ended session stays for 10 minutes with `running` false, so that
its last output can be read; at most the 16 that ended last are kept.

## Opening URLs in the app

`POST /open-url` is on the service's own socket only, outside
`/__ide/term/v1`, so a web page or a proxied remote request cannot reach
it. It is what `handline open-url <url>` calls from a shell started by
`handline term`, with that shell's `HANDLINE_TERM_SESSION` naming its
session. Any request with an `Origin` or `X-IDE-Client` header is refused
(403 `forbidden`). The body is JSON
`{"session":"<32 lowercase hex>","url":"https://…"}`, at most 8 KiB and no
other fields; `url` is 1 to 4096 bytes, `http` or `https` with a host, and
has no control characters or whitespace. Answers: 200
`{"delivered":true|false}`, 400 `bad_request`, 404 `not_found`, 405 for
anything but POST, 429 `rate_limited` after 5 requests per session in 10 s.
`delivered` is true when the URL was queued for at least one attached
client, false when none is attached or every attached client's queue is
full; each client queues up to 5 pending URLs and earlier ones are never
evicted. Every accepted request counts toward the limit, even with nobody
attached. A URL is sent live to the clients attached at that moment and is
never kept or replayed.

## WebSocket

`GET /sessions/ID/socket?client=CID&from=N&cols=C&rows=R`

`client` is a random id (16 to 64 of `[A-Za-z0-9_-]`) the app keeps for as
long as it shows the session. `from` is the offset of the first output byte
the app does not have; leave it out on a first connection. `cols` and
`rows` are optional; given, they count as a resize.

Output is one stream of bytes numbered from 0. The service keeps the last
2 MiB. Binary messages from the service: 8 bytes big-endian offset, then
output bytes. Nothing is sent twice in one connection, and offsets never
skip within one.

Text messages are JSON with a `type`. From the service:

- `{"type":"hello","session":Session,"from":N,"end":E,"reset":false,"inputSeq":M,"modes":""}`
  always first. Output starts at `from`. `reset` true: the app must clear
  its screen first, because the bytes it asked for are gone, or because it
  asked for the whole stream. `inputSeq` is the last input accepted from
  this `client` (0 for a new one).
  `end` is the length of the stream when the connection began: output
  before it is a replay, and the app must not answer queries in it. The
  exception is the first connection to a session the app has just created:
  the shell is starting and waits for those answers. If that connection
  fails, the next one is a replay like any other.
  `modes` is "" unless `reset` is true and the start of the stream is gone:
  then it holds escape sequences that set the terminal modes in force at
  `from` (alternate screen, cursor keys, keypad, cursor shown, mouse
  reporting, focus events, bracketed paste). The app feeds them to its
  emulator after clearing and before the output; they are not part of the
  stream and have no offset. The replay then starts at a place where no
  escape sequence or UTF-8 character is cut. If a full-screen program is
  running, the service also makes it redraw by changing its size for a
  moment (one row less, then back, about 150 ms later); this is not sent
  as a `size` message.
- `{"type":"input-ack","seq":M}` input up to M was written to the shell.
  One follows `hello` when input from this `client` was written before.
- `{"type":"size","cols":C,"rows":R}` another client changed the size.
- `{"type":"title","title":"…"}`
- `{"type":"open-url","url":"https://…"}` a program in the shell used its
  `$BROWSER` (the `handline open-url` helper) to ask the app to open a URL.
  It goes only to clients attached at that moment: it is not part of the
  output stream and is never replayed after a reconnection. The app decides
  how to open it.
- `{"type":"exit","code":0}` the shell ended; `code` null after a signal.
  The service then closes with 1000.

From the app:

- Binary: 8 bytes big-endian sequence number, then input bytes (at most
  64 KiB). Numbers start at 1 for a new `client` and go up by 1. The service
  ignores a number it has accepted before and closes with 4400 on a gap, so
  after a reconnection the app sends again whatever was not acknowledged,
  and no key is lost or typed twice. A `client` the service does not know
  (`inputSeq` 0) may start at any number. The service remembers a `client`
  for 24 h after it was last seen, and the last 256 per session.
  When the program does not read its input, the service stops reading
  messages once 1 MiB is waiting and goes on when the program reads; pings
  from the app are not answered meanwhile. The app cannot tell that from a
  dead connection and may reconnect; that loses nothing.
- `{"type":"resize","cols":C,"rows":R}` 2 to 1000 each. The last client to
  resize or type decides the size.

Text messages of other types are ignored; text that is not JSON, or over
4 KiB, closes with 4400.

Both ends use WebSocket pings; the service drops a client after 30 s without
an answer. A client that reads too slowly is dropped (4408) once it is 1 MiB
behind, rather than slowing the shell; it reconnects with `from`. A replay
on connecting may be longer than that: it is judged once caught up. A second
connection with the same `client` replaces the first (4409).

Close codes: 1000 ended, 1001 service stopping, 4400 bad message, 4401
signed out, 4404 no such session, 4408 too slow, 4409 replaced.
