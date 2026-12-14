// Package sberdisk is an rclone backend for SberDisk (sberdisk.ru) built on
// the sberdisk-bridge core client.
//
// It is unofficial and uses the same undocumented web API as the official web
// application. Authentication is a browser session cookie supplied by the
// user. Not affiliated with SberBank or the operator of the SberDisk service.
//
// Behavior of the service that has not been verified is avoided rather than
// guessed: files are never uploaded over an existing path (an update uploads
// a temporary file, moves the old one to the trash and renames the new one),
// reads at an offset skip bytes on the client instead of sending a Range
// header, and server-side moves are limited to renaming a file within its
// folder (other moves are done by rclone as copy and delete).
package sberdisk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/readers"

	"github.com/sergio-zerg/sberdisk-bridge/pkg/sberdisk"
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "sberdisk",
		Description: "SberDisk (unofficial)",
		NewFs:       NewFs,
		// Not part of rclone, so rclone's own overview table has no entry.
		Overview: &overview.BackendConfig{
			Backend:     "sberdisk",
			Name:        "SberDisk (unofficial)",
			Maintainers: "sergio-zerg",
			Hashes:      []string{},
			Precision:   int64(fs.ModTimeNotSupported),
		},
		Options: []fs.Option{{
			Name: "cookie",
			Help: `Session cookie.

The value of the "Cookie" request header copied from a browser where you are
logged in to SberDisk (DevTools → Network → any request to apigw.sberdisk.ru).
No password is ever used.`,
			Required:  true,
			Sensitive: true,
		}, {
			Name:     "requests_per_second",
			Help:     "Request rate limit. The service may limit or block accounts that load it.",
			Default:  float64(sberdisk.DefaultRequestsPerSecond),
			Advanced: true,
		}, {
			Name:     "api_url",
			Help:     "API endpoint. Leave blank normally.",
			Default:  sberdisk.DefaultAPIURL,
			Advanced: true,
			Hide:     fs.OptionHideConfigurator,
		}, {
			Name:     "upload_url",
			Help:     "Upload endpoint. Leave blank normally.",
			Default:  sberdisk.DefaultUploadURL,
			Advanced: true,
			Hide:     fs.OptionHideConfigurator,
		}, {
			Name:     "list_page_size",
			Help:     "Items per /files listing page. 100 is the observed service default; larger values are unconfirmed live and must be probed before use in production.",
			Default:  sberdisk.DefaultListPageSize,
			Advanced: true,
		}, {
			Name: "use_upload_time",
			Help: `Report the upload time as the modification time.

The service does not keep a file's original modification time. Without this
option rclone compares files by size only, so a change that keeps the size is
not seen. With it, rclone sync --update compares the local modification
time with the time the object was uploaded: an unchanged file has an older
local time and is skipped, a changed file has a newer one and is uploaded.

Do not use plain rclone sync with this option: every file would look
changed because its upload time is newer than its local modification time.`,
			Default:  false,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			// The client rejects control characters and the API speaks JSON.
			// Checked live 27.11.2026: the service rejects : * ? " < > | \
			// and # in names with 400 InvalidFiles.0.toPath and trims
			// spaces around names.
			Default: encoder.Base | encoder.EncodeCtl | encoder.EncodeDel | encoder.EncodeInvalidUtf8 |
				encoder.EncodeWin | encoder.EncodeBackSlash | encoder.EncodeHash |
				encoder.EncodeLeftSpace | encoder.EncodeRightSpace,
		}},
	})
}

// Options are the configuration of the backend.
type Options struct {
	Cookie    string               `config:"cookie"`
	RPS       float64              `config:"requests_per_second"`
	APIURL    string               `config:"api_url"`
	UploadURL string               `config:"upload_url"`
	Enc       encoder.MultiEncoder `config:"encoding"`
	// UseUploadTime reports the upload time as ModTime with 1 s precision.
	UseUploadTime bool `config:"use_upload_time"`
	// ListPageSize is the /files listing page size.
	ListPageSize int `config:"list_page_size"`
}

