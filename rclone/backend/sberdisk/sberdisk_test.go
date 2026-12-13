package sberdisk_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
	rcsync "github.com/rclone/rclone/fs/sync"
	"github.com/rclone/rclone/fstest/fstests"

	"github.com/sergio-zerg/sberdisk-bridge/internal/fakedisk"
	"github.com/sergio-zerg/sberdisk-bridge/rclone/backend/sberdisk"
)

// srv is the fake service when the tests run against it.
var srv *fakedisk.Server

// TestMain points the TestSberDisk remote at an in-memory fake of the service
// unless a real remote is configured with RCLONE_TEST_REAL=1.
// skipDotDot skips the fstests case for a file named "..": the client
// refuses names that read as ".." (see sberdisk.CleanPath), because live the
// service answered such a name with HTTP 403 and then blocked every request
// for minutes. An explicit -test.skip wins.
const skipDotDot = "^TestIntegration$/^FsMkdir$/^FsEncoding$/^dot_dot$"

// skipEncodingReal skips all of FsEncoding against the real service: its
// punctuation case also got HTTP 403 and a block of every request for minutes
// (27.11.2026), so probing name rules further would break the gentle-load rule.
const skipEncodingReal = "^TestIntegration$/^FsMkdir$/^FsEncoding$"

func TestMain(m *testing.M) {
	flag.Parse()

	if f := flag.Lookup("test.skip"); f != nil && f.Value.String() == "" {
		skip := skipDotDot
		if os.Getenv("RCLONE_TEST_REAL") != "" {
			skip = skipEncodingReal
		}

		_ = f.Value.Set(skip)
	}

	if os.Getenv("RCLONE_TEST_REAL") != "" {
		os.Exit(m.Run())
	}

	srv = fakedisk.Start()
	for k, v := range map[string]string{
		"RCLONE_CONFIG_TESTSBERDISK_TYPE":                "sberdisk",
		"RCLONE_CONFIG_TESTSBERDISK_COOKIE":              fakedisk.Cookie,
		"RCLONE_CONFIG_TESTSBERDISK_API_URL":             srv.URL,
		"RCLONE_CONFIG_TESTSBERDISK_UPLOAD_URL":          srv.URL,
		"RCLONE_CONFIG_TESTSBERDISK_REQUESTS_PER_SECOND": "0",
		// crypt on top of SberDisk, as users are expected to run it.
		"RCLONE_CONFIG_TESTSBERDISKCRYPT_TYPE":     "crypt",
		"RCLONE_CONFIG_TESTSBERDISKCRYPT_REMOTE":   "TestSberDisk:crypt",
		"RCLONE_CONFIG_TESTSBERDISKCRYPT_PASSWORD": obscure.MustObscure("test-password"),
		// Same remote with upload-time modification times, for sync tests.
		"RCLONE_CONFIG_TESTSBERDISKTIME_TYPE":                "sberdisk",
		"RCLONE_CONFIG_TESTSBERDISKTIME_COOKIE":              fakedisk.Cookie,
		"RCLONE_CONFIG_TESTSBERDISKTIME_API_URL":             srv.URL,
		"RCLONE_CONFIG_TESTSBERDISKTIME_UPLOAD_URL":          srv.URL,
		"RCLONE_CONFIG_TESTSBERDISKTIME_REQUESTS_PER_SECOND": "0",
		"RCLONE_CONFIG_TESTSBERDISKTIME_USE_UPLOAD_TIME":     "true",
		"RCLONE_CONFIG_TESTSBERDISKTIMECRYPT_TYPE":           "crypt",
		"RCLONE_CONFIG_TESTSBERDISKTIMECRYPT_REMOTE":         "TestSberDiskTime:time-crypt",
		"RCLONE_CONFIG_TESTSBERDISKTIMECRYPT_PASSWORD":       obscure.MustObscure("test-password"),
	} {
		_ = os.Setenv(k, v)
	}

	code := m.Run()

	srv.Close()
	os.Exit(code)
}

