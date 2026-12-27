# File API

Served by `host/files` on 127.0.0.1 and published by Tailscale Serve under
`/__ide` on the same origin as code-server. All paths below start with
`/__ide/v1`. GET and HEAD, which change nothing, and one PUT, which writes
one file.

## Signing in

Every request needs code-server's session cookie, the one `POST /login`
(form field `password`) sets. The service asks code-server whether the
cookie is good; it never sees or stores the password.

Every request also needs the header `X-IDE-Client: 1`, so that a link or an
embedded image on the same origin cannot open these URLs as a page.

Under `handline serve` (docs/host-service.md) neither applies: its gate has
let the request in, checked `X-IDE-Client` itself and removed it, and there
is no session. `401 signed_out` and `502 host_error` for a session check do
not occur there. Roots are the folders in handline's `config.json`, the home
folder by default, and change at once with `handline folders`. A root's id
there is made from the folder's own path alone (its name, `-`, and 16 hex
digits of a hash of the path), never from the other folders: the same
folder has the same id whatever else is shared, and an id never passes to
another folder when one is removed. Everything else here holds as written,
the `Origin` rule for PUT included.

## Errors

JSON `{"error": "<code>", "message": "<English text>"}` with:

| Status | code | When |
|---|---|---|
| 400 | `bad_request` | missing or malformed parameter, missing header, bad regular expression |
| 401 | `signed_out` | no session, or an expired one |
| 403 | `forbidden` | the system or the file mode refuses the read or the write; also a read that does not finish within 10 s (macOS may be showing a privacy prompt on the computer's screen), and a PUT with an `Origin` header |
| 404 | `not_found` | no such root or path; also a path that leaves the root |
| 409 | `wrong_type` | a folder where a file is needed, or the reverse |
| 411 | `bad_request` | a PUT without `Content-Length` |
| 412 | `changed` | the file is not what the PUT expected; `version` beside it says what it is now |
| 413 | `too_large` | the file, or the body of a PUT, is over the limit |
| 428 | `bad_request` | a PUT that does not say what it expects to replace |
| 502 | `host_error` | code-server could not be asked; also ripgrep missing on the computer |
| 503 | `busy` | too many searches or saves at once |
| 504 | `unknown` | the disk did not answer at the last step of a save: it may or may not have happened |
| 507 | `disk_full` | the disk or the user's quota on the computer is full; the save changed nothing |

Outside the table: 405 (code `bad_request`) for a method the endpoint does
not have, 416 from `/raw` for a range past the end, and 500 (`internal`) for a
bug on the host.

## Paths

`root` is an id from `/roots`. `path` is relative to the root, `/`
separated, `""` for the root itself; never absolute, never with `..`.
Symbolic links are followed only while they stay inside the root. A link
with an absolute target counts as leaving it, even if the target is inside.
Names that are not valid UTF-8 are left out of listings.

## Endpoints

`GET /roots`
`{"roots": [{"id": "project", "name": "project", "path": "/Users/me/project"}]}`
Ids are stable across restarts while the root's configuration is the same.
From a roots file, the first root of a name has the plain name as its id
and later ones a suffix from their path; under handline see above.
Only roots that can be read are listed. Each root gets about 1.5 s to show
that it can (macOS may hold the look until someone answers a privacy
question on the computer's screen); one that takes longer is left out of this answer.
The look goes on. When its answer comes, it is kept for 30 s and used,
once, by the next request whose own look does not answer in time; so a
root that is always slow (a sleeping disk, a network volume) is listed
when asked again a few seconds later, and one that stopped being readable
is noticed by the request after.

`"pending": true` beside `roots` means something in the shared folders
cannot be read yet because the computer is not ready, typically a question
on its screen: a root that took too long, or, under handline, a guarded folder
inside a root (Documents inside the home folder) that macOS is asking
about. The roots that can be read are listed as usual. The app asks again
every 3 to 10 s while it is true; it goes away once the question is
answered. Without the field, nothing is pending. Right after handline starts
or its folders change, the answer may take about 2 s, until it is known
whether macOS is asking.

`"pendingRoots": ["ID"]` beside it are the roots that took too long. They
are still shared: an app that knows them already keeps them, and what it
has open there, while a root missing from both lists is gone.

`GET /list?root=ID&path=P`
`{"path": "host", "entries": [{"name": "start.sh", "type": "file", "size": 9040, "modified": "2026-12-16T10:08:00Z", "link": false}], "truncated": false}`
`type` is `dir`, `file` or `other`; `size` is 0 unless `file`. For a link,
`link` is true and `type` describes what it points at; a broken link or one
that leaves the root is `other`. Folders first, then case-insensitive by name. At most 5000 entries.
Hidden files are listed; `.git` is too.

`GET /find?root=ID&q=TEXT&path=P&limit=N`
File names. `path` (default `""`) limits it to a folder; results are still
relative to the root, and matching looks only at the part below `path`.
 `{"results": [{"path": "host/start.sh"}], "truncated": false}`
Best match first: fuzzy over the relative path, the file name weighing
most, case-insensitive. Skips what .gitignore skips, and `.git`; other
hidden files are included. `limit` 1 to 200, default 50. `q` must not be
empty; spaces in it are ignored. Files in folders such as `node_modules`,
`Pods`, `DerivedData`, `.build`, `venv`, `__pycache__`, `target`, `dist` and
`build` come after all other matches (only folders below `path` count).
`truncated` is also true when only part was searched: the folder has over
1 500 000 files, listing it took over 60 s, or listing is still under way
(the first search of a big root answers within about 3 s with what is
listed so far). A `path` that is not a folder is 409 `wrong_type`.
The list of files is kept and listed again in the background, so a file
made a moment ago can take up to a minute or so to show in a big root.
On macOS, when the folder searched holds the home folder of the user the
service runs as, `<home>/Library` and `<home>/.Trash` are left out; so are
Photos and Music libraries (folders named `*.photoslibrary` or
`*.musiclibrary`) anywhere in the home folder, also when the folder
searched is inside it. They hold other apps' data, often hundreds of
thousands of files, and macOS asks the user about reading them. A search
whose `path` is inside one of them looks there. `/list` shows them as usual.
Links are resolved before this is decided: a root that is a link to the
home folder, or is reached through one, or a home folder that is itself a
link, leaves them out the same way. A root whose path cannot be resolved
is compared as it is.

`GET /find-dirs?root=ID&q=TEXT&path=P&limit=N`
Folder paths. `path` (default `""`) limits it to the folders below that folder;
`path` itself is not a result, and results are still relative to the root.
`{"results": [{"path": "app/Sources"}], "truncated": false}`
Uses the same cached file list (`rg --files`) as `/find`: every folder that
holds a listed file, and every ancestor folder on its way down, is a candidate.
Folders with only subfolders are included; empty folders and what `.gitignore`
skips are not. Folder paths are relative to the root, without a trailing `/`,
and are matched with the same fuzzy rules and `q` as `/find`, the folder's own
name weighing most. `limit` is 1 to 200, default 50. Folders such as
`node_modules`, `Pods`, `DerivedData`, `.build`, `venv`, `__pycache__`, `target`,
`dist` and `build` come after all other matches (only folders below `path`
count), and the same `truncated` rule and macOS home-folder exclusions as
`/find` apply. A `path` that is not a folder is 409 `wrong_type`. A folder
deleted or replaced by a link that leaves the root since the list was made is
left out.

`GET /grep?root=ID&q=TEXT&regex=0|1&path=P&limit=N`
Text in files, smart case. `path` (default `""`) limits it to a folder.
`{"matches": [{"path": "db/a.sql", "line": 12, "text": "select * from t", "ranges": [[0, 6]]}], "truncated": false}`
`line` is 1-based. `ranges` are [start, end) in UTF-16 code units of
`text`. `text` is at most 300 UTF-16 units, cut around the first match.
`limit` 1 to 500, default 200. Same files as `/find`, text files only.
`regex` defaults to 0. Leaves out the same parts of the home folder as
`/find`. A search stops after 10 s and returns what it found
with `truncated` true. Lines over 8 MB are skipped.

`GET /stat?root=ID&path=P`
`{"path": "db/a.sql", "type": "file", "size": 812, "modified": "…", "kind": "text", "version": "<sha256 hex>"}`
`kind` is `text` (valid UTF-8, no NUL, judged on the first 64 KB), `image`
(png, jpeg, gif, webp, heic, by content) or `binary`. `version` is left out
over 20 MB. For a folder, or `other`, only `path`, `type` and `modified`.

`GET /raw?root=ID&path=P`
The file's bytes, at most 20 MB (else 413). Supports `Range`. Headers:
`ETag: "<version>"`, `X-IDE-Kind`. `If-None-Match` gives 304. A `Range`
with several ranges gets the whole file (200), so the type never changes to
multipart.
Always `Content-Type: application/octet-stream`,
`Content-Disposition: attachment`, `X-Content-Type-Options: nosniff` and
`Content-Security-Policy: sandbox; default-src 'none'`: a file opened from
the project must never run as a page on code-server's origin.

`PUT /file?root=ID&path=P`
Writes a whole file: the body is its new content, at most 20 MB, sent with
a `Content-Length`. The request says what it expects to replace, with
exactly one of:

- `If-Match: "<version>"`: the file must still have the content the app
  read. This is the `version` of `/stat`, or the `ETag` of `/raw`.
- `If-None-Match: *`: there must be nothing at the path. Makes a new file
  in a folder that exists.

`{"path": "db/a.sql", "type": "file", "size": 812, "modified": "…", "kind": "text", "version": "…"}`
200 for a replaced file, 201 for a new one; the same fields as `/stat`.

If the file already holds exactly the body, the answer is 200 and nothing
is written, whatever the condition said. So a save whose answer was lost
can be sent again as it was.

Otherwise, when the condition does not hold, nothing is written and the
answer is 412 `changed`, with the file's present `version` beside the error
if it has one. A file that is gone is 404 `not_found` for `If-Match`.

A save is all or nothing: the content goes to a temporary file in the same
folder (`.ide-save-<random>`), is flushed to the disk, and takes the old
file's place in one step, after the condition has been checked again. A
request that breaks off, or one answered with an error, changes nothing.
The one exception is 504 `unknown`: the disk did not answer within 10 s at
the last step, or the step could not be undone, and the file may hold either
content. Read it to find out.

That one step swaps the two files, and then the content of what came out is
read once more: file times move in steps of some milliseconds on Linux, so
they alone do not show every change. If it is not the content that was
checked, the swap is undone and the answer is 412 `changed`, so someone
reading the file at that moment may see the new content come and go. If only
the owner or the mode changed, the swap is undone too and the save starts
over with the new ones. Should someone have written into the new content
before it was taken out again, that is kept beside the file as
`.ide-save-<random>`.

On a volume that cannot swap two names in one step (exFAT, some network
volumes) the last step is a plain rename right after the same look, so a
change someone else makes to the file in the instant between the two can be
lost.

The file keeps its permissions, its ACL and its extended attributes, the
last on a best-effort basis: an attribute the system refuses to set, such as
`com.apple.provenance`, is skipped. A symbolic link stays and the file it
points at, inside the root, is replaced. Other hard links to the file keep the old content. A file this
user may not write, or whose ACL it may not read, is 403 `forbidden`, also
when its folder would allow replacing it.

Any request with an `Origin` header is refused (403 `forbidden`): browsers
send one with every PUT, the app never does, so no web page can write here.

All answers carry `Cache-Control: no-store` (`/raw` too), `nosniff` and the
sandbox policy.