// Fs is a SberDisk remote.
type Fs struct {
	name     string
	root     string // relative to the disk root, no leading or trailing slash
	opt      Options
	features *fs.Features
	client   *sberdisk.Client

	// trashed holds IDs this Fs moved to the trash (int64 → time.Time).
	// Live (27.11.2026) a listing has shown a trashed file for more than 7 s,
	// so such IDs are hidden from listings for tombstoneTTL.
	trashed sync.Map

	// moved holds items this Fs moved out of a folder (movedKey → time.Time):
	// listings of the old folder can show them for a while, like trashed
	// ones, while the item (same ID) is already in its new folder.
	moved sync.Map
}

// movedKey is an item ID in the folder it was moved out of.
type movedKey struct {
	dir string
	id  int64
}

// fresh reports whether the time stored in m under key is within
// tombstoneTTL, forgetting it otherwise.
func fresh(m *sync.Map, key any) bool {
	v, ok := m.Load(key)
	if !ok {
		return false
	}

	at, _ := v.(time.Time) // only time.Time is stored
	if time.Since(at) > tombstoneTTL {
		m.Delete(key)

		return false
	}

	return true
}

// tombstoneTTL is how long a trashed ID stays hidden from listings.
const tombstoneTTL = 2 * time.Minute

// trash moves the item to the trash and remembers its ID. An item that is
// already in the trash gives an error matching sberdisk.ErrNotFound; its ID
// is remembered too.
func (f *Fs) trash(ctx context.Context, id int64) error {
	err := f.client.Trash(ctx, id)
	if err == nil || errors.Is(err, sberdisk.ErrNotFound) {
		f.trashed.Store(id, time.Now())
	}

	return err
}

// isTrashed reports whether this Fs trashed id within tombstoneTTL.
func (f *Fs) isTrashed(id int64) bool { return fresh(&f.trashed, id) }

// list lists the folder at the absolute path p without items this Fs trashed.
func (f *Fs) list(ctx context.Context, p string) ([]sberdisk.Item, error) {
	items, err := f.client.List(ctx, p)
	if err != nil {
		return nil, err
	}

	live := items[:0]

	for _, it := range items {
		if !f.isTrashed(it.ID) && !fresh(&f.moved, movedKey{p, it.ID}) {
			live = append(live, it)
		}
	}

	return live, nil
}

// stat finds the item at the absolute path p, skipping items this Fs trashed.
func (f *Fs) stat(ctx context.Context, p string) (sberdisk.Item, error) {
	items, err := f.list(ctx, path.Dir(p))
	if err != nil {
		return sberdisk.Item{}, err
	}

	name := path.Base(p)
	for _, it := range items {
		if it.Name == name {
			return it, nil
		}
	}

	return sberdisk.Item{}, fmt.Errorf("stat %s: %w", p, sberdisk.ErrNotFound)
}

// Object is a file on SberDisk.
type Object struct {
	fs      *Fs
	remote  string
	item    sberdisk.Item
	modTime time.Time
}

// NewFs creates a remote from its configuration.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}

	client, err := sberdisk.New(opt.Cookie,
		sberdisk.WithHTTPClient(fshttp.NewClient(ctx)),
		sberdisk.WithBaseURLs(opt.APIURL, opt.UploadURL),
		sberdisk.WithRateLimit(opt.RPS, max(1, int(opt.RPS))),
		sberdisk.WithListPageSize(opt.ListPageSize),
	)
	if err != nil {
		return nil, err
	}

	f := &Fs{name: name, root: strings.Trim(root, "/"), opt: *opt, client: client}

	if slices.Contains(strings.Split(f.root, "/"), "..") {
		return nil, fmt.Errorf("invalid root %q", root)
	}
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
		ReadMimeType:            true,
	}).Fill(ctx, f)

	if f.root == "" {
		return f, nil
	}

	it, err := client.Stat(ctx, f.abs(""))
	if err == nil && !it.IsFolder {
		f.root = strings.Trim(path.Dir(f.root), "/.")

		return f, fs.ErrorIsFile
	}

	return f, nil
}

// abs returns the absolute disk path of remote.
func (f *Fs) abs(remote string) string {
	return "/" + f.opt.Enc.FromStandardPath(path.Join(f.root, remote))
}

