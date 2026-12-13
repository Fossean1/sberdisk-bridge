package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sergio-zerg/sberdisk-bridge/pkg/sberdisk"
)

// disk is the part of *sberdisk.Client the server uses. Tests replace it.
type disk interface {
	About(ctx context.Context) (sberdisk.Quota, error)
	List(ctx context.Context, dir string) ([]sberdisk.Item, error)
	Stat(ctx context.Context, p string) (sberdisk.Item, error)
	OpenItem(ctx context.Context, it sberdisk.Item) (io.ReadCloser, error)
	Upload(ctx context.Context, p string, r io.Reader, size int64, mimeType string) (sberdisk.UploadResult, error)
	Mkdir(ctx context.Context, p string) error
	Trash(ctx context.Context, ids ...int64) error
	Rename(ctx context.Context, id int64, newName string) error
}

// Tool errors shown to the agent.
var (
	errOutsideRoot = errors.New("path is outside the allowed root")
	errIsRoot      = errors.New("refusing to change the root folder itself")
	errNotText     = errors.New("file is not text; read only returns UTF-8 text")
	errTooLarge    = errors.New("content is larger than the upload limit")
	errBadInput    = errors.New("invalid input")
)

const instructions = `Unofficial SberDisk server (not affiliated with SberBank or the SberDisk operator).
Paths are slash-separated. Absolute paths start with "/"; relative paths resolve against the root %s.
Requests are rate-limited; avoid listing whole trees or bulk operations.`

// server holds the tool handlers.
type server struct {
	d   disk
	cfg config
}

// newServer builds the MCP server and registers the tools allowed by cfg.
func newServer(d disk, cfg config) *mcp.Server {
	s := &server{d: d, cfg: cfg}

	ms := mcp.NewServer(
		&mcp.Implementation{Name: "sberdisk", Title: "SberDisk (unofficial)", Version: Version},
		&mcp.ServerOptions{Instructions: fmt.Sprintf(instructions, cfg.root)},
	)

	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)}
	additive := &mcp.ToolAnnotations{DestructiveHint: new(false), OpenWorldHint: new(false)}
	destructive := &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)}

	mcp.AddTool(ms, &mcp.Tool{
		Name: "about", Description: "Show storage usage of the account in bytes.", Annotations: readOnly,
	}, s.about)
	mcp.AddTool(ms, &mcp.Tool{
		Name: "list", Description: "List the files and folders in a folder.", Annotations: readOnly,
	}, s.list)
	mcp.AddTool(ms, &mcp.Tool{
		Name: "stat", Description: "Show details of one file or folder.", Annotations: readOnly,
	}, s.stat)
	mcp.AddTool(ms, &mcp.Tool{
		Name:        "read",
		Description: fmt.Sprintf("Read a UTF-8 text file. At most %d bytes are returned; longer files are truncated.", cfg.maxReadBytes),
		Annotations: readOnly,
	}, s.read)

	if cfg.readOnly {
		return ms
	}

	mcp.AddTool(ms, &mcp.Tool{
		Name: "upload",
		Description: fmt.Sprintf("Create a new file from text or base64 content (at most %d bytes). "+
			"Missing parent folders are created. Fails if the file already exists.", cfg.maxUploadBytes),
		Annotations: additive,
	}, s.upload)
	mcp.AddTool(ms, &mcp.Tool{
		Name: "mkdir", Description: "Create a folder.", Annotations: additive,
	}, s.mkdir)

	if !cfg.allowDestructive {
		return ms
	}

	mcp.AddTool(ms, &mcp.Tool{
		Name: "trash", Description: "Move a file or folder to the trash. It can be restored in the web app.", Annotations: destructive,
	}, s.trash)
	mcp.AddTool(ms, &mcp.Tool{
		Name: "rename", Description: "Rename a file or folder in place.", Annotations: destructive,
	}, s.rename)

	return ms
}

// resolve turns a tool path into a clean absolute path inside the root.
func (s *server) resolve(p string) (string, error) {
	if p == "" {
		p = s.cfg.root
	}

	if !strings.HasPrefix(p, "/") {
		p = s.cfg.root + "/" + p
	}

	// A ".." segment in a tool-supplied path is an escape attempt from the
	// root; report it as outside-root rather than a generic invalid path
	// (CleanPath rejects dot-dot segments before resolving them).
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: %s (root is %s)", errOutsideRoot, p, s.cfg.root)
		}
	}

	p, err := sberdisk.CleanPath(p)
	if err != nil {
		return "", err
	}

	if s.cfg.root != "/" && p != s.cfg.root && !strings.HasPrefix(p, s.cfg.root+"/") {
		return "", fmt.Errorf("%w: %s (root is %s)", errOutsideRoot, p, s.cfg.root)
	}

	return p, nil
}

// resolveChild is resolve for tools that must not touch the root itself.
func (s *server) resolveChild(p string) (string, error) {
	p, err := s.resolve(p)
	if err != nil {
		return "", err
	}

	if p == s.cfg.root {
		return "", errIsRoot
	}

	return p, nil
}

