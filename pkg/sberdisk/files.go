package sberdisk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
)

// listPageSize is kept for tests that size fixtures by page.
const listPageSize = DefaultListPageSize

// Item is a file or folder on the disk.
type Item struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	// Dir is the folder that contains the item, e.g. "/" or "/photos".
	Dir         string `json:"filePath"`
	Size        int64  `json:"bytes"`
	IsFolder    bool   `json:"isFolder"`
	CreatedAt   string `json:"createdAt"`
	UploadedAt  string `json:"uploadAt"`
	DownloadURL string `json:"downloadUrl"`
}

// Path returns the absolute path of the item.
func (it Item) Path() string {
	return path.Join(it.Dir, it.Name)
}

// Quota is the storage usage of the account, in bytes.
type Quota struct {
	Total int64
	Used  int64
	Trash int64
}

// CleanPath validates and normalizes a remote path. Remote paths are
// absolute, slash-separated and must not contain control characters.
func CleanPath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q is not absolute", ErrInvalidPath, p)
	}

	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: %q contains a control character", ErrInvalidPath, p)
		}
	}

	// Reject ".." and its lookalikes before Clean: Clean would silently
	// resolve them away ("/a/../b" -> "/b"), hiding the attempt, and a name
	// that reaches the service as ".." (Rename) provoked a 403 block live.
	if slices.ContainsFunc(strings.Split(p, "/"), looksLikeDotDot) {
		return "", fmt.Errorf("%w: %q has a name that looks like \"..\"", ErrInvalidPath, p)
	}

	return path.Clean(p), nil
}

// dotLookalikes maps characters that look like a full stop to ".".
var dotLookalikes = strings.NewReplacer("\uff0e", ".", "\u2024", ".", "\ufe52", ".")

// looksLikeDotDot reports whether name reads as ".." once dot lookalikes
// are replaced. Live (27.11.2026) creating a folder named "．．" (fullwidth
// dots) got HTTP 403 and then every request got 403 for minutes, so such
// names are refused before they reach the service.
func looksLikeDotDot(name string) bool {
	return dotLookalikes.Replace(name) == ".."
}

// List returns the items in the folder dir.
func (c *Client) List(ctx context.Context, dir string) ([]Item, error) {
	dir, err := CleanPath(dir)
	if err != nil {
		return nil, err
	}

	var items []Item

	// pageSize may be lowered below if the service caps cnt below what was
	// requested (only probed when the caller raised it above the default):
	// a short first page is otherwise ambiguous between end-of-list and cap.
	pageSize := c.pageSize

	for page := 1; ; page++ {
		if page > 100000 {
			return nil, fmt.Errorf("list %s: too many pages", dir)
		}

		q := url.Values{
			"cnt":    {strconv.Itoa(pageSize)},
			"page":   {strconv.Itoa(page)},
			"parent": {dir},
		}

		var resp struct {
			Data []Item `json:"data"`
		}

		if err := c.doJSON(ctx, http.MethodGet, c.apiURL+"/files?"+q.Encode(), nil, &resp); err != nil {
			return nil, fmt.Errorf("list %s: %w", dir, err)
		}

		items = append(items, resp.Data...)

		if page == 1 && pageSize > DefaultListPageSize && len(resp.Data) > 0 && len(resp.Data) < pageSize {
			pageSize = len(resp.Data)
		}

		if len(resp.Data) < pageSize {
			return items, nil
		}
	}
}

// Stat returns the item at path p.
func (c *Client) Stat(ctx context.Context, p string) (Item, error) {
	p, err := CleanPath(p)
	if err != nil {
		return Item{}, err
	}

	if p == "/" {
		return Item{Name: "", Dir: "/", IsFolder: true}, nil
	}

	items, err := c.List(ctx, path.Dir(p))
	if err != nil {
		return Item{}, err
	}

	name := path.Base(p)
	for _, it := range items {
		if it.Name == name {
			return it, nil
		}
	}

	return Item{}, fmt.Errorf("stat %s: %w", p, ErrNotFound)
}

// Mkdir creates the folder p. Its parent must exist. It returns an error
// matching ErrExists if the folder already exists.
func (c *Client) Mkdir(ctx context.Context, p string) error {
	p, err := CleanPath(p)
	if err != nil {
		return err
	}

	if p == "/" {
		return fmt.Errorf("mkdir /: %w", ErrExists)
	}

	body := map[string]any{
		"filePath":   path.Dir(p),
		"fileName":   path.Base(p),
		"autoRename": false,
	}

	if err := c.doJSON(ctx, http.MethodPost, c.apiURL+"/files/create", body, nil); err != nil {
		return fmt.Errorf("mkdir %s: %w", p, err)
	}

	return nil
}

