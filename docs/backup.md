**English** | [Русский](backup.ru.md)

# Encrypted one-way backup to SberDisk

This is the operating guide for the fork. The audit, the limits and the verdict
are in [audit-2026-12.md](audit-2026-12.md).

Target: an external HDD is the source of truth, SberDisk is an encrypted mirror,
a second foreign cloud will be another independent mirror later. The direction
is always HDD -> cloud. Nothing is downloaded back unless a restore is requested.

## Components

- rclone-sberdisk: stock rclone plus the SberDisk backend, built from this fork.
- rclone crypt: content and name encryption, with a separate password.
- scripts/rclone-sberdisk: isolates config and cache and reads the cookie from
  the Keychain.
- scripts/sberdisk-session: stores the session cookie in the macOS Keychain.
- scripts/backup-sync: UUID/marker/lock checks, then rclone sync with --update,
  --backup-dir and --max-delete.

## Build

Requires Go 1.26 or newer and the Xcode command line tools. The normal Homebrew
rclone is left untouched.

~~~sh
make test
cd rclone && go build -trimpath -o ../bin/rclone-sberdisk ./cmd/rclone-sberdisk
cd .. && ./bin/rclone-sberdisk version
~~~

The binary is named rclone-sberdisk on purpose; it is a separate executable and
does not replace /opt/homebrew/bin/rclone.

## Session

The session is a browser cookie header sent to apigw.sberdisk.ru. It is not a
single pair: after sign-in the browser sends several cookies (api_session on
the apigw host, Authorization on the parent domain, plus analytics cookies).
Saving only one pair (for example only Authorization) fails with
401 InvalidAuthorization. There is no password and no refresh.

Preferred sign-in (no DevTools):

~~~sh
go build -o bin/sberdisk-session ./cmd/sberdisk-session
./scripts/sberdisk-session browser-login   # dedicated headed browser profile;
                                           # sign in there yourself (Sber ID /
                                           # email, MFA if prompted)
./scripts/sberdisk-session verify          # read-only API check
~~~

browser-login opens a dedicated persistent Chromium profile
(~/.local/share/sberdisk-bridge-browser, mode 0700) via playwright-cli,
waits for the signed-in landing page, extracts the Cookie header the browser
would send to apigw.sberdisk.ru in the live session (the Authorization cookie
is a session cookie and dies when the browser closes, so extraction happens
before close), pipes it to bin/sberdisk-session store, which verifies it
against the live API and only then writes the Keychain item
(sberdisk-bridge / session-cookie). A failed verification keeps the previous
session. Cookie values are never printed or logged (names/lengths only); the
brief 0600 browser state file is destroyed on exit.

Manual fallback: sign in at https://files.sberdisk.ru, open DevTools ->
Network -> any request to apigw.sberdisk.ru -> copy the **whole** Cookie
header value, then run scripts/sberdisk-session login and paste it at the
hidden prompt. It is verified the same way before saving.

Commands: status (saved? names/lengths only), verify (read-only check;
exit 1 = invalid/expired, 2 = rate limited), logout. When the session
expires, rclone fails with HTTP 401/403: re-run browser-login. A scheduled
job should stop and report, not retry forever.
## Isolated configuration

Keep the fork's config out of ~/.config/rclone/rclone.conf:

~~~sh
mkdir -p ~/.config/rclone-sberdisk
chmod 700 ~/.config/rclone-sberdisk
cat > ~/.config/rclone-sberdisk/rclone.conf <<'EOF'
[sberdisk]
type = sberdisk
use_upload_time = true

[sbercrypt]
type = crypt
remote = sberdisk:mirror
filename_encryption = standard
directory_name_encryption = true
EOF
chmod 600 ~/.config/rclone-sberdisk/rclone.conf
~~~

Then set the crypt password interactively (it is written obscured, and the
prompt does not echo):

~~~sh
./scripts/rclone-sberdisk config password sbercrypt
~~~

use_upload_time = true is required. It makes rclone compare the local mtime with
the upload time. Without it, rclone compares sizes only and misses same-size
edits. The wrapper does not add the cookie to this file: it injects
RCLONE_CONFIG_SBERDISK_COOKIE for the child process.

Check that the session and the remote work without printing the cookie:

~~~sh
./scripts/rclone-sberdisk about sbercrypt:
./scripts/rclone-sberdisk lsd sbercrypt:
~~~

The first run creates the encrypted root (sberdisk:mirror) if it does not exist.

## First backup

Create a marker file on the HDD and record its ID and the volume UUID. This is
what prevents a wrong or empty disk from being treated as the source:

