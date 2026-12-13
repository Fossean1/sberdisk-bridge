#!/bin/sh
# live-matrix — synthetic-data acceptance matrix for rclone-sberdisk.
# Creates a unique audit-YYYYMMDD-HHMMSS root, synthetic files only.
# Env: LIVE_KEEP=1 keep root, LIVE_LARGE_MB=N upload one N-MiB file (ask user first),
#      FAKE_URL=http://127.0.0.1:PORT point at fake service (rehearsal).
set -eu
cd "$(dirname "$0")/.."
stamp=$(date +%Y%m%d-%H%M%S)
root="audit-$stamp"
case "$root" in audit-*) ;; *) echo "refusing root $root" >&2; exit 1;; esac
work=$(mktemp -d "${TMPDIR:-/tmp}/live-matrix.XXXXXX")
trap 'rm -rf "$work"' EXIT INT TERM
mkdir -p "$work/src/sub" "$work/src/empty" "$work/conf" "$work/cache" "$work/restored"
export RCLONE_SBERDISK_CONFIG_DIR="$work/conf"
export RCLONE_SBERDISK_CACHE_DIR="$work/cache"
w=./scripts/rclone-sberdisk
extra=""
if [ -n "${FAKE_URL:-}" ]; then
	extra="api_url $FAKE_URL upload_url $FAKE_URL requests_per_second 0"
fi
# shellcheck disable=SC2086
$w config create sberdisk sberdisk use_upload_time true $extra >/dev/null 2>&1
$w config create sbercrypt crypt remote "sberdisk:$root" password test-password --obscure >/dev/null 2>&1
say() { printf 'LIVE %s\n' "$*"; }
fail() { say "FAIL: $*"; exit 1; }
check() {
	if [ "$2" = "$3" ]; then say "PASS $1"; else say "FAIL $1 expected=[$2] actual=[$3]"; exit 1; fi
}
say "work=$work root=$root"
$w about sbercrypt: >/dev/null 2>&1 || fail "about failed (session invalid?)"
say "PASS about"
printf 'alpha' > "$work/src/top.txt"
printf 'bravo-content' > "$work/src/sub/nested.txt"
head -c 100000 /dev/urandom > "$work/src/sub/random.bin"
touch -t 202001010000 "$work/src/top.txt" "$work/src/sub/nested.txt" "$work/src/sub/random.bin"
(cd "$work/src" && find . -type f -exec shasum -a 256 {} + | awk '{p=$2; sub(/^\.\//,"",p); print $1, p}' | sort -k2 > "$work/before.sha256")
say "initial sync"
$w sync "$work/src" sbercrypt:mirror --update --backup-dir "sbercrypt:versions/v1" --create-empty-src-dirs --max-delete 10 --stats 0 -v 2>&1 | tail -2
say "no-op sync"
out=$($w sync "$work/src" sbercrypt:mirror --update --backup-dir "sbercrypt:versions/v1" --create-empty-src-dirs --max-delete 10 --stats 0 -v 2>&1)
printf '%s\n' "$out" | grep -q 'nothing to transfer' || fail "no-op sync transferred something"
say "PASS no-op"
say "plain remote names must be encrypted"
plain=$($w lsf "sberdisk:$root" 2>/dev/null | head -3)
printf '%s\n' "$plain"
case "$plain" in *mirror*|*versions*) fail "plain names not encrypted";; esac
say "PASS encrypted names"
say "same-size edit with newer mtime"
sleep 1.2
printf 'Alpha' > "$work/src/top.txt"; touch "$work/src/top.txt"
$w sync "$work/src" sbercrypt:mirror --update --backup-dir "sbercrypt:versions/v2" --create-empty-src-dirs --max-delete 10 --stats 0 >/dev/null 2>&1
got=$($w cat sbercrypt:mirror/top.txt)
check "same-size edit" "Alpha" "$got"
prev=$($w cat sbercrypt:versions/v2/top.txt)
check "backup-dir previous version" "alpha" "$prev"
say "rename and delete"
mv "$work/src/sub/nested.txt" "$work/src/sub/renamed.txt"
rm "$work/src/sub/random.bin"
$w sync "$work/src" sbercrypt:mirror --update --backup-dir "sbercrypt:versions/v3" --create-empty-src-dirs --max-delete 10 --stats 0 >/dev/null 2>&1
got=$($w cat sbercrypt:mirror/sub/renamed.txt)
check "rename" "bravo-content" "$got"
if $w lsl sbercrypt:mirror/sub/random.bin >/dev/null 2>&1; then fail "deleted file still in mirror"; fi
say "PASS delete from mirror"
got=$($w cat sbercrypt:versions/v3/sub/random.bin | shasum -a 256 | awk '{print $1}')
want=$(awk '$2=="sub/random.bin"{print $1}' "$work/before.sha256")
check "deleted file kept in backup-dir (sha256)" "$want" "$got"
say "restore whole tree + SHA-256"
$w copy sbercrypt:mirror "$work/restored" --create-empty-src-dirs --stats 0 >/dev/null 2>&1
[ -d "$work/restored/empty" ] || fail "empty dir not restored"
(cd "$work/restored" && find . -type f -exec shasum -a 256 {} + | awk '{p=$2; sub(/^\.\//,"",p); print $1, p}' | sort -k2 > "$work/after.sha256")
(cd "$work/src" && find . -type f -exec shasum -a 256 {} + | awk '{p=$2; sub(/^\.\//,"",p); print $1, p}' | sort -k2 > "$work/src.sha256")
if diff -q "$work/src.sha256" "$work/after.sha256" >/dev/null; then say "PASS restore SHA-256"; else fail "restore SHA-256 mismatch"; fi
if [ "${LIVE_LARGE_MB:-0}" != "0" ]; then
	say "large file ${LIVE_LARGE_MB} MiB"
	head -c "$(( LIVE_LARGE_MB * 1048576 ))" /dev/urandom > "$work/src/big.bin"
	touch "$work/src/big.bin"
	want=$(shasum -a 256 "$work/src/big.bin" | awk '{print $1}')
	$w copy "$work/src/big.bin" sbercrypt:mirror/big.bin --stats 0 >/dev/null 2>&1
	got=$($w cat sbercrypt:mirror/big.bin | shasum -a 256 | awk '{print $1}')
	check "large file SHA-256" "$want" "$got"
fi
say "cleanup test root (unless LIVE_KEEP=1)"
if [ "${LIVE_KEEP:-0}" = "1" ]; then
	say "kept sberdisk:$root"
else
	$w purge "sbercrypt:mirror" >/dev/null 2>&1 || true
	$w purge "sbercrypt:versions" >/dev/null 2>&1 || true
	$w rmdir "sberdisk:$root" >/dev/null 2>&1 || true
	say "purged (service trash may keep objects 30 days)"
fi
say "ALL PASS root=$root"