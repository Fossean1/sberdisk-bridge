**English** | [Русский](live-matrix-2026-12-14.ru.md)

# Live test matrix — 2026-12-14

## Status: live tests NOT executed

The session cookie is **not present in the macOS Keychain**
(checked twice: `sberdisk-session` service `sberdisk-bridge`, account
`session-cookie` — not found; no `~/.config/rclone-sberdisk/`). Browser sign-in
alone does not store a session. Until the user runs
`scripts/sberdisk-session login` and pastes the Cookie header there, **no live
SberDisk operation was performed in this cycle** and no live criterion in the
2026-12-13 audit may be marked passed.

Everything below was executed against the in-memory fake service
(`internal/fakedisk`, through `scripts/backup-sync` and rclone crypt) and is
labelled fake. Fake results prove client logic, not service behaviour (latency,
limits, `uploadAt` stability, listing lag and quotas can only be measured live).

## HDD as source of truth — scenario matrix (fake)

Setup: `use_upload_time=true`, guarded sync (`--update` + recent pass),
crypt remote, synthetic files only.

| # | Scenario | Result | Cloud afterwards |
|---|---|---|---|
| S0 | initial sync | OK | AAAA |
| S1 | same-size edit, newer mtime | **OK** | BBBB |
| S2 | same-size edit, mtime reset to 2020 | **MISS** | BBBB (local CCCC lost) |
| S3 | restore older version, earlier mtime | **MISS** | BBBB (local AAAA) |
| S4 | new file via `cp -p` (old mtime) | OK (new file) | DDDD |
| S5 | overwrite existing via `cp -p` (old mtime) | **MISS** | BBBB (local EEEE) |
| S6 | reconnect / rerun, no changes | OK, no re-upload | unchanged |
| S7 | size change (4->2) with old mtime | **MISS** | old content |
| S8 | same-size edit, mtime == upload second | OK via recent pass | QQ |
| S9 | same-size edit, future mtime | OK | WW |
| S10 | direct sync without wrapper, old mtime | MISS | WW |
| S11 | `--checksum` | MISS (size-only fallback) | WW |
| S12 | plain sync (no `--update`), old-mtime edit | catches it | VV |
| S13 | plain sync again, no changes | **re-uploads everything** | VV |
| S14 | `--ignore-times` | unconditional transfer | UU |

Conclusion: with `--update`, rclone transfers only files **newer** than the
destination. `use_upload_time` replaces the destination time with the server
upload time, so any local change that does not produce a newer mtime —
preserved mtimes from `cp -p`, restore, `rsync -a`, `unzip`, `touch -d`,
or a clock moved backwards — is silently skipped, **including size changes**.
Plain sync catches those but re-uploads every file every run, because the
remote mtime (last upload time) never equals the local mtime and no hash proves
equality. The recent pass only helps inside its `--max-age` window (files whose
mtime is recent); a deliberately old mtime is outside it.

**The HDD is therefore not an unconditional source of truth under the current
architecture.** It is the source of truth only under the assumption that mtimes
on the HDD are honest and monotonic.

### Persistent local index (design only — issue #8, not implemented)

Per the task instruction this was investigated, not built.

- Record per path: size, mtime, **ctime**, inode/file-id, SHA-256/BLAKE3 of the
  plaintext, ciphertext size, remote ID.
- Fast path: size+mtime+ctime+inode unchanged and remote size matches -> skip
  without reading the file.
- ctime/inode cannot be preserved by `cp -p`/`touch -d`/restore on APFS, so a
  preserved-mtime edit changes the fingerprint -> stream-hash (read-only) ->
  upload only on hash mismatch/missing remote. Clock skew becomes irrelevant.
- Deletions are driven by the index (absent locally -> move to `--backup-dir`).
- Integrity scrub = download + hash vs index (the only real content check; see
  below). Index loss requires a download-all rebuild or a full re-upload, so
  keep an encrypted manifest copy in the crypt remote and a local backup.
- Caveat: exFAT has no reliable ctime/inode — there the fast path degrades to
  hashing everything. APFS assumed until the pilot disk is known.

## Integrity: size vs content

- Service hashes: none. Backend `hash.None`, crypt `hash.None`.
- `rclone check` completed on the fake with "0 differences" using sizes only
  ("No common hash found"). That verifies **size and names, not content**.
- Real content verification used here: download the restored tree and compare
  SHA-256 file by file — **101/101 files matched** on the fake. A
  size-preserving corruption in the cloud would pass `rclone check` and fail
  only this download-hash (or a scrub from the proposed index).

## Overwrite safety

- Killing the client (`kill -9`) during a 400 MB replacement upload left the
  previous version intact at the final path (the new data goes to a temporary
  name first); a rerun converged with matching SHA-256.