// Move moves the file or folder at from into the folder toDir, keeping its
// name. toDir must exist. An item of the same name already there is an
// error (the service is not asked to rename).
func (c *Client) Move(ctx context.Context, from, toDir string) error {
	return c.transfer(ctx, "move", from, toDir)
}

// Copy copies the file or folder at from into the folder toDir, keeping its
// name; a folder is copied with everything in it. toDir must exist. An item
// of the same name already there is an error matching ErrExists: the service
// itself answers such a copy with success and does nothing (live 28.11.2026),
// so Copy checks the folder first.
func (c *Client) Copy(ctx context.Context, from, toDir string) error {
	p, err := CleanPath(from)
	if err != nil {
		return err
	}

	d, err := CleanPath(toDir)
	if err != nil {
		return err
	}

	if _, err := c.Stat(ctx, path.Join(d, path.Base(p))); err == nil {
		return fmt.Errorf("copy %s to %s: %w", p, d, ErrExists)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}

	return c.transfer(ctx, "copy", p, d)
}

// transfer posts /files/move or /files/copy in the web app's format
// ({files: [{fromPath, toPath}], autoRename}, read from its code 28.11.2026).
func (c *Client) transfer(ctx context.Context, op, from, toDir string) error {
	from, err := CleanPath(from)
	if err != nil {
		return err
	}

	toDir, err = CleanPath(toDir)
	if err != nil {
		return err
	}

	if from == "/" {
		return fmt.Errorf("%s /: %w", op, ErrInvalidPath)
	}

	body := map[string]any{
		"files":      []map[string]string{{"fromPath": from, "toPath": toDir}},
		"autoRename": false,
	}

	if err := c.doJSON(ctx, http.MethodPost, c.apiURL+"/files/"+op, body, nil); err != nil {
		return fmt.Errorf("%s %s to %s: %w", op, from, toDir, err)
	}

	return nil
}

// Trash moves the items with the given IDs to the trash. Items stay in the
// trash for 30 days before the service may delete them.
func (c *Client) Trash(ctx context.Context, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}

	body := map[string]any{"fileIds": ids}
	if err := c.doJSON(ctx, http.MethodPost, c.apiURL+"/files/delete", body, nil); err != nil {
		return fmt.Errorf("trash %v: %w", ids, err)
	}

	return nil
}

// RenamedName returns the name an item gets when it is renamed from oldName
// to newName. Checked live 27.11.2026: a file keeps its extension, so the
// extension of newName is dropped and that of oldName kept ("a.partial" to
// "a.txt" gives "a.partial", "d.txt" to "e" gives "e.txt"); a file without an
// extension and a folder take newName whole. Names that start with a dot were
// not checked.
func RenamedName(oldName, newName string, isFolder bool) string {
	ext := path.Ext(oldName)
	if isFolder || ext == "" {
		return newName
	}

	return strings.TrimSuffix(newName, path.Ext(newName)) + ext
}

// Rename renames the item with the given ID in place. A file keeps its
// extension: see RenamedName.
func (c *Client) Rename(ctx context.Context, id int64, newName string) error {
	if newName == "" || newName == "." || strings.TrimSpace(newName) != newName ||
		strings.ContainsAny(newName, "/\\") || looksLikeDotDot(newName) ||
		strings.ContainsFunc(newName, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("%w: bad name %q", ErrInvalidPath, newName)
	}

	body := map[string]any{"fileName": newName, "autoRename": false}
	u := c.apiURL + "/files/rename/" + strconv.FormatInt(id, 10)

	if err := c.doJSON(ctx, http.MethodPost, u, body, nil); err != nil {
		return fmt.Errorf("rename %d: %w", id, err)
	}

	return nil
}

// About returns the storage quota of the account.
func (c *Client) About(ctx context.Context) (Quota, error) {
	type bytesField struct {
		Bytes int64 `json:"bytes"`
	}

	var resp struct {
		All        bytesField `json:"all"`
		Used       bytesField `json:"used"`
		Categories struct {
			Trash bytesField `json:"trash"`
		} `json:"categories"`
	}

	if err := c.doJSON(ctx, http.MethodGet, c.apiURL+"/quote", nil, &resp); err != nil {
		return Quota{}, fmt.Errorf("about: %w", err)
	}

	return Quota{Total: resp.All.Bytes, Used: resp.Used.Bytes, Trash: resp.Categories.Trash.Bytes}, nil
}
