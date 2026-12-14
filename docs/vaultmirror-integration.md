**English** | [Русский](vaultmirror-integration.ru.md)

# VaultMirror integration contract — sberdisk-bridge transport

Status: transport READY (HEAD 4195650 on audit/backup-integration; see
docs/live-matrix-2026-12-14.md for live evidence). This document is the
complete contract for integrating the transport from VaultMirror, a future
separate project, without re-researching this repository.

## 1. What the transport is

sberdisk-bridge provides ONE binary used by VaultMirror: rclone-sberdisk —
stock rclone v1.76.0 plus the unofficial SberDisk backend (remote type
sberdisk) plus rclone crypt. All sync/transfer/retry/crypt machinery is
stock rclone; this project adds only the backend, session tooling and guard
scripts.

VaultMirror owns: SQLite index, hashing, change detection, planning,
per-cloud state, HDD identification, mass-delete guards, scrub scheduling,
automation. The transport owns: SberDisk API interaction, session handling,
upload/download/list/move/rename, safe overwrite, error classification,
rclone backend semantics. No VaultMirror logic (index, planning) lives in
the backend, and no custom cryptography exists anywhere (rclone crypt).

## 2. Build and installation (macOS Apple Silicon)

Requirements: Go 1.26+, Xcode command line tools, Node.js 20+ and
playwright-cli (@playwright/cli) only for the initial browser sign-in.

~~~sh
git clone https://github.com/Fossean1/sberdisk-bridge.git
cd sberdisk-bridge
go build -o bin/sberdisk-session ./cmd/sberdisk-session
(cd rclone && go build -trimpath -o ../bin/rclone-sberdisk ./cmd/rclone-sberdisk)
~~~

Layout after the build:

- bin/rclone-sberdisk — transport binary (Mach-O arm64, about 125 MB).
- bin/sberdisk-session — session helper (status/verify/store/export/logout).
- scripts/rclone-sberdisk — wrapper: isolated config/cache, cookie from
  Keychain injected as a per-remote env var.
- scripts/sberdisk-session — shell entrypoint (browser-login/login/verify).
- scripts/backup-sync — optional single-disk guard runner (UUID+marker+lock).
- scripts/live-matrix.sh — synthetic-data acceptance script (reference).

Do not replace a Homebrew rclone: the transport binary is deliberately named
rclone-sberdisk and keeps its own config/cache (next section).

## 3. Configuration isolation

Default wrapper paths (override by env):

- config: ~/.config/rclone-sberdisk/rclone.conf (mode 0600, dir 0700)
- cache: ~/Library/Caches/rclone-sberdisk
- env overrides: RCLONE_SBERDISK_CONFIG_DIR, RCLONE_SBERDISK_CACHE_DIR,
  RCLONE_SBERDISK_BIN, RCLONE_SBERDISK_COOKIE_REMOTE

Recommended remotes (names matter for cookie injection):

~~~ini
[sberdisk]
type = sberdisk
use_upload_time = true

[sbercrypt]
type = crypt
remote = sberdisk:mirror
filename_encryption = standard
directory_name_encryption = true
~~~

Set the crypt password interactively (never as argv):

~~~sh
./scripts/rclone-sberdisk config create sbercrypt crypt remote sberdisk:mirror
./scripts/rclone-sberdisk config password sbercrypt
~~~

Never write the session cookie into rclone.conf and never pass it as an
argument. The wrapper injects RCLONE_CONFIG_SBERDISK_COOKIE (or the env var
for RCLONE_SBERDISK_COOKIE_REMOTE) into the rclone child process from the
Keychain via sberdisk-session export. That env exposure is a deliberate,
documented local compromise (see Limitations).

## 4. Authorization and session lifecycle

- Entry: ./scripts/sberdisk-session browser-login — opens a dedicated
  headed Chromium profile (~/.local/share/sberdisk-bridge-browser, 0700)
  via playwright-cli; the human signs in (Sber ID/email + MFA if asked).
  The Cookie header for apigw.sberdisk.ru is extracted in the LIVE session
  (Authorization is a session cookie and dies on browser close), piped to
  bin/sberdisk-session store, which verifies it against GET /quote and only
  then writes Keychain item sberdisk-bridge/session-cookie. A failed verify
  keeps the previous session. Values are never printed (names/lengths only);
  the brief 0600 state file is destroyed on exit.
- Manual fallback: sberdisk-session login (hidden paste of the FULL Cookie
  header, verified the same way). A single pair such as only Authorization
  is rejected by design (api_session is required by the store command).
- Check: sberdisk-session verify — read-only quota request. Exit 0 valid,
  1 invalid/expired, 2 rate-limited. status reports names/lengths only.
