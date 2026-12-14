package sberdisk

import (
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
)

// UploadResult describes an uploaded file.
type UploadResult struct {
	FileID string
	Path   string
	Size   int64
}

// Open downloads the file at path p. The caller must close the returned
// reader.
func (c *Client) Open(ctx context.Context, p string) (io.ReadCloser, Item, error) {
	it, err := c.Stat(ctx, p)
	if err != nil {
		return nil, Item{}, err
	}

	if it.IsFolder {
		return nil, it, fmt.Errorf("open %s: %w", p, ErrIsFolder)
	}

	rc, err := c.OpenItem(ctx, it)
	if err != nil {
		return nil, it, err
	}

	return rc, it, nil
}

// OpenItem downloads the file described by it.
func (c *Client) OpenItem(ctx context.Context, it Item) (io.ReadCloser, error) {
	if it.DownloadURL == "" {
		return nil, fmt.Errorf("open %s: %w: no download url", it.Path(), ErrNotFound)
	}

	// The download URL comes from the service response; never send the
	// session cookie to an off-allowlist host (see validateServiceURL).
	if err := validateServiceURL(it.DownloadURL); err != nil {
		return nil, fmt.Errorf("open %s: %w", it.Path(), err)
	}

	req, err := c.newRequest(ctx, http.MethodGet, it.DownloadURL, nil, "")
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "*/*")

	resp, err := c.send(req)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", it.Path(), err)
	}

	return resp.Body, nil
}

// Upload stores size bytes read from r at path p. Missing parent folders are
// created. The service accepts the whole file in a single request and has no
// resumable upload; an interrupted upload has to start over.
func (c *Client) Upload(ctx context.Context, p string, r io.Reader, size int64, mimeType string) (UploadResult, error) {
	p, err := CleanPath(p)
	if err != nil {
		return UploadResult{}, err
	}

	// The service accepts a bare MIME type only: "text/plain; charset=utf-8"
	// gets 400 InvalidFiles.0.mimeType.
	if base, _, err := mime.ParseMediaType(mimeType); err == nil {
		mimeType = base
	} else {
		mimeType = "application/octet-stream"
	}

	// Step 1: open an upload session. fileType must be a MIME type.
	var sess struct {
		SessionID string `json:"sessionId"`
		FileID    string `json:"fileId"`
		FilePath  string `json:"filePath"`
		Size      int64  `json:"size"`
	}

	body := map[string]any{
		"autoRename":     false,
		"category":       "Autoload",
		"createsFolders": true,
		"filePath":       p,
		"fileType":       mimeType,
		"size":           size,
	}

	// Live (27.11.2026) 409 UploadReserveError comes both for an existing
	// file and for a path whose upload was interrupted: the path stays
	// reserved for more than four minutes.
	if err := c.doJSON(ctx, http.MethodPost, c.uploadURL+"/upload/session", body, &sess); err != nil {
		return UploadResult{}, fmt.Errorf("upload %s: open session: %w", p, err)
	}

	if sess.SessionID == "" {
		return UploadResult{}, fmt.Errorf("upload %s: empty session id", p)
	}

	if !validSessionID(sess.SessionID) {
		return UploadResult{}, fmt.Errorf("upload %s: invalid session id from service", p)
	}

	// Step 2: stream the bytes as multipart form data.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	go func() {
		pw.CloseWithError(writeMultipart(mw, path.Base(p), io.LimitReader(r, size)))
	}()

	req, err := c.newRequest(ctx, http.MethodPost, c.uploadURL+"/upload/file/"+sess.SessionID, pr, mw.FormDataContentType())
	if err != nil {
		_ = pr.Close() // unblock the writer goroutine

		return UploadResult{}, err
	}

	resp, err := c.send(req)
	if err != nil {
		_ = pr.Close()

		return UploadResult{}, fmt.Errorf("upload %s: send: %w", p, err)
	}
	defer func() { _ = resp.Body.Close() }() // read-only body; close error is not actionable

	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return UploadResult{}, fmt.Errorf("upload %s: read response: %w", p, err)
	}

	return UploadResult{FileID: sess.FileID, Path: sess.FilePath, Size: size}, nil
}

// validSessionID reports whether id is safe to interpolate into a URL path.
func validSessionID(id string) bool {
	for _, ch := range id {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
		default:
			return false
		}
	}

	return id != ""
}

func writeMultipart(mw *multipart.Writer, name string, r io.Reader) error {
	part, err := mw.CreateFormFile("file", name)
	if err != nil {
		return fmt.Errorf("create form file: %w", err)
	}

	if _, err := io.Copy(part, r); err != nil {
		return fmt.Errorf("copy file data: %w", err)
	}

	// The web client sends an empty "path" field next to the file.
	if err := mw.WriteField("path", ""); err != nil {
		return fmt.Errorf("write path field: %w", err)
	}

	if err := mw.Close(); err != nil {
		return fmt.Errorf("close multipart: %w", err)
	}

	return nil
}