// TestIntegration runs the standard rclone backend test suite.
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestSberDisk:",
		NilObject:  (*sberdisk.Object)(nil),
	})
}

// TestIntegrationCrypt runs the suite through rclone's crypt backend.
// TestIntegrationCrypt runs fstests through crypt: on the fake, or live when
// a TestSberDiskCrypt: remote is configured (RCLONE_CONFIG_TESTSBERDISKCRYPT_*).
func TestIntegrationCrypt(t *testing.T) {
	if srv == nil && os.Getenv("RCLONE_CONFIG_TESTSBERDISKCRYPT_TYPE") == "" {
		t.Skip("live: configure the TestSberDiskCrypt: remote")
	}

	fstests.Run(t, &fstests.Opt{
		RemoteName:                   "TestSberDiskCrypt:",
		NilObject:                    (*crypt.Object)(nil),
		UnimplementableFsMethods:     []string{"OpenWriterAt", "OpenChunkWriter"},
		UnimplementableObjectMethods: []string{"MimeType"},
	})
}

// newFs returns a remote rooted at a fresh folder of the fake.
func newFs(t *testing.T, root string) fs.Fs {
	t.Helper()

	if srv == nil {
		t.Skip("runs against the fake only")
	}

	f, err := fs.NewFs(t.Context(), "TestSberDisk:"+root)
	if err != nil {
		t.Fatalf("NewFs: %v", err)
	}

	return f
}

func put(ctx context.Context, t *testing.T, f fs.Fs, remote, content string) fs.Object {
	t.Helper()

	src := object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, f)

	o, err := f.Put(ctx, strings.NewReader(content), src)
	if err != nil {
		t.Fatalf("Put %s: %v", remote, err)
	}

	return o
}

func TestUpdateLeavesNoPartialFile(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-update")

	put(ctx, t, f, "a.txt", "old")
	put(ctx, t, f, "a.txt", "new content") // goes through Update

	data, ok := srv.File("/unit-update/a.txt")
	if !ok || string(data) != "new content" {
		t.Fatalf("content = %q, %v", data, ok)
	}

	for _, p := range srv.Paths() {
		if strings.HasPrefix(p, "/unit-update/") && strings.Contains(p, "partial-") {
			t.Fatalf("temporary file left behind: %s", p)
		}
	}
}

// TestMove covers a rename, a move to another folder (the ID is kept, live
// 28.11.2026), a move and rename at once, and what falls back to copy and
// delete.
func TestMove(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-move")
	mover, ok := f.(fs.Mover)

	if !ok {
		t.Fatal("backend does not implement fs.Mover")
	}

	o := put(ctx, t, f, "dir/a.txt", "x")

	moved, err := mover.Move(ctx, o, "dir/b.txt")
	if err != nil {
		t.Fatalf("Move within folder: %v", err)
	}

	if moved.Remote() != "dir/b.txt" || srv.Exists("/unit-move/dir/a.txt") || !srv.Exists("/unit-move/dir/b.txt") {
		t.Fatalf("after rename: remote %s, paths %v", moved.Remote(), srv.Paths())
	}

	across, err := mover.Move(ctx, moved, "other/b.txt")
	if err != nil {
		t.Fatalf("Move across folders: %v", err)
	}

	if idOf(t, across) != idOf(t, moved) || !srv.Exists("/unit-move/other/b.txt") {
		t.Fatalf("after move: ID %s (was %s), paths %v", idOf(t, across), idOf(t, moved), srv.Paths())
	}

	// The listing of the old folder must not show it any more.
	entries, err := f.List(ctx, "dir")
	if err != nil || len(entries) != 0 {
		t.Fatalf("old folder after move: %v, %v", entries, err)
	}

	both, err := mover.Move(ctx, across, "third/c.txt")
	if err != nil || !srv.Exists("/unit-move/third/c.txt") || srv.Exists("/unit-move/other/b.txt") {
		t.Fatalf("Move and rename: %v, paths %v", err, srv.Paths())
	}

	testMoveFallbacks(ctx, t, f, both)
}