// Name of the remote.
func (f *Fs) Name() string { return f.name }

// Root of the remote.
func (f *Fs) Root() string { return f.root }

// String describes the remote.
func (f *Fs) String() string { return fmt.Sprintf("SberDisk root '%s'", f.root) }

// Precision of modification times. The service keeps only the upload time;
// unless use_upload_time is set, rclone falls back to comparing sizes.
func (f *Fs) Precision() time.Duration {
	if f.opt.UseUploadTime {
		return time.Second
	}

	return fs.ModTimeNotSupported
}

// Hashes are not provided by the service.
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// Features of the remote.
func (f *Fs) Features() *fs.Features { return f.features }

// List the objects and directories in dir.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	items, err := f.list(ctx, f.abs(dir))
	if errors.Is(err, sberdisk.ErrNotFound) {
		return nil, fs.ErrorDirNotFound
	}

	if err != nil {
		return nil, err
	}

	entries := make(fs.DirEntries, 0, len(items))

	for _, it := range items {
		if it.Name == "" || it.Name == "." || it.Name == ".." || strings.Contains(it.Name, "/") ||
			strings.ContainsFunc(it.Name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return nil, fmt.Errorf("invalid name %q from service in %q", it.Name, dir)
		}

		remote := path.Join(dir, f.opt.Enc.ToStandardName(it.Name))
		if it.IsFolder {
			entries = append(entries, fs.NewDir(remote, parseTime(it)).SetID(strconv.FormatInt(it.ID, 10)))

			continue
		}

		entries = append(entries, f.newObject(remote, it))
	}

	return entries, nil
}

func (f *Fs) newObject(remote string, it sberdisk.Item) *Object {
	return &Object{fs: f, remote: remote, item: it, modTime: parseTime(it)}
}

// parseTime reads the upload time; the format is undocumented, so the one
// seen on the live API and a few common layouts are tried, else now.
func parseTime(it sberdisk.Item) time.Time {
	for _, s := range []string{it.UploadedAt, it.CreatedAt} {
		// The live API sends "Fri Nov 27 2026 03:43:11 GMT+0000".
		for _, layout := range []string{"Mon Jan 02 2006 15:04:05 GMT-0700", time.RFC3339Nano, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t
			}
		}
	}

	return time.Now()
}

// NewObject finds the object at remote.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	it, err := f.stat(ctx, f.abs(remote))
	if errors.Is(err, sberdisk.ErrNotFound) {
		return nil, fs.ErrorObjectNotFound
	}

	if err != nil {
		return nil, err
	}

	if it.IsFolder {
		return nil, fs.ErrorIsDir
	}

	return f.newObject(remote, it), nil
}

// Put uploads in to the remote path of src, replacing an existing object.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if err := f.recoverRemote(ctx, src.Remote()); err != nil {
		return nil, err
	}

	existing, err := f.NewObject(ctx, src.Remote())

	switch {
	case err == nil:
		return existing, existing.Update(ctx, in, src, options...)
	case errors.Is(err, fs.ErrorObjectNotFound):
		return f.putNew(ctx, src.Remote(), in, src)
	default:
		return nil, err
	}
}

// putNew uploads a new object under a temporary name and renames it into
// place. Live (27.11.2026) an interrupted upload keeps its path reserved for
// more than four minutes (409 UploadReserveError), so a retry under the same
// name would fail; a fresh temporary name does not. Names that start with a
// dot are uploaded directly (see partialName).
func (f *Fs) putNew(ctx context.Context, remote string, in io.Reader, src fs.ObjectInfo) (*Object, error) {
	final := f.abs(remote)
	base := path.Base(final)

	tmpName, ok := partialName(base, randomSuffix())
	if !ok {
		return f.upload(ctx, remote, final, in, src)
	}

	tmp := path.Join(path.Dir(final), tmpName)

	o, err := f.upload(ctx, remote, tmp, in, src)
	if err != nil {
		return nil, err
	}

	if err := f.client.Rename(ctx, o.item.ID, base); err != nil {
		if trashErr := f.trash(ctx, o.item.ID); trashErr != nil {
			return nil, fmt.Errorf("rename %s: %w (and moving it to the trash: %w)", tmp, err, trashErr)
		}

		return nil, fmt.Errorf("rename %s: %w", tmp, err)
	}

	o.item.Name = base

	return o, nil
}

