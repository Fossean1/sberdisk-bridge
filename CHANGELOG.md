**English** | [Русский](CHANGELOG.ru.md)

# Changelog

User-visible changes. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
[Semantic Versioning](https://semver.org) (0.x — anything may change). Release notes on GitHub are generated from pull
request titles and labels.

## [Unreleased]

### Added
- `sberdisk-session` Go command (`bin/sberdisk-session`): status/verify/store/login via `scripts/sberdisk-session`, with verify-before-save (a failed candidate never clobbers the saved session), `api_session` shape requirement, and a `browser-login` flow (dedicated Playwright Chromium profile; header extracted in the live session and piped to the verifier; never printed).
- Host allowlist for the session cookie: API/upload/download URLs must be https on sberdisk.ru (loopback allowed for tests), redirects off-allowlist are refused and the cookie is stripped on host change, upload session ids are validated and redacted in errors.
- Rate-limit handling in the client: `ErrRateLimited`, `Retry-After` parsing, and bounded GET retries with exponential backoff and jitter (POSTs are never retried; upload sessions are not idempotent).
- Backend option `list_page_size` (default 100, the observed value; larger values need a live probe) and a `WithListPageSize` client option.
- `scripts/live-matrix.sh`: synthetic-data acceptance matrix (rehearsed on the fake service; live run pending a valid full Cookie header).
- `docs/vaultmirror-adr.md`: architecture decision — a future VaultMirror orchestrator owns the persistent checksum index and per-cloud state; sberdisk-bridge stays a transport (Issue #8).
- Live-matrix report `docs/live-matrix-2026-12-14.md`: fake-service evidence that `--update` misses preserved-mtime changes (including size changes), plain sync re-uploads everything, streaming needs no SSD spool for known-size files, and a persistent local checksum index design (issue #8, not implemented). Live SberDisk tests remain pending a Keychain session.
- rclone backend option `use_upload_time` (default off): report the upload time as the modification time, so `rclone sync --update` detects a file whose content changed but whose size did not. Covered by plain and crypt tests, including `--backup-dir`.
- An encrypted-backup audit and runbook in `docs/audit-2026-12.md` and `docs/backup.md`, and Keychain/isolation scripts `scripts/sberdisk-session`, `scripts/rclone-sberdisk` and `scripts/backup-sync`. The guarded wrapper adds a recent pass that closes the one-second window for an edit made during the scan.

### Fixed
- Listing page-size handling when the service caps `cnt` below the requested value (no silent truncation in raised-page-size mode), a 2-minute cap on Retry-After waits, abuse-403 (temporary-block codes) classified as rate limiting, response-body size limit (32 MiB) for JSON calls, and a page-count guard.
- Overwrite recovery hardening: temporary markers are namespaced (~sdbak-/.sdpartial-), recovery never touches folders, ext-less partial leftovers are cleaned too, and service listing names are validated.
- `scripts/sberdisk-session logout` also wipes the dedicated browser profile; `scripts/backup-sync` verifies `use_upload_time = true` in the resolved sberdisk remote before syncing.
- Overwrite safety (issue #5): the rclone backend now renames the old version aside before publishing the new one and trashes it only afterwards, restoring it on publish failure; a crashed update is recovered by the next Put. Deterministic fault-injection tests cover rollback and crash recovery.
- Path validation (issue #6): `CleanPath` and `Rename` reject dot-dot segments and their lookalikes before cleaning (previously an exact `..` slipped through `Rename`).
- `scripts/backup-sync` no longer stacks rclone `--tpslimit` on top of the backend request limiter (double limiter).
- Dependency vulnerabilities reachable from the rclone command: `github.com/pkg/sftp` v1.13.11 -> v1.13.13 (GO-2026-7077) and `golang.org/x/net` v0.62.0 -> v0.64.0 (GO-2026-7051).
- `scripts/rclone-sberdisk` now injects the Keychain cookie for the remote named by `RCLONE_SBERDISK_COOKIE_REMOTE` (default `sberdisk`), not only for a remote literally called `sberdisk`.
- `scripts/sberdisk-session login` no longer prompts for the Cookie header a second time: `security` reads its `-w` prompt from `/dev/tty`, not from a piped stdin, when a controlling terminal exists, so the value already entered was ignored and whatever was typed at the repeated prompt was stored.

## [0.6.2] — 2026-11-28

### Added
- The MCP server as a Docker image `ghcr.io/sergio-zerg/sberdisk-mcp` (Linux amd64/arm64), labelled for the official MCP Registry as `io.github.sergio-zerg/sberdisk-bridge`.

## [0.6.1] — 2026-11-28

The `v0.6.0` tag exists, but its release build failed before anything was published (collecting third-party licenses for three systems could not overwrite read-only files); 0.6.1 is the same release with that fixed.

### Added
- Downloads for Linux, macOS and Windows (amd64, arm64): `sberdisk`, `sberdisk-mcp` and `rclone-sberdisk` archives with checksums and third-party licenses; Homebrew casks `sergio-zerg/tap/sberdisk` and `sergio-zerg/tap/rclone-sberdisk` for macOS.
- Move and copy on the service: `Client.Move`, `Client.Copy` in the library; server-side `Move`, `DirMove` and `Copy` in the rclone backend — moved files are not re-uploaded ([#18](https://github.com/sergio-zerg/sberdisk-bridge/pull/18)).
- Issue forms (bug, feature request) in Russian and English ([#18](https://github.com/sergio-zerg/sberdisk-bridge/pull/18)).
- A download link for the macOS app in the README and on the site ([#17](https://github.com/sergio-zerg/sberdisk-bridge/pull/17)).
- Contributor guide, changelog, pull request template, security policy, third-party licenses inside the app, release builds in CI ([#19](https://github.com/sergio-zerg/sberdisk-bridge/pull/19)).

## [0.5.1] — 2026-11-28

First public release: the macOS app as a download (Apple Silicon and Intel, macOS 12+, not signed by Apple).

### Added
- **Library** `pkg/sberdisk`: list, stat, download, upload, mkdir, rename, trash, quota.
- **CLI** `sberdisk`: about, ls, get, put, mkdir, trash.
- **MCP server** `sberdisk-mcp` for AI agents: about, list, stat, read, upload, mkdir; trash and rename behind a flag ([#3](https://github.com/sergio-zerg/sberdisk-bridge/pull/3)); `-cookie-keyring` takes the session saved by the tray app ([#8](https://github.com/sergio-zerg/sberdisk-bridge/pull/8)).
- **rclone backend** and `rclone-sberdisk`: passes rclone `fstests`, plain and through `crypt` ([#4](https://github.com/sergio-zerg/sberdisk-bridge/pull/4)).
- **Tray app** `sberdisk-tray` (Wails v3): first version ([#7](https://github.com/sergio-zerg/sberdisk-bridge/pull/7)); the disk as the folder `~/SberDisk` ([#10](https://github.com/sergio-zerg/sberdisk-bridge/pull/10)); unsigned macOS app, start at login, log file ([#11](https://github.com/sergio-zerg/sberdisk-bridge/pull/11)); a short menu with upload status ([#12](https://github.com/sergio-zerg/sberdisk-bridge/pull/12)); sign-in in the app window, session in the Keychain.
- Project site on GitHub Pages in Russian and English ([#14](https://github.com/sergio-zerg/sberdisk-bridge/pull/14)); a donation link ([#16](https://github.com/sergio-zerg/sberdisk-bridge/pull/16)).

### Fixed
- Compatibility with the live API: Origin header, MIME types, names, rename, upload reservation ([#5](https://github.com/sergio-zerg/sberdisk-bridge/pull/5)).
- rclone: trashed items hidden while listings lag ([#6](https://github.com/sergio-zerg/sberdisk-bridge/pull/6)).
- Tray: a busy disk is not force-ejected (that hung Finder); no empty `~/SberDisk` left behind; the write cache moved out of `~/Library/Caches`, which cleaners wipe ([#15](https://github.com/sergio-zerg/sberdisk-bridge/pull/15)).

[Unreleased]: https://github.com/sergio-zerg/sberdisk-bridge/compare/v0.6.2...HEAD
[0.6.2]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.6.2
[0.6.1]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.6.1
[0.5.1]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.5.1