// testMoveFallbacks checks the moves the service cannot do: rclone copies
// and deletes for them.
func testMoveFallbacks(ctx context.Context, t *testing.T, f fs.Fs, both fs.Object) {
	t.Helper()

	mover, _ := f.(fs.Mover)

	// The service keeps a file's extension on rename: rclone copies instead.
	if _, err := mover.Move(ctx, both, "third/c.md"); !errors.Is(err, fs.ErrorCantMove) {
		t.Fatalf("Move with a new extension error = %v, want ErrorCantMove", err)
	}

	// Onto an existing file: rclone copies and deletes instead.
	put(ctx, t, f, "fourth/c.txt", "y")

	if _, err := mover.Move(ctx, both, "fourth/c.txt"); !errors.Is(err, fs.ErrorCantMove) {
		t.Fatalf("Move onto an existing file error = %v, want ErrorCantMove", err)
	}
}

func TestPutStreamOfUnknownSize(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-stream")
	content := bytes.Repeat([]byte("abc"), 1000)

	src := object.NewStaticObjectInfo("s.bin", time.Now(), -1, true, nil, f)

	o, err := f.Features().PutStream(ctx, io.NopCloser(bytes.NewReader(content)), src)
	if err != nil {
		t.Fatalf("PutStream: %v", err)
	}

	if o.Size() != int64(len(content)) {
		t.Fatalf("size = %d, want %d", o.Size(), len(content))
	}

	data, _ := srv.File("/unit-stream/s.bin")
	if !bytes.Equal(data, content) {
		t.Fatal("stored content differs")
	}
}

func TestAbout(t *testing.T) {
	f := newFs(t, "")

	u, err := f.Features().About(t.Context())
	if err != nil {
		t.Fatalf("About: %v", err)
	}

	if u.Total == nil || u.Used == nil || u.Free == nil || *u.Free != *u.Total-*u.Used {
		t.Fatalf("usage = %+v", u)
	}
}

func TestTrashedHiddenWhileListingLags(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-ghost")

	srv.KeepTrashedListed(100)
	t.Cleanup(func() { srv.KeepTrashedListed(0) })

	o := put(ctx, t, f, "a.txt", "old")
	if err := o.Remove(ctx); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if _, err := f.NewObject(ctx, "a.txt"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("NewObject after Remove error = %v, want ErrorObjectNotFound", err)
	}

	entries, err := f.List(ctx, "")
	if err != nil || len(entries) != 0 {
		t.Fatalf("List after Remove = %v, %v; want empty", entries, err)
	}

	// Removing it again: the service answers ErrorPostDelete.
	if err := o.Remove(ctx); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("second Remove error = %v, want ErrorObjectNotFound", err)
	}

	// A new upload under the same name is a fresh file, not an update of the
	// trashed one.
	put(ctx, t, f, "a.txt", "new")

	if data, ok := srv.File("/unit-ghost/a.txt"); !ok || string(data) != "new" {
		t.Fatalf("content = %q, %v", data, ok)
	}

	if err := f.Rmdir(ctx, ""); !errors.Is(err, fs.ErrorDirectoryNotEmpty) {
		t.Fatalf("Rmdir of a non-empty folder error = %v", err)
	}
}

func idOf(t *testing.T, o fs.Object) string {
	t.Helper()

	ider, ok := o.(fs.IDer)
	if !ok {
		t.Fatalf("%v has no ID", o)
	}

	return ider.ID()
}