// PutStream uploads a stream of unknown size.
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

// upload stores in at the absolute path p (which must not exist) and returns
// the object for remote.
func (f *Fs) upload(ctx context.Context, remote, p string, in io.Reader, src fs.ObjectInfo) (*Object, error) {
	size := src.Size()

	// The service needs the size up front: spool streams of unknown size.
	if size < 0 {
		tmp, n, err := spool(in)
		if err != nil {
			return nil, err
		}

		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()

		in, size = tmp, n
	}

	// Like a browser, derive the type from the name: whether the service keeps
	// a type sent by the client is not verified.
	mimeType := fs.MimeTypeFromName(remote)

	res, err := f.client.Upload(ctx, p, in, size, mimeType)
	if err != nil {
		return nil, err
	}

	// Live, a listing right after an upload has missed the new file for
	// seconds, so the object is built from the upload answer when it has an
	// ID. Modification times are not supported, so nothing else is needed.
	if id, err := strconv.ParseInt(res.FileID, 10, 64); err == nil && res.Path != "" {
		it := sberdisk.Item{
			ID: id, Name: path.Base(res.Path), Dir: path.Dir(res.Path),
			Size: size, MimeType: mimeType, UploadedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}

		return f.newObject(remote, it), nil
	}

	it, err := f.statAfterUpload(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("stat after upload: %w", err)
	}

	return f.newObject(remote, it), nil
}

// statAfterUpload stats a freshly uploaded file when the upload answer had no
// usable ID. A listing right after an upload has missed the new file live, so
// a miss is retried a few times with a growing pause.
func (f *Fs) statAfterUpload(ctx context.Context, p string) (sberdisk.Item, error) {
	pause := uploadStatPause

	for attempt := 1; ; attempt++ {
		it, err := f.client.Stat(ctx, p)
		if err == nil || !errors.Is(err, sberdisk.ErrNotFound) || attempt == uploadStatAttempts {
			return it, err
		}

		select {
		case <-ctx.Done():
			return sberdisk.Item{}, ctx.Err()
		case <-time.After(pause):
		}

		pause *= 2
	}
}

// uploadStatAttempts and uploadStatPause bound statAfterUpload: 4 attempts
// wait 0.5+1+2 s at most.
var (
	uploadStatAttempts = 4
	uploadStatPause    = 500 * time.Millisecond
)

func spool(in io.Reader) (*os.File, int64, error) {
	tmp, err := os.CreateTemp("", "rclone-sberdisk-*")
	if err != nil {
		return nil, 0, err
	}

	n, err := io.Copy(tmp, in)
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}

	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())

		return nil, 0, err
	}

	return tmp, n, nil
}

// Mkdir creates dir and any missing parents.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	return f.mkdirAbs(ctx, f.abs(dir))
}

// mkdirAbs creates the folder at the absolute path p and any missing
// parents.
func (f *Fs) mkdirAbs(ctx context.Context, p string) error {
	if p == "/" {
		return nil
	}

	// Create each missing level from the top: the service needs the parent.
	for i := 1; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}

		err := f.client.Mkdir(ctx, p[:i])
		if err == nil || errors.Is(err, sberdisk.ErrExists) {
			continue
		}

		return err
	}

	it, err := f.client.Stat(ctx, p)
	if err != nil {
		return err
	}

	if !it.IsFolder {
		return fs.ErrorIsFile
	}

	return nil
}

// Rmdir removes dir if it is empty: it goes to the trash.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	p := f.abs(dir)
	if p == "/" {
		return errors.New("can't remove the root of the disk")
	}

	items, err := f.list(ctx, p)
	if errors.Is(err, sberdisk.ErrNotFound) {
		return fs.ErrorDirNotFound
	}

	if err != nil {
		return err
	}

	if len(items) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}

	it, err := f.stat(ctx, p)
	if errors.Is(err, sberdisk.ErrNotFound) {
		return fs.ErrorDirNotFound
	}

	if err != nil {
		return err
	}

	if err := f.trash(ctx, it.ID); err != nil {
		if errors.Is(err, sberdisk.ErrNotFound) {
			return fs.ErrorDirNotFound
		}

		return err
	}

	return nil
}