- Expiry: API answers 401/403; rclone operations fail with that text.
  Re-run browser-login. There is no refresh token and no password anywhere.
- Logout: sberdisk-session logout deletes the Keychain item AND wipes the
  dedicated browser profile (a second credential store).
- Keychain ACL caveat: items created by bin/sberdisk-session are trusted to
  that binary; other tools (security(1), future tray) may prompt. The rclone
  wrapper therefore reads via sberdisk-session export, not security(1).

VaultMirror preflight per run: run verify first; on 1, stop and ask the
user to re-login; on 2, back off. Never embed the cookie in VaultMirror
config, logs, argv or error reports.

## 5. Commands VaultMirror should use (via the wrapper or the binary)

All paths are crypt-remote paths (plaintext names) unless noted. Always set
--stats or parse stderr logs; never use --dump headers (prints the Cookie).

### Listing (planning input)

~~~sh
rclone-sberdisk lsjson --recursive sbercrypt:mirror
~~~

JSON array entries carry Path, Name, Size (DECRYPTED size through crypt),
ModTime (through crypt this is the underlying upload time when
use_upload_time is on; treat it as opaque upload metadata, never as file
mtime), IsDir, ID (service id as string), MimeType. Hashes is empty/absent:
the service provides no hashes and the backend honestly returns none.
Encrypted size on the plain sberdisk remote can be obtained with lsjson on
the plain mirror root for drift comparison against expected ciphertext size.

### Forced upload of selected files (mtime-independent — the VaultMirror mode)

~~~sh
printf 'a/b.txt\nc.bin\n' > changed.txt
rclone-sberdisk copy SRC sbercrypt:mirror --ignore-times --files-from changed.txt --backup-dir sbercrypt:versions/2026-12-14T120000
~~~

--ignore-times transfers listed files unconditionally; --files-from bounds
the set; --backup-dir moves overwritten remote objects server-side into the
dated backup tree first. Proven live (preserved-mtime file updated only by
this command, previous version kept in backup). Do NOT use sync --update
for VaultMirror planning: it skips anything not newer than the destination
(upload time), including preserved-mtime changes of any size.

### Single file, moves, deletes

- rclone copyto SRCFILE sbercrypt:mirror/path (upload or overwrite one file;
  overwrite uses the safe aside-rename protocol, see section 8).
- rclone move sbercrypt:old sbercrypt:backup/run-id/old (server-side when
  the name is unchanged; the backend implements Move/DirMove/Copy).
- rclone cat sbercrypt:path (stream download; pipe into a hasher for scrub
  without temp files for known-size objects).
- rclone copy (not sync) for restore: copy never deletes destination files.

### Session tooling

- sberdisk-session status | verify | export | store | logout; login and
  browser-login via scripts/sberdisk-session (see section 4).

## 6. Machine-readable results and exit codes

- lsjson output: JSON on stdout (see 5). rclone -v log lines on stderr carry
  per-file actions (Copied/Moved/Deleted).
- Transport binary exit codes (rclone lib/exitcode): 0 success,
  1 uncategorized error, 2 usage error, 3 dir not found,
  4 file not found, 5 retryable error (retries exhausted), 6 no-retry error,
  7 fatal error, 8 transfer quota exceeded, 9 no files transferred
  (only with --error-on-no-transfer), 10 duration quota exceeded.
- sberdisk-session exit codes: 0 ok, 1 invalid/expired or store-refused,
  2 rate-limited (verify) and also usage errors.

## 7. Error classification (from stderr text + exit code)

The backend surfaces errors as text; classify by pattern:

| Pattern in stderr | Meaning | VaultMirror action |
|---|---|---|
| http 401 / InvalidAuthorization | session expired | stop this cloud, ask re-login (browser-login) |
| sberdisk: rate limited (429 or temporary-block codes) | API rate limit | back off; do not hammer |
| http 403 without rate code | auth/forbidden (abuse filter indistinguishable) | treat as auth failure; do not retry aggressively |
| http 5xx | server error | retry whole operation later; GETs already retried boundedly |
| UploadReserveError / 409 | path reserved by interrupted upload (minutes) | wait and retry later; backend temp names avoid this for updates |
| recover / leftover backup messages | interrupted Update recovery | rerun same operation; Put recovery restores/trashes leftovers |
| exit 5 (RetryError) | retries exhausted | mark cloud run failed; journal rows stay prepared for resume |
| exit 6/7 | no-retry/fatal | stop, report; do not loop |

Bare 403 without a rate-limit code cannot be distinguished from an auth
403; that ambiguity is inherent to the service, not fixable client-side.