// explain adds a hint to errors the agent can act on.
func explain(err error) error {
	switch {
	case errors.Is(err, sberdisk.ErrUnauthorized):
		return fmt.Errorf("%w; ask the user to refresh the session cookie", err)
	case errors.Is(err, sberdisk.ErrNotFound):
		return fmt.Errorf("%w; check the path with list", err)
	default:
		return err
	}
}

// Item is a file or folder as returned to the agent.
type Item struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsFolder   bool   `json:"is_folder"`
	Size       int64  `json:"size" jsonschema:"size in bytes"`
	MimeType   string `json:"mime_type,omitempty"`
	UploadedAt string `json:"uploaded_at,omitempty"`
}

func toItem(it sberdisk.Item) Item {
	return Item{
		Name: it.Name, Path: it.Path(), IsFolder: it.IsFolder, Size: it.Size,
		MimeType: it.MimeType, UploadedAt: it.UploadedAt,
	}
}

// PathIn is the input of tools that take one optional path.
type PathIn struct {
	Path string `json:"path,omitempty" jsonschema:"absolute path, or relative to the root; default is the root"`
}

// RequiredPathIn is the input of tools that take one required path.
type RequiredPathIn struct {
	Path string `json:"path" jsonschema:"absolute path, or relative to the root"`
}

// AboutOut is the output of about.
type AboutOut struct {
	Total int64 `json:"total" jsonschema:"storage size in bytes"`
	Used  int64 `json:"used" jsonschema:"bytes in use"`
	Trash int64 `json:"trash" jsonschema:"bytes in the trash"`
}

func (s *server) about(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, AboutOut, error) {
	q, err := s.d.About(ctx)
	if err != nil {
		return nil, AboutOut{}, explain(err)
	}

	return nil, AboutOut{Total: q.Total, Used: q.Used, Trash: q.Trash}, nil
}

// ListOut is the output of list.
type ListOut struct {
	Path  string `json:"path"`
	Items []Item `json:"items"`
}

func (s *server) list(ctx context.Context, _ *mcp.CallToolRequest, in PathIn) (*mcp.CallToolResult, ListOut, error) {
	p, err := s.resolve(in.Path)
	if err != nil {
		return nil, ListOut{}, err
	}

	items, err := s.d.List(ctx, p)
	if err != nil {
		return nil, ListOut{}, explain(err)
	}

	out := ListOut{Path: p, Items: make([]Item, 0, len(items))}
	for _, it := range items {
		out.Items = append(out.Items, toItem(it))
	}

	return nil, out, nil
}

func (s *server) stat(ctx context.Context, _ *mcp.CallToolRequest, in RequiredPathIn) (*mcp.CallToolResult, Item, error) {
	p, err := s.resolve(in.Path)
	if err != nil {
		return nil, Item{}, err
	}

	it, err := s.d.Stat(ctx, p)
	if err != nil {
		return nil, Item{}, explain(err)
	}

	return nil, toItem(it), nil
}

// ReadOut is the output of read.
type ReadOut struct {
	Path      string `json:"path"`
	Size      int64  `json:"size" jsonschema:"full file size in bytes"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated" jsonschema:"true if only the start of the file is returned"`
}

func (s *server) read(ctx context.Context, _ *mcp.CallToolRequest, in RequiredPathIn) (*mcp.CallToolResult, ReadOut, error) {
	p, err := s.resolve(in.Path)
	if err != nil {
		return nil, ReadOut{}, err
	}

	it, err := s.d.Stat(ctx, p)
	if err != nil {
		return nil, ReadOut{}, explain(err)
	}

	if it.IsFolder {
		return nil, ReadOut{}, fmt.Errorf("%s: %w; use list", p, sberdisk.ErrIsFolder)
	}

	if isMedia(it.MimeType) {
		return nil, ReadOut{}, fmt.Errorf("%s (%s): %w", p, it.MimeType, errNotText)
	}

	data, err := s.fetch(ctx, it)
	if err != nil {
		return nil, ReadOut{}, explain(err)
	}

	truncated := int64(len(data)) > s.cfg.maxReadBytes
	if truncated {
		data = trimPartialRune(data[:s.cfg.maxReadBytes])
	}

	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, ReadOut{}, fmt.Errorf("%s: %w", p, errNotText)
	}

	return nil, ReadOut{Path: p, Size: it.Size, Text: string(data), Truncated: truncated}, nil
}

// fetch downloads at most maxReadBytes+1 bytes, enough to detect truncation.
func (s *server) fetch(ctx context.Context, it sberdisk.Item) ([]byte, error) {
	rc, err := s.d.OpenItem(ctx, it)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }() // read-only stream; close error is not actionable

	data, err := io.ReadAll(io.LimitReader(rc, s.cfg.maxReadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", it.Path(), err)
	}

	return data, nil
}

// isMedia reports MIME types that are never text.
func isMedia(mimeType string) bool {
	for _, prefix := range []string{"image/", "video/", "audio/", "font/"} {
		if strings.HasPrefix(mimeType, prefix) {
			return true
		}
	}

	return false
}