// Move moves src to remote: a rename within its folder, a move to another
// folder, or both. The service keeps the item's ID on a move. What the
// service cannot do directly returns fs.ErrorCantMove, and rclone copies and
// deletes instead: an existing item at remote, a changed file extension (the
// service keeps it on rename).
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	o, ok := src.(*Object)
	if !ok || o.fs.account() != f.account() {
		return nil, fs.ErrorCantMove
	}

	from, to := o.fs.abs(o.remote), f.abs(remote)
	name := path.Base(to)

	if sberdisk.RenamedName(o.item.Name, name, false) != name {
		return nil, fs.ErrorCantMove
	}

	if path.Dir(from) != path.Dir(to) {
		if err := f.mkdirAbs(ctx, path.Dir(to)); err != nil {
			return nil, err
		}
	}

	if err := f.moveItem(ctx, o.item.ID, from, to); err != nil {
		if errors.Is(err, sberdisk.ErrExists) {
			return nil, fs.ErrorCantMove // let rclone copy and delete instead
		}

		return nil, err
	}

	// A listing right after a change can lag live, so the object is built
	// from what is known.
	it := o.item
	it.Name = name

	return f.newObject(remote, it), nil
}

// moveItem moves the item id from the absolute path from to to: a rename
// when only the name changes, a move when only the folder changes. When both
// change it moves first and renames in the new folder; if the old name is
// taken there, it renames first and moves then. A failed second step undoes
// the first.
func (f *Fs) moveItem(ctx context.Context, id int64, from, to string) error {
	fromDir, toDir := path.Dir(from), path.Dir(to)
	oldName, name := path.Base(from), path.Base(to)

	switch {
	case fromDir == toDir && oldName == name:
		return nil
	case fromDir == toDir:
		return f.client.Rename(ctx, id, name)
	case oldName == name:
		return f.relocate(ctx, id, from, toDir)
	}

	err := f.relocate(ctx, id, from, toDir)
	if err == nil {
		if err = f.client.Rename(ctx, id, name); err == nil {
			return nil
		}

		if uerr := f.relocate(ctx, id, path.Join(toDir, oldName), fromDir); uerr != nil {
			fs.Errorf(f, "undo move of %s after a failed rename: %v", from, uerr)
		}

		return err
	}

	if !errors.Is(err, sberdisk.ErrExists) {
		return err
	}

	if err := f.client.Rename(ctx, id, name); err != nil {
		return err
	}

	if err := f.relocate(ctx, id, path.Join(fromDir, name), toDir); err != nil {
		if uerr := f.client.Rename(ctx, id, oldName); uerr != nil {
			fs.Errorf(f, "undo rename of %s after a failed move: %v", from, uerr)
		}

		return err
	}

	return nil
}

// relocate moves the item id at the absolute path from into the folder toDir
// and hides it from listings of its old folder for a while.
func (f *Fs) relocate(ctx context.Context, id int64, from, toDir string) error {
	if err := f.client.Move(ctx, from, toDir); err != nil {
		return err
	}

	f.moved.Store(movedKey{path.Dir(from), id}, time.Now())
	f.moved.Delete(movedKey{toDir, id}) // moved back: show it there again

	return nil
}

// Copy copies src to remote on the service. Only a copy under the same name
// into another folder is done there (the service copies under the source's
// name); otherwise, or when remote exists, fs.ErrorCantCopy makes rclone
// download and upload instead.
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	o, ok := src.(*Object)
	if !ok || o.fs.account() != f.account() {
		return nil, fs.ErrorCantCopy
	}

	from, to := o.fs.abs(o.remote), f.abs(remote)
	if path.Base(from) != path.Base(to) || path.Dir(from) == path.Dir(to) {
		return nil, fs.ErrorCantCopy
	}

	if err := f.mkdirAbs(ctx, path.Dir(to)); err != nil {
		return nil, err
	}

	if err := f.client.Copy(ctx, from, path.Dir(to)); err != nil {
		if errors.Is(err, sberdisk.ErrExists) {
			return nil, fs.ErrorCantCopy
		}

		return nil, err
	}

	it, err := f.statAfterUpload(ctx, to)
	if err != nil {
		return nil, fmt.Errorf("copy %s: copied, but not found after: %w", remote, err)
	}

	return f.newObject(remote, it), nil
}