~~~sh
uuid=$(diskutil info -plist /Volumes/Backup | plutil -extract VolumeUUID raw -o - -)
marker=$(openssl rand -hex 16)
printf '%s\n' "$marker" > /Volumes/Backup/.sberdisk-backup-root
printf 'UUID=%s\nMARKER=%s\n' "$uuid" "$marker"
~~~

Store those two values outside the HDD (for example in a password manager).

Always dry-run first:

~~~sh
export SBERDISK_SOURCE=/Volumes/Backup
export SBERDISK_HDD_UUID='...'
export SBERDISK_MARKER_ID='...'
export SBERDISK_REMOTE=sbercrypt:mirror
DRY_RUN=1 ./scripts/backup-sync
~~~

Then run without DRY_RUN. The script refuses to run if the source is /, the home
directory, a symlink, has no marker, has a different marker or UUID, or another
run holds the lock. It writes a log to ~/Library/Logs/sberdisk-bridge/backup.log
with mode 0600.

The actual command is equivalent to:

~~~sh
rclone-sberdisk sync /Volumes/Backup sbercrypt:mirror \
  --update --backup-dir sbercrypt:mirror-versions/2026-12-13T010203 \
  --max-delete 100 --create-empty-src-dirs --transfers 4 --checkers 4
~~~

Do not omit --update. Do not use plain sync with use_upload_time: every file
would look changed because its upload time is newer than its local mtime.

After a successful sync the script runs a recent pass: rclone copy with
--ignore-times and --max-age equal to the time since the previous run started.
This catches a file edited during the scan after it was uploaded, whose mtime is
within the one-second upload-time precision and which --update would otherwise
skip forever. The previous content of that file goes to <backup-dir>/recent.
The start time is kept in ~/.local/state/sberdisk-bridge/last-sync-start. Set
SBERDISK_RECENT_PASS=0 only if you accept that edge case. The pass may re-upload
files edited during the previous scan once; it never deletes anything.

## Version history and restore

--backup-dir keeps replaced and deleted objects in a dated folder on the same
crypt remote. The backend moves them server-side, so they are not re-uploaded.
The service trash also keeps objects for 30 days, but it is not a substitute for
a dated history.

Restore one file:

~~~sh
./scripts/rclone-sberdisk copy sbercrypt:mirror/photos/2026/a.jpg ./restore/
~~~

Restore a previous version:

~~~sh
./scripts/rclone-sberdisk copy \
  sbercrypt:mirror-versions/2026-12-12T020000/photos/2026/a.jpg ./restore/
~~~

Verify the result:

~~~sh
shasum -a 256 ./restore/a.jpg
~~~

There is no server-side hash. A full restore check means downloading the files
and comparing SHA-256; rclone check --size-only only compares sizes and is not an
integrity check.

## Empty directories, filters and the second cloud

--create-empty-src-dirs preserves empty directories; the backend supports them
and crypt passes them through. System metadata is excluded by the script
(.DS_Store, ._*, .Trashes, .Spotlight-V100, .fseventsd, $RECYCLE.BIN, System
Volume Information).

A second cloud is another crypt remote over another backend. Point a second
sync at it with the same source and its own password and history. The two clouds
must not share a crypt password or a config file.

## Known limits

- No resumable upload: an interrupted large file starts over. The path is
  reserved by the service for several minutes, so the backend uses a temporary
  name; a retry is safe but not incremental.
- No hashes, so sync and check are size/mtime based. use_upload_time plus
  --update catches normal edits; the wrapper's recent pass closes the
  same-second window, but an edit that deliberately keeps an old mtime is still
  missed.
- Rate limit 4 requests/second; initial upload of tens of thousands of files
  takes hours. Run it overnight and do not raise the limit without measuring.
- The API is undocumented and can change; the project is alpha. Keep the fork
  and test after every upstream update.
- The service rejects some punctuation and may temporarily block a client that
  probes unusual names. Crypt names are safe; the plain remote is not a place
  for hand-made names.
- The cookie is a full-access session. Do not use --dump headers, config show or
  verbose request logs with a real session.

## Live acceptance checklist

Run only against a unique test root and only with synthetic data. The detailed
list is in the audit. Minimum before calling the setup production-ready:

1. about, ls, mkdir, upload, download, rename, move, delete.
2. Crypt: nested names, encrypted names on the plain remote, restore, SHA-256.
3. Sync: first, no-op, add, same-size edit, rename, move, delete, restore,
   extra cloud file, empty directory.
4. --backup-dir: edit and delete versions, restore and decrypt.
5. Interrupt a large upload, rerun, compare SHA-256.
6. Expire the session and confirm a clear error.
7. 100 / 1,000 / 10,000 files and one large file, with the user's approval for
   space and traffic; record time, RSS and temp disk.