// useSyncConfig applies changes to rclone's global config for one test and
// restores it afterwards. The tests that use it are not parallel.
func useSyncConfig(t *testing.T, change func(*fs.ConfigInfo)) {
	t.Helper()

	old := *fs.GetConfig(t.Context())
	t.Cleanup(func() { *fs.GetConfig(t.Context()) = old })
	// fstests leave errors in the global accounting stats; sync then refuses
	// to delete anything. Start each test with a clean count.
	accounting.Stats(t.Context()).ResetErrors()
	change(fs.GetConfig(t.Context()))
}

// writeFile writes content and sets the modification time.
func writeFile(t *testing.T, p, content string, modTime time.Time) {
	t.Helper()

	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}

	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatalf("chtimes %s: %v", p, err)
	}
}

// readObject returns the content of a remote object.
func readObject(t *testing.T, f fs.Fs, remote string) string {
	t.Helper()

	o, err := f.NewObject(t.Context(), remote)
	if err != nil {
		t.Fatalf("NewObject %s: %v", remote, err)
	}

	rc, err := o.Open(t.Context())
	if err != nil {
		t.Fatalf("Open %s: %v", remote, err)
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", remote, err)
	}

	return string(data)
}

// TestSyncDetectsSameSizeChange is the regression test for a backup that
// silently keeps an old file: without use_upload_time rclone compares sizes
// only, so a same-size edit is not transferred.
func TestSyncDetectsSameSizeChange(t *testing.T) {
	ctx := t.Context()
	useSyncConfig(t, func(ci *fs.ConfigInfo) { ci.UpdateOlder = true })

	srcDir := t.TempDir()
	src, err := fs.NewFs(ctx, srcDir)
	if err != nil {
		t.Fatalf("source Fs: %v", err)
	}

	dst, err := fs.NewFs(ctx, "TestSberDiskTime:sync-samesize")
	if err != nil {
		t.Fatalf("destination Fs: %v", err)
	}

	p := filepath.Join(srcDir, "a.bin")
	writeFile(t, p, "AAAA", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "AAAA" {
		t.Fatalf("after first sync = %q", got)
	}

	first, err := dst.NewObject(ctx, "a.bin")
	if err != nil {
		t.Fatalf("stat after first sync: %v", err)
	}

	// The precision is one second: leave it before the edit.
	time.Sleep(1100 * time.Millisecond)

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	second, err := dst.NewObject(ctx, "a.bin")
	if err != nil {
		t.Fatalf("stat after second sync: %v", err)
	}

	if !second.ModTime(ctx).Equal(first.ModTime(ctx)) {
		t.Fatalf("unchanged file was uploaded again: %v -> %v", first.ModTime(ctx), second.ModTime(ctx))
	}

	writeFile(t, p, "BBBB", time.Now())

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after same-size edit: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "BBBB" {
		t.Fatalf("same-size edit not synced: got %q, want %q", got, "BBBB")
	}
}

// TestSyncCryptSameSizeChange checks the same through rclone crypt: names and
// content are encrypted, and the size of the ciphertext is unchanged.
func TestSyncCryptSameSizeChange(t *testing.T) {
	ctx := t.Context()
	useSyncConfig(t, func(ci *fs.ConfigInfo) { ci.UpdateOlder = true })

	srcDir := t.TempDir()
	src, err := fs.NewFs(ctx, srcDir)
	if err != nil {
		t.Fatalf("source Fs: %v", err)
	}

	dst, err := fs.NewFs(ctx, "TestSberDiskTimeCrypt:sync-crypt")
	if err != nil {
		t.Fatalf("crypt Fs: %v", err)
	}

	p := filepath.Join(srcDir, "secret.bin")
	writeFile(t, p, "AAAA", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	if got := readObject(t, dst, "secret.bin"); got != "AAAA" {
		t.Fatalf("after first sync = %q", got)
	}

	time.Sleep(1100 * time.Millisecond)

	writeFile(t, p, "BBBB", time.Now())

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after same-size edit: %v", err)
	}

	if got := readObject(t, dst, "secret.bin"); got != "BBBB" {
		t.Fatalf("same-size edit not synced through crypt: got %q", got)
	}
}

// TestSyncBackupDirCrypt checks --backup-dir on top of crypt: a replaced file
// and a deleted file are kept in the backup folder, and the current folder
// has the new state.
func TestSyncBackupDirCrypt(t *testing.T) {
	ctx := t.Context()
	useSyncConfig(t, func(ci *fs.ConfigInfo) {
		ci.UpdateOlder = true
		ci.BackupDir = "TestSberDiskTimeCrypt:backup/1"
	})

	srcDir := t.TempDir()
	src, err := fs.NewFs(ctx, srcDir)
	if err != nil {
		t.Fatalf("source Fs: %v", err)
	}

	dst, err := fs.NewFs(ctx, "TestSberDiskTimeCrypt:sync-backup")
	if err != nil {
		t.Fatalf("crypt Fs: %v", err)
	}

	backup, err := fs.NewFs(ctx, "TestSberDiskTimeCrypt:backup/1")
	if err != nil {
		t.Fatalf("backup Fs: %v", err)
	}

	p := filepath.Join(srcDir, "a.bin")
	writeFile(t, p, "OLD!", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	time.Sleep(1100 * time.Millisecond)

	writeFile(t, p, "NEW!", time.Now())

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after edit: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "NEW!" {
		t.Fatalf("current content = %q", got)
	}

	if got := readObject(t, backup, "a.bin"); got != "OLD!" {
		t.Fatalf("previous version = %q, want OLD!", got)
	}

	// A deletion must be kept too, in a fresh backup folder.
	useSyncConfig(t, func(ci *fs.ConfigInfo) {
		ci.UpdateOlder = true
		ci.BackupDir = "TestSberDiskTimeCrypt:backup/2"
	})

	if err := os.Remove(p); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after delete: %v", err)
	}

	if _, err := dst.NewObject(ctx, "a.bin"); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("deleted file is still current: %v", err)
	}

	backup2, err := fs.NewFs(ctx, "TestSberDiskTimeCrypt:backup/2")
	if err != nil {
		t.Fatalf("second backup Fs: %v", err)
	}

	if got := readObject(t, backup2, "a.bin"); got != "NEW!" {
		t.Fatalf("deleted file in backup = %q, want NEW!", got)
	}
}