// trimPartialRune drops an incomplete UTF-8 sequence cut off at the end.
func trimPartialRune(b []byte) []byte {
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}

			break
		}
	}

	return b
}

// UploadIn is the input of upload.
type UploadIn struct {
	Path     string `json:"path" jsonschema:"path of the new file, absolute or relative to the root"`
	Content  string `json:"content" jsonschema:"file content"`
	Encoding string `json:"encoding,omitempty" jsonschema:"how content is encoded: text (default) or base64"`
}

// UploadOut is the output of upload.
type UploadOut struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func (s *server) upload(ctx context.Context, _ *mcp.CallToolRequest, in UploadIn) (*mcp.CallToolResult, UploadOut, error) {
	p, err := s.resolveChild(in.Path)
	if err != nil {
		return nil, UploadOut{}, err
	}

	data, err := decodeContent(in.Content, in.Encoding)
	if err != nil {
		return nil, UploadOut{}, err
	}

	if int64(len(data)) > s.cfg.maxUploadBytes {
		return nil, UploadOut{}, fmt.Errorf("%w: %d > %d bytes", errTooLarge, len(data), s.cfg.maxUploadBytes)
	}

	// The service's behavior on an existing path is not verified, so never
	// overwrite: check first.
	switch _, err := s.d.Stat(ctx, p); {
	case err == nil:
		return nil, UploadOut{}, fmt.Errorf("%s: %w", p, sberdisk.ErrExists)
	case !errors.Is(err, sberdisk.ErrNotFound):
		return nil, UploadOut{}, explain(err)
	}

	res, err := s.d.Upload(ctx, p, bytes.NewReader(data), int64(len(data)), mime.TypeByExtension(path.Ext(p)))
	if err != nil {
		return nil, UploadOut{}, explain(err)
	}

	if res.Path != "" {
		p = res.Path
	}

	return nil, UploadOut{Path: p, Size: int64(len(data))}, nil
}

func decodeContent(content, encoding string) ([]byte, error) {
	switch encoding {
	case "", "text":
		return []byte(content), nil
	case "base64":
		data, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, fmt.Errorf("%w: content is not valid base64: %w", errBadInput, err)
		}

		return data, nil
	default:
		return nil, fmt.Errorf("%w: encoding must be text or base64, not %q", errBadInput, encoding)
	}
}

// PathOut is the output of tools that report one path.
type PathOut struct {
	Path string `json:"path"`
}

func (s *server) mkdir(ctx context.Context, _ *mcp.CallToolRequest, in RequiredPathIn) (*mcp.CallToolResult, PathOut, error) {
	p, err := s.resolveChild(in.Path)
	if err != nil {
		return nil, PathOut{}, err
	}

	if err := s.d.Mkdir(ctx, p); err != nil {
		return nil, PathOut{}, explain(err)
	}

	return nil, PathOut{Path: p}, nil
}

func (s *server) trash(ctx context.Context, _ *mcp.CallToolRequest, in RequiredPathIn) (*mcp.CallToolResult, PathOut, error) {
	p, err := s.resolveChild(in.Path)
	if err != nil {
		return nil, PathOut{}, err
	}

	it, err := s.d.Stat(ctx, p)
	if err != nil {
		return nil, PathOut{}, explain(err)
	}

	if err := s.d.Trash(ctx, it.ID); err != nil {
		return nil, PathOut{}, explain(err)
	}

	return nil, PathOut{Path: p}, nil
}

// RenameIn is the input of rename.
type RenameIn struct {
	Path    string `json:"path" jsonschema:"item to rename, absolute or relative to the root"`
	NewName string `json:"new_name" jsonschema:"new name without any slash"`
}

// RenameOut is the output of rename.
type RenameOut struct {
	Path    string `json:"path"`
	NewPath string `json:"new_path"`
}

func (s *server) rename(ctx context.Context, _ *mcp.CallToolRequest, in RenameIn) (*mcp.CallToolResult, RenameOut, error) {
	p, err := s.resolveChild(in.Path)
	if err != nil {
		return nil, RenameOut{}, err
	}

	if in.NewName == "" || in.NewName == "." || in.NewName == ".." || strings.ContainsAny(in.NewName, "/\\") {
		return nil, RenameOut{}, fmt.Errorf("%w: new_name %q", errBadInput, in.NewName)
	}

	if _, err := sberdisk.CleanPath("/" + in.NewName); err != nil {
		return nil, RenameOut{}, err
	}

	it, err := s.d.Stat(ctx, p)
	if err != nil {
		return nil, RenameOut{}, explain(err)
	}

	if got := sberdisk.RenamedName(it.Name, in.NewName, it.IsFolder); got != in.NewName {
		return nil, RenameOut{}, fmt.Errorf("%w: SberDisk keeps a file's extension on rename, %q would become %q",
			errBadInput, in.NewName, got)
	}

	if err := s.d.Rename(ctx, it.ID, in.NewName); err != nil {
		return nil, RenameOut{}, explain(err)
	}

	return nil, RenameOut{Path: p, NewPath: path.Join(path.Dir(p), in.NewName)}, nil
}