- The remaining window is between moving the old object (trash, or
  `--backup-dir`) and renaming the new one (issue #5). With `--backup-dir`
  the previous version is in the dated backup folder and recoverable — no
  irreversible loss. Without it, the old object is only in the 30-day service
  trash, which this client cannot list or restore. **Always use `--backup-dir`.**
- A deterministic fault-injection test at the rename step is still missing.

## Streaming / temporary disk (fake)

- Known-size local file, 300 MB, through crypt: TMPDIR usage stayed **0 KiB**
  during the whole sync; SHA-256 matched after download. No full intermediate
  encrypted copy is created for file sync.
- Unknown-size stream (`rcat`, 50 MB): the backend **spools to a temporary
  file** (observed growing in TMPDIR) because the service needs the size up
  front. That path is not used by file backup.

## Performance and request counts (fake, localhost — request counts are real, timings are not)

100 small files, guarded sync:

- Initial: ~415 requests in 103 s locally; the wall time is dominated by the
  4/s limiters (`--tpslimit 4` in the wrapper **and** the backend 4 req/s
  limiter in series — one of them is redundant). Per uploaded file: session
  POST + file POST + rename POST, plus a parent-directory list for the
  pre-upload existence check.
- No-op: **10 GET /files, 0 transfers**, ~2 s. The recent pass roughly doubles
  the listing requests of a no-op run (main scan ~5 pages + recent scan ~5).
- Extrapolation to the live service at 4 req/s is not done here; do not raise
  limits blind. Reducing requests without breaking politeness: larger list
  page size (currently 100 — needs a live probe), fewer redundant limiters,
  avoiding the recent pass when the previous run finished cleanly and quickly.

## Session expiry (fake, wrong cookie simulates expiry)

- Sync fails with a clear `401 InvalidAuthorization`, retries 3 attempts,
  deletes nothing (rclone refuses deletions after IO errors), exits non-zero.
- Restoring the correct cookie: the next run converges, previously existing
  cloud files intact.
- Note the 3 wasted retries on an expired session; a pre-flight `about` check
  would fail faster. Live expiry (browser logout) still needs confirmation.

## Restore (fake)

Whole-tree restore of 101 files through crypt: **SHA-256 matched for all files**.
Empty directories are preserved by the guarded sync
(`--create-empty-src-dirs`); a plain `rclone copy` restore needs the same
flag (a test omission initially showed this).

## What remains for the live matrix

1. User runs `scripts/sberdisk-session login` (cookie never enters chat/logs).
2. Unique root `audit-<date>`, synthetic data only. Basic ops + quota.
3. Crypt: encrypted names on the plain remote, nested dirs, restore + SHA-256.
4. Sync matrix S0-S14 live, incl. `uploadAt` stability and listing lag.
5. `--backup-dir` edit/delete/restore; expiry by browser logout and resume.
6. Load tests (100/1,000/10,000 files, one large file) **only after agreeing
   traffic/space with the user**, recording requests, time, RSS, temp disk.
7. Streaming check live (TMPDIR during a large upload).

## Updated verdict

**NOT READY** as an unconditional HDD->cloud backup. It remains
**CONDITIONALLY READY for a supervised pilot only** under explicit assumptions:
honest monotonic mtimes (or accept the preserved-mtime blind spot), always
`--backup-dir`, cookie only in Keychain, no MCP access to the backup remote,
and the live matrix above still to run. Issue #8 (persistent checksum index) is
the architectural change that would make "HDD is the source of truth" true
without the mtime assumption; it is designed, not implemented, pending approval.
## Addendum 2026-12-14 (second attempt)

A session record exists in the Keychain and sberdisk-session status passes.
A live about (and the first step of scripts/live-matrix.sh, rehearsed
end-to-end on the fake service with ALL PASS) still fails:

- sberdisk: GET /quote: http 401: InvalidAuthorization
- The saved value is a single name=value pair (name: Authorization, length
  128, no semicolon, no api_session=). Per docs/api.md the session cookie on
  apigw.sberdisk.ru is api_session, and the documented recipe is to copy
  the whole Cookie header. A single non-api_session cookie is rejected.
- No cloud objects were created or modified in this attempt: the failure is
  at the session-check step before any upload.

To proceed: in the browser, DevTools -> Network -> a request to
apigw.sberdisk.ru -> copy the entire Cookie header value (it contains
api_session=...), then re-run scripts/sberdisk-session login. Do not send
the cookie to chat. Then ./scripts/live-matrix.sh runs the full synthetic
matrix (rehearsed on the fake: about, initial/no-op sync, encrypted names,
same-size edit, backup-dir previous version, rename, delete kept in backup,
whole-tree restore SHA-256, cleanup).

Also fixed in this cycle: scripts/rclone-sberdisk injected the cookie only
for a remote literally named sberdisk; it now targets
RCLONE_SBERDISK_COOKIE_REMOTE (default sberdisk). Verified on the fake
(wrong name -> empty-cookie error; right name -> about OK).
## Addendum 2026-12-14 (third attempt, 00:57 +05:00)

Keychain item still holds the previous value: modification time 2026-12-14
00:37 +05:00 (unchanged), single Authorization=... pair, 128 chars, no
api_session=. Live about still returns 401 InvalidAuthorization. No cloud
objects were touched. The re-login therefore did not update the item (the
stored value is byte-identical to the previous attempt).

Safe self-check after re-running login (prints no secret):

    v=$(security find-generic-password -s sberdisk-bridge -a session-cookie -w)
    case "$v" in *api_session=*) echo FULL_HEADER_OK;; *) echo STILL_TRUNCATED;; esac
    security find-generic-password -s sberdisk-bridge -a session-cookie 2>&1 | grep mdat