## 8. Integrity, versioning and recovery semantics

- Presence + size is NOT integrity. The backend returns no hashes;
  rclone check compares sizes only. Integrity = download + hash vs the
  VaultMirror index hash (scrub). States are separate: transferred (listed
  with expected size) vs verified (download-hash matches). See ADR.
- Overwrite protocol in the backend: upload new under a temporary name,
  rename old aside (~sdbak-<12hex>), rename new into place, trash old.
  Publish failure renames the old back; a crash in between is recovered by
  the next Put for that path (backup object restored if final name missing,
  leftover backup/partial trashed). Temporary markers are namespaced
  (~sdbak-, .sdpartial-, ~sdpartial-) and recovery never touches folders;
  a user file whose own name matches a marker with 12 hex digits is the
  documented residual collision risk — treat marker-shaped names as reserved.
- Dot-prefixed names keep the older trash-first path inside Update (dot
  rename behaviour unverified live). With --backup-dir (the VaultMirror
  mode) rclone moves the old object to backup server-side first, so dotfiles
  are safe there too — verified live. Without backup-dir, a crashed dotfile
  overwrite leaves the old version only in the 30-day service trash, which
  this client cannot list/restore. Always use --backup-dir.
- Listing lag: the service can show stale listings for seconds (backend
  hides its own trashed/moved ids for about 2 minutes). Right after a
  mutation, a missing listing entry is not proof of loss — re-list before
  declaring drift/loss. Uploads reserve their path for minutes after an
  interruption; backend temporary names sidestep this for retries.
- Interrupted known-size uploads/downloads: rerun the same operation; the
  final path is never half-written (temporary name + rename). Unknown-size
  streams (rcat/mount) spool to a 0600 temp file because the service needs
  the size upfront; a kill -9 can leave that spool behind — the spool dir
  is TMPDIR; clean stale rclone-sberdisk-* files after crashes.
- Streaming: known-size file upload/download through crypt holds no temp
  copy on the SSD (verified live with a 300 MiB file: TMPDIR 0 KiB).

## 9. Concurrency requirements for VaultMirror

- Serialize runs per cloud (one writer): backend recovery on Put can trash
  a same-base partial/backup object belonging to a concurrent Put of the
  same path. Different files in parallel are fine (rclone handles it).
- Keep --transfers/--checkers modest (4 tested). The backend limiter
  (requests_per_second, default 4) is authoritative — do not stack an
  rclone --tpslimit on top (double limiter halves throughput).
- Listing pagination: list_page_size default 100. Correctness at 100/500/
  1000/2 was verified live on a 1012-object tree; whether the service honours
  cnt>100 is unconfirmed, so keep 100 unless re-probed per directory shape.
- Budget guard (VaultMirror): count planned deletes/overwrites before any
  mutation and abort above threshold. The transport will happily delete
  what rclone sync tells it to delete.

## 10. API limitations (documented, safely handled)

- No server-side hashes: content verification only by download+hash.
- No resumable upload: one multipart request per file; very large files
  restart from zero on interruption (300 MiB took 31 s live).
- No server-side mtime: upload time stands in when use_upload_time is on.
- Service trash (30 days) has no client list/restore API: never rely on it
  as version history; use --backup-dir dated trees.
- Names: the service rejects : * ? quote < > | backslash # and trims
  spaces; crypt names avoid this entirely. On the plain remote expect
  encoding artefacts. Names reading as dot-dot are refused client-side.
- Rate limiting is service-enforced and unpredictable; the client defaults
  to 4 req/s and classifies 429/abuse codes with bounded GET retries.
- The API is undocumented and can change; the project is 0.x alpha. Pin the
  transport commit and re-run scripts/live-matrix.sh after any upgrade.

## 11. Responsibility split (summary)

Transport (this repo): SberDisk API client, session/Keychain, browser-login,
list/stat/upload/download/move/rename/trash, safe overwrite + temp recovery,
rate-limit classification, rclone backend + crypt compatibility, lsjson
listing (size/id/upload-time).

VaultMirror (future project): SQLite index + hashes, change detection
(no mtime trust), planning per cloud, drift/quarantine, mass-delete guards,
journals, transferred/verified states, scrub, HDD identification,
automation, UI.

## 12. Quick verification for integrators

~~~sh
./scripts/sberdisk-session verify
./scripts/live-matrix.sh        # synthetic only, unique audit-* root, ~1 min
~~~

Live evidence and load numbers: docs/live-matrix-2026-12-14.md.
Architecture rationale and alternatives: docs/vaultmirror-adr.md.