// DirMove moves the folder srcRemote of src to dstRemote, with everything in
// it, by a rename, a move or both. dstRemote must not exist.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	sf, ok := src.(*Fs)
	if !ok || sf.account() != f.account() {
		return fs.ErrorCantDirMove
	}

	from, to := sf.abs(srcRemote), f.abs(dstRemote)
	if to == from {
		return fs.ErrorDirExists
	}

	if from == "/" || to == "/" || strings.HasPrefix(to, from+"/") {
		return fs.ErrorCantDirMove
	}

	it, err := f.dirMoveSource(ctx, sf, from, to)
	if err != nil {
		return err
	}

	if path.Dir(from) != path.Dir(to) {
		// The parent of to, which may be outside this remote's root.
		if err := f.mkdirAbs(ctx, path.Dir(to)); err != nil {
			return err
		}
	}

	if err := f.moveItem(ctx, it.ID, from, to); err != nil {
		if errors.Is(err, sberdisk.ErrExists) {
			return fs.ErrorDirExists
		}

		return err
	}

	return nil
}

// dirMoveSource checks a folder move: to must not exist, from must be a
// folder, which it returns.
func (f *Fs) dirMoveSource(ctx context.Context, sf *Fs, from, to string) (sberdisk.Item, error) {
	if _, err := f.stat(ctx, to); err == nil {
		return sberdisk.Item{}, fs.ErrorDirExists
	} else if !errors.Is(err, sberdisk.ErrNotFound) {
		return sberdisk.Item{}, err
	}

	it, err := sf.stat(ctx, from)
	if errors.Is(err, sberdisk.ErrNotFound) {
		return sberdisk.Item{}, fs.ErrorDirNotFound
	}

	if err != nil {
		return sberdisk.Item{}, err
	}

	if !it.IsFolder {
		return sberdisk.Item{}, fs.ErrorIsFile
	}

	return it, nil
}

// account identifies the account behind a remote: moves only work within one.
func (f *Fs) account() string { return f.opt.Cookie + "\x00" + f.opt.APIURL }

// About returns the storage usage.
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	q, err := f.client.About(ctx)
	if err != nil {
		return nil, err
	}

	free := q.Total - q.Used

	return &fs.Usage{Total: &q.Total, Used: &q.Used, Trashed: &q.Trash, Free: &free}, nil
}

// Fs returns the remote of the object.
func (o *Object) Fs() fs.Info { return o.fs }

// Remote path of the object.
func (o *Object) Remote() string { return o.remote }

// String describes the object.
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}

	return o.remote
}

// ModTime is the upload time.
func (o *Object) ModTime(context.Context) time.Time { return o.modTime }

// Size in bytes.
func (o *Object) Size() int64 { return o.item.Size }

// Hash is not supported.
func (o *Object) Hash(context.Context, hash.Type) (string, error) { return "", hash.ErrUnsupported }

// Storable reports that the object can be stored.
func (o *Object) Storable() bool { return true }

// MimeType reported by the service.
func (o *Object) MimeType(context.Context) string { return o.item.MimeType }

// ID of the object on the service.
func (o *Object) ID() string { return strconv.FormatInt(o.item.ID, 10) }

// SetModTime is not supported.
func (o *Object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

// Open downloads the object. Offsets are applied on the client.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	var offset, limit int64 = 0, -1

	for _, option := range options {
		switch x := option.(type) {
		case *fs.SeekOption:
			offset = x.Offset
		case *fs.RangeOption:
			offset, limit = x.Decode(o.item.Size)
		default:
			if option.Mandatory() {
				fs.Logf(o, "Unsupported mandatory option: %v", option)
			}
		}
	}

	rc, err := o.fs.client.OpenItem(ctx, o.item)
	if err != nil {
		return nil, err
	}

	if offset > 0 {
		if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
			_ = rc.Close()

			return nil, fmt.Errorf("skip to offset %d: %w", offset, err)
		}
	}

	return readers.NewLimitedReadCloser(rc, limit), nil
}