// TestSyncUpdateMissesPreservedMtime is a known-limitation test (issue #8):
// with --update, a change whose mtime was preserved (cp -p, restore, unzip)
// is older than the remote upload time and is skipped, even when the size
// changed. The HDD is not the source of truth for such files until a
// persistent local checksum index exists. scripts/backup-sync's recent pass
// only closes the same-second window, not a deliberately old mtime.
func TestSyncUpdateMissesPreservedMtime(t *testing.T) {
	ctx := t.Context()
	useSyncConfig(t, func(ci *fs.ConfigInfo) { ci.UpdateOlder = true })

	srcDir := t.TempDir()
	src, err := fs.NewFs(ctx, srcDir)
	if err != nil {
		t.Fatalf("source Fs: %v", err)
	}

	dst, err := fs.NewFs(ctx, "TestSberDiskTime:sync-preserved-mtime")
	if err != nil {
		t.Fatalf("destination Fs: %v", err)
	}

	p := filepath.Join(srcDir, "a.bin")
	writeFile(t, p, "AAAA", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "AAAA" {
		t.Fatalf("after first sync = %q", got)
	}

	// Same-size change with the old mtime preserved (e.g. cp -p).
	writeFile(t, p, "BBBB", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after preserved-mtime edit: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "BBBB" {
		// Known limitation, see issue #8. If this starts passing, update the
		// audit and prefer the new behaviour.
		t.Logf("known limitation: preserved-mtime same-size edit missed, cloud still %q", got)
	}

	// Even a size change is missed under --update when the mtime is older
	// than the upload time: rclone skips anything not newer than the dest.
	writeFile(t, p, "ZZ", time.Now().Add(-2*time.Hour))

	if err := rcsync.Sync(ctx, dst, src, true); err != nil {
		t.Fatalf("sync after preserved-mtime resize: %v", err)
	}

	if got := readObject(t, dst, "a.bin"); got != "ZZ" {
		t.Logf("known limitation: preserved-mtime resize missed, cloud still %q", got)
	}
}

// leftovers returns fake paths holding a backup or partial temporary file.
func leftovers(t *testing.T, root string) []string {
	t.Helper()

	var out []string

	for _, p := range srv.Paths() {
		if strings.HasPrefix(p, "/"+root+"/") && (strings.Contains(p, "~bak-") || strings.Contains(p, "partial-")) {
			out = append(out, p)
		}
	}

	return out
}

// TestUpdateRollbackRestoresOldVersion is the fault-injection test for
// issue #5: when publishing the new file fails, the old version (renamed
// aside, not trashed) is renamed back into place.
func TestUpdateRollbackRestoresOldVersion(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-rollback")

	put(ctx, t, f, "a.txt", "OLD")

	// Rename 1 (old -> backup) succeeds, rename 2 (new -> a.txt) fails,
	// rename 3 (rollback) succeeds.
	srv.FailRenames(1, 1)

	src := object.NewStaticObjectInfo("a.txt", time.Now(), 3, true, nil, f)

	if _, err := f.Put(ctx, strings.NewReader("NEW"), src); err == nil {
		t.Fatal("Put with failing publish rename: want error")
	}

	if data, ok := srv.File("/unit-rollback/a.txt"); !ok || string(data) != "OLD" {
		t.Fatalf("after failed publish: content = %q, ok=%v; want OLD restored (paths: %v)", data, ok, srv.Paths())
	}

	if lo := leftovers(t, "unit-rollback"); len(lo) != 0 {
		t.Fatalf("leftovers after rollback: %v", lo)
	}

	// A retry publishes normally.
	put(ctx, t, f, "a.txt", "NEW")

	if data, _ := srv.File("/unit-rollback/a.txt"); string(data) != "NEW" {
		t.Fatalf("after retry: content = %q, want NEW", data)
	}

	if lo := leftovers(t, "unit-rollback"); len(lo) != 0 {
		t.Fatalf("leftovers after retry: %v", lo)
	}
}

// TestUpdateCrashRecovery simulates a crash between moving the old version
// aside and publishing the new one (both the publish and the rollback rename
// fail): the next Put must restore the old version from the backup object
// and then complete the update.
func TestUpdateCrashRecovery(t *testing.T) {
	ctx := t.Context()
	f := newFs(t, "unit-crash")

	put(ctx, t, f, "a.txt", "OLD")

	// Rename 1 succeeds; renames 2 (publish) and 3 (rollback) fail.
	srv.FailRenames(1, 2)

	src := object.NewStaticObjectInfo("a.txt", time.Now(), 3, true, nil, f)

	if _, err := f.Put(ctx, strings.NewReader("NEW"), src); err == nil {
		t.Fatal("Put with failing publish+rollback: want error")
	}

	if _, ok := srv.File("/unit-crash/a.txt"); ok {
		t.Fatal("final path exists after crash simulation; want only the backup object")
	}

	if lo := leftovers(t, "unit-crash"); len(lo) == 0 {
		t.Fatal("want a leftover backup/partial object after the simulated crash")
	}

	// Next Put recovers the old version, then updates it.
	put(ctx, t, f, "a.txt", "NEW")

	if data, _ := srv.File("/unit-crash/a.txt"); string(data) != "NEW" {
		t.Fatalf("after recovery put: content = %q, want NEW", data)
	}

	if lo := leftovers(t, "unit-rollback"); len(lo) != 0 {
		t.Fatalf("leftovers after recovery: %v", lo)
	}
}