mdat must be the time of the latest login, and the check must print
FULL_HEADER_OK. If login reports success but mdat does not move, the paste
did not reach the script (wrong terminal, or the hidden prompt was
interrupted) — run scripts/sberdisk-session login again in Terminal.app and
paste the complete Cookie header from an apigw.sberdisk.ru request.

Backend work in this cycle (issues #5/#6/#7, list page size) was completed
and tested on the fake service; it does not depend on the live session.
Load tests (100/1,000 files, 300 MiB) remain pending the valid header.
## Addendum 2026-12-14 (live matrix PASS)

Root cause of the earlier 401s, established from the live browser session
(metadata only): after sign-in the browser sends apigw.sberdisk.ru a whole
cookie set — api_session (apigw host, httpOnly) plus Authorization (parent
domain sberdisk.ru, httpOnly, 661 chars) plus analytics cookies. The
previously saved value was a single Authorization pair of 114 chars — not
that header — so the API correctly rejected it. A second subtlety:
Authorization is a session cookie; closing the browser discards it, so
extraction must happen in the live session, before close.

Implemented: scripts/sberdisk-session browser-login (dedicated persistent
Chromium profile via playwright-cli; state-save in the live session to a
0600 temp file; header piped to bin/sberdisk-session store, which verifies
against the live API before writing the Keychain; failed verification keeps
the previous session). verify/status/logout also delegate to the Go command.
Keychain ACL note: items written by the Go binary are not readable by
security(1) without a GUI prompt, so scripts/rclone-sberdisk reads the
cookie via sberdisk-session export (creator binary) into an env var.

Live result: ./scripts/live-matrix.sh — ALL PASS on the real service
(root audit-20261214-125556, 53 s): about, initial sync, no-op sync (nothing
to transfer), encrypted plain names, same-size edit with newer mtime,
backup-dir previous version restored, rename, delete kept in backup with
matching SHA-256, whole-tree restore SHA-256 match, empty dir present,
cleanup purge. Quota at test time: total 1115617755136 bytes, used 0.

Load tests (100 / 1,000 files, one 300 MiB file) were then run against a
separate audit-load-* root; results are recorded in the final report and
the load log referenced there, not in this document.
## Addendum 2026-12-14 (load tests, live)

Separate root audit-load-20261214-125706, crypt remote, synthetic data,
backend requests_per_second=4 (single limiter), transfers/checkers 4.
Request counts are limiter-derived estimates (duration x 4/s when saturated);
the client does not expose a request counter and --dump headers must not be
used with a real session (it prints the Cookie header).

| Phase | Wall | CPU (user+sys) | Max RSS | Transfers |
|---|---|---|---|---|
| 100 files initial | 130.4 s | 0.92 s | 102825984 B (~98 MiB) | 100 files, ~500 req est. |
| 100 files no-op | 2 s | — | — | nothing to transfer |
| +900 files (1000 total) initial | 1142 s (19.0 min) | 7.66 s | 102023168 B (~97 MiB) | 900 files, ~4500 req est. |
| 1000 files no-op | 6 s | — | — | nothing to transfer |
| 300 MiB upload (copyto) | 31.1 s (~10.1 MB/s) | 4.16 s | 98353152 B (~94 MiB) | TMPDIR max 0 KiB |
| 300 MiB download (cat+sha256) | 52 s (~6.0 MB/s incl. hashing) | — | — | SHA-256 match |

Effective rate ~0.75 files/s for small files is limiter-bound: a file costs
roughly four requests (listing/stat, upload session, upload, rename) at
4 req/s. No-op scans are listing-only and fast (1000 files in 6 s).
Listing page probe on the 1012-object tree: page sizes 100/500/1000 all
returned 1012 objects in 6-7 s; page size 2 also returned 1012 in 131 s
(correct pagination, limiter-bound). With at most 100 entries per directory
the probe cannot distinguish server honouring cnt>100 from capping at 100
with client-side continuation; either way counts are correct — keep the
default 100. Temporary disk during the 300 MiB known-size upload stayed
0 KiB (streaming, no spool). Test root purged afterwards (objects remain
in the 30-day service trash; about then showed used=316946216 B, all trash).