// Update replaces the content of the object. The new file is uploaded under a
// temporary name first, so a failed upload leaves the old file in place.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, _ ...fs.OpenOption) error {
	f := o.fs
	final := f.abs(o.remote)
	base := path.Base(final)

	// The rename below keeps the temporary file's extension, and how the
	// service treats names that start with a dot was not checked: for those,
	// the old version goes to the trash first and the new one is uploaded in
	// its place.
	tmpName, ok := partialName(base, randomSuffix())
	if !ok {
		if err := f.trashOld(ctx, o.item.ID); err != nil {
			return err
		}

		uploaded, err := f.upload(ctx, o.remote, final, in, src)
		if err != nil {
			return err
		}

		*o = *uploaded

		return nil
	}

	tmp := path.Join(path.Dir(final), tmpName)

	uploaded, err := f.upload(ctx, o.remote, tmp, in, src)
	if err != nil {
		return err
	}

	// Move the old version aside instead of trashing it: trashing first
	// (the old behavior) left the path empty if publishing the new file
	// then failed, with the old version only in the service trash. Renaming
	// aside keeps it addressable; it is trashed only once the new file is
	// in place, and restored if the publish rename fails.
	backupName := backupNameFor(base, randomSuffix())
	backupPath := path.Join(path.Dir(final), backupName)

	if err := f.client.Rename(ctx, o.item.ID, backupName); err != nil {
		_ = f.trash(ctx, uploaded.item.ID)

		return fmt.Errorf("move old version aside %s: %w", final, err)
	}

	if err := f.client.Rename(ctx, uploaded.item.ID, base); err != nil {
		if rbErr := f.client.Rename(ctx, o.item.ID, base); rbErr != nil {
			// A later Put recovers via recoverRemote (backup object still
			// in the folder, base missing).
			return fmt.Errorf("rename %s into place: %w (rollback of old version from %s: %w)", tmp, err, backupPath, rbErr)
		}

		_ = f.trash(ctx, uploaded.item.ID)

		return fmt.Errorf("rename %s into place: %w (old version restored)", tmp, err)
	}

	if err := f.trashOld(ctx, o.item.ID); err != nil {
		// The new version is in place; a leftover backup object is cleaned
		// up by recoverRemote on the next Put for this path.
		fs.Errorf(f, "trash replaced version of %s: %v", final, err)
	}

	// A listing right after a change can lag live, so the object is built
	// from what is known.
	it := uploaded.item
	it.Name = base
	*o = *f.newObject(o.remote, it)

	return nil
}

// partialName returns the temporary name putNew and Update upload to before
// renaming it to base. It keeps base's extension, because a rename keeps the old one
// ("x.sdpartial-1a2b.txt" and "Makefile~sdpartial-1a2b" renamed to "x.txt" and
// "Makefile" were checked live). ok is false for names that start with a dot.
func partialName(base, suffix string) (name string, ok bool) {
	if strings.HasPrefix(base, ".") {
		return "", false
	}

	ext := path.Ext(base)
	if ext == "" {
		return base + "~sdpartial-" + suffix, true
	}

	return strings.TrimSuffix(base, ext) + ".sdpartial-" + suffix + ext, true
}

// backupNameFor returns the aside name Update renames the old version to
// before publishing the new one (see backupBaseOf). It keeps the extension,
// like partialName, because a rename keeps the old file's extension.
func backupNameFor(base, suffix string) string {
	ext := path.Ext(base)
	if ext == "" {
		return base + "~sdbak-" + suffix
	}

	return strings.TrimSuffix(base, ext) + "~sdbak-" + suffix + ext
}

// tempBaseOf extracts the final base name from a temporary name made by
// partialName or backupNameFor. Markers carry an "sd" namespace so ordinary
// user files are vanishingly unlikely to match; anything else returns
// ok=false and is never touched by recovery. ok reports ext-less forms too.
func tempBaseOf(name, marker string) (string, bool) {
	idx := strings.Index(name, marker)
	if idx <= 0 {
		return "", false
	}

	rest := name[idx+len(marker):]
	hexPart, ext := rest, ""

	if dot := strings.Index(rest, "."); dot >= 0 {
		hexPart, ext = rest[:dot], rest[dot:]
	}

	if len(hexPart) != 12 {
		return "", false
	}

	if _, err := hex.DecodeString(hexPart); err != nil {
		return "", false
	}

	return name[:idx] + ext, true
}

// recoverRemote cleans up after a crashed Update for remote: a backup object
// ("~sdbak-") left while the final name is missing is renamed back into place;
// one left after a successful publish is trashed; leftover ".sdpartial-"
// uploads are trashed. Called by Put before the object is looked up.
func (f *Fs) recoverRemote(ctx context.Context, remote string) error {
	abs := f.abs(remote)
	dir, base := path.Dir(abs), path.Base(abs)

	items, err := f.list(ctx, dir)
	if err != nil {
		if errors.Is(err, sberdisk.ErrNotFound) {
			return nil
		}

		return err
	}

	baseExists := false

	for _, it := range items {
		if it.Name == base {
			baseExists = true

			break
		}
	}

	for _, it := range items {
		restored, err := f.recoverOne(ctx, it, abs, base, baseExists)
		if err != nil {
			return err
		}

		baseExists = baseExists || restored
	}

	return nil
}

// recoverOne handles one directory item during recovery and reports whether
// the final name exists afterwards (it renamed a backup object back).
// trashLeftover trashes a leftover temporary object, ignoring already-gone.
func (f *Fs) trashLeftover(ctx context.Context, it sberdisk.Item, label string) error {
	if err := f.trash(ctx, it.ID); err != nil && !errors.Is(err, sberdisk.ErrNotFound) {
		return fmt.Errorf("trash leftover %s %s: %w", label, it.Name, err)
	}

	return nil
}

func (f *Fs) recoverOne(ctx context.Context, it sberdisk.Item, abs, base string, baseExists bool) (bool, error) {
	if it.IsFolder {
		return false, nil // recovery only ever touches files it created
	}

	if it.Name == base {
		return true, nil
	}

	if bakBase, ok := tempBaseOf(it.Name, "~sdbak-"); ok && bakBase == base {
		if !baseExists {
			if err := f.client.Rename(ctx, it.ID, base); err != nil {
				return false, fmt.Errorf("recover %s from %s: %w", abs, it.Name, err)
			}

			return true, nil
		}

		if err := f.trashLeftover(ctx, it, "backup"); err != nil {
			return false, err
		}

		return false, nil
	}

	if partBase, ok := tempBaseOf(it.Name, ".sdpartial-"); ok && partBase == base {
		if err := f.trashLeftover(ctx, it, "partial"); err != nil {
			return false, err
		}

		return false, nil
	}

	if partBase, ok := tempBaseOf(it.Name, "~sdpartial-"); ok && partBase == base {
		if err := f.trashLeftover(ctx, it, "partial"); err != nil {
			return false, err
		}
	}

	return false, nil
}

func randomSuffix() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}

// Remove moves the object to the trash.
func (o *Object) Remove(ctx context.Context) error {
	if err := o.fs.trash(ctx, o.item.ID); err != nil {
		if errors.Is(err, sberdisk.ErrNotFound) {
			return fs.ErrorObjectNotFound
		}

		return err
	}

	return nil
}

// trashOld moves the old version of an updated object to the trash. One that
// is already in the trash (a listing can lag a delete) is not an error.
func (f *Fs) trashOld(ctx context.Context, id int64) error {
	if err := f.trash(ctx, id); err != nil && !errors.Is(err, sberdisk.ErrNotFound) {
		return fmt.Errorf("move old version to trash: %w", err)
	}

	return nil
}

var (
	_ fs.Fs          = (*Fs)(nil)
	_ fs.PutStreamer = (*Fs)(nil)
	_ fs.Mover       = (*Fs)(nil)
	_ fs.Abouter     = (*Fs)(nil)
	_ fs.Object      = (*Object)(nil)
	_ fs.MimeTyper   = (*Object)(nil)
	_ fs.IDer        = (*Object)(nil)
)
