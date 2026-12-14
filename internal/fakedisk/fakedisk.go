// Package fakedisk is an in-memory imitation of the SberDisk web API for
// tests, built from responses observed on the real service. Behavior that
// was not observed (for example uploading over an existing file) is modeled
// conservatively: the fake refuses it.
package fakedisk

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Cookie is the only session cookie the fake accepts.
const Cookie = "session=test"

// session is an open upload session.
type session struct {
	path, mimeType string
	id             int64 // reserved file ID, as the live session answer gives it
}

// item mirrors the JSON item of the real API.
type item struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	MimeType    string `json:"mimeType,omitempty"`
	Dir         string `json:"filePath"`
	Size        int64  `json:"bytes"`
	IsFolder    bool   `json:"isFolder"`
	DownloadURL string `json:"downloadUrl,omitempty"`
	UploadedAt  string `json:"uploadAt,omitempty"`

	data []byte
}

// Server is a running fake. Its zero value is not usable; call New or Start.
type Server struct {
	// URL is the base URL for both the API and uploads.
	URL string

	mu       sync.Mutex
	nextID   int64
	items    map[string]*item // key: absolute path
	sessions map[string]session
	srv      *httptest.Server

	reserved map[string]bool // paths of upload sessions that got no data

	ghostLists int     // trashed items stay listed for this many listings
	ghosts     []ghost // trashed items still listed

	maxPageSize     int // if >0, cap on listing page size (pagination tests)
	renameSeen      int // rename requests seen (fault injection)
	failRenameAt    int // renameSeen value from which renames fail (0 = none)
	failRenameCount int // how many renames to fail from failRenameAt
}

type ghost struct {
	it    item
	lists int // listings left
}

// KeepTrashedListed makes trashed items stay in the next n listings of their
// folder, as the real service has done for several seconds.
func (s *Server) KeepTrashedListed(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ghostLists = n
}

// New starts a fake and stops it when the test ends.
func New(tb testing.TB) *Server {
	tb.Helper()

	s := Start()
	tb.Cleanup(s.Close)

	return s
}

// Start starts a fake. The caller must call Close.
func Start() *Server {
	s := &Server{nextID: 1000, items: map[string]*item{}, sessions: map[string]session{}, reserved: map[string]bool{}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /files", s.handleList)
	mux.HandleFunc("GET /quote", s.handleQuote)
	mux.HandleFunc("POST /files/create", s.handleCreate)
	mux.HandleFunc("POST /files/delete", s.handleDelete)
	mux.HandleFunc("POST /files/rename/{id}", s.handleRename)
	mux.HandleFunc("POST /files/move", s.handleTransfer(false))
	mux.HandleFunc("POST /files/copy", s.handleTransfer(true))
	mux.HandleFunc("POST /upload/session", s.handleSession)
	mux.HandleFunc("POST /upload/file/{sid}", s.handleUpload)
	mux.HandleFunc("GET /download/file/{id}", s.handleDownload)

	s.srv = httptest.NewServer(auth(mux))
	s.URL = s.srv.URL

	return s
}

// SetMaxPageSize caps the listing page size the fake will honor,
// simulating a service that ignores larger cnt values.
func (s *Server) SetMaxPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.maxPageSize = n
}

// FailRenames makes the rename requests after skip successful ones fail
// with HTTP 500, count times. Used to test overwrite rollback/recovery.
func (s *Server) FailRenames(skip, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failRenameAt = s.renameSeen + skip + 1
	s.failRenameCount = count
}

// Close stops the fake.
func (s *Server) Close() { s.srv.Close() }

// AddFolder creates a folder (and missing parents) and returns its ID.
func (s *Server) AddFolder(p string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.addParents(p) // p itself is created as the last parent step
}

// AddFile creates a file (and missing parents) and returns its ID.
func (s *Server) AddFile(p string, data []byte) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.addParents(path.Dir(p))

	return s.add(p, false, data).ID
}

// File returns the content of the file at p.
func (s *Server) File(p string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	it, ok := s.items[p]
	if !ok || it.IsFolder {
		return nil, false
	}

	return append([]byte(nil), it.data...), true
}

// Exists reports whether a file or folder exists at p.
func (s *Server) Exists(p string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.items[p]

	return ok || p == "/"
}

// Paths returns all paths, sorted.
func (s *Server) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]string, 0, len(s.items))
	for p := range s.items {
		out = append(out, p)
	}

	sort.Strings(out)

	return out
}

func (s *Server) addParents(dir string) int64 {
	if dir == "/" {
		return 0
	}

	if it, ok := s.items[dir]; ok {
		return it.ID
	}

	s.addParents(path.Dir(dir))

	return s.add(dir, true, nil).ID
}

func (s *Server) add(p string, folder bool, data []byte) *item {
	s.nextID++
	it := &item{
		ID: s.nextID, Name: path.Base(p), Dir: path.Dir(p), IsFolder: folder, Size: int64(len(data)), data: data,
		UploadedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}

	if !folder {
		it.DownloadURL = s.srv.URL + "/download/file/" + strconv.FormatInt(it.ID, 10) + "?purpose=download"
	}

	s.items[p] = it

	return it
}

func auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The live API checks Origin before the session.
		if r.Header.Get("Origin") != "https://files.sberdisk.ru" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"code": "InvalidHeaderOrigin"})

			return
		}

		if r.Header.Get("Cookie") != Cookie {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"code": "InvalidAuthorization"})

			return
		}

		if r.Header.Get("Language") == "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"code": "InvalidLanguage"})

			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	parent := r.URL.Query().Get("parent")
	if parent != "/" {
		if it, ok := s.items[parent]; !ok || !it.IsFolder {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"code": "ParentDirectoryNotFound"})

			return
		}
	}

	cnt, _ := strconv.Atoi(r.URL.Query().Get("cnt"))
	if s.maxPageSize > 0 && cnt > s.maxPageSize {
		cnt = s.maxPageSize
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))

	var all []item

	for _, it := range s.items {
		if it.Dir == parent {
			all = append(all, *it)
		}
	}

	for i := range s.ghosts {
		if g := &s.ghosts[i]; g.lists > 0 && g.it.Dir == parent {
			all = append(all, g.it)
			g.lists--
		}
	}

	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })

	start := max((page-1)*cnt, 0)
	end := min(start+cnt, len(all))

	data := []item{}
	if start < len(all) {
		data = all[start:end]
	}

	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (s *Server) handleQuote(w http.ResponseWriter, _ *http.Request) {
	// Figures recorded from the real service.
	writeJSON(w, http.StatusOK, map[string]any{
		"all":        map[string]any{"bytes": 2290291310592},
		"used":       map[string]any{"bytes": 499094},
		"categories": map[string]any{"trash": map[string]any{"bytes": 27}},
	})
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FilePath string `json:"filePath"`
		FileName string `json:"fileName"`
	}
	if !decode(w, r, &req) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if req.FilePath != "/" {
		if it, ok := s.items[req.FilePath]; !ok || !it.IsFolder {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"code": "ParentDirectoryNotFound"})

			return
		}
	}

	p := path.Join(req.FilePath, req.FileName)
	if _, ok := s.items[p]; ok {
		writeJSON(w, http.StatusConflict, map[string]any{"codeId": 400409, "code": "TargetFileExists"})

		return
	}

	s.add(p, true, nil)
	writeJSON(w, http.StatusCreated, map[string]any{"payload": map[string]any{"message": "Папка создана"}})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FileIDs []int64 `json:"fileIds"`
	}
	if !decode(w, r, &req) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, id := range req.FileIDs {
		found := false

		for p, it := range s.items {
			if it.ID != id {
				continue
			}

			found = true

			if s.ghostLists > 0 {
				s.ghosts = append(s.ghosts, ghost{it: *it, lists: s.ghostLists})
			}

			// Trashing a folder takes its contents with it.
			for q := range s.items {
				if q == p || strings.HasPrefix(q, p+"/") {
					delete(s.items, q)
				}
			}
		}

		// Like the real service for an item already in the trash.
		if !found {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"code": "ErrorPostDelete", "message": "Файл не найден."})

			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"payload": map[string]any{"message": "перемещен в корзину"}})
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FileName string `json:"fileName"`
	}
	if !decode(w, r, &req) {
		return
	}

	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.renameSeen++

	if s.failRenameCount > 0 && s.renameSeen >= s.failRenameAt {
		s.failRenameCount--
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "InternalError"})

		return
	}

	for p, it := range s.items {
		if it.ID != id {
			continue
		}

		// Live (27.11.2026) a file keeps its extension on rename.
		name := req.FileName
		if ext := path.Ext(it.Name); !it.IsFolder && ext != "" {
			name = strings.TrimSuffix(name, path.Ext(name)) + ext
		}

		np := path.Join(it.Dir, name)
		if _, ok := s.items[np]; ok {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "TargetFileExists"})

			return
		}

		// Move the item and, for a folder, everything below it.
		for q, sub := range s.items {
			switch {
			case q == p:
				delete(s.items, q)
				sub.Name = name
				s.items[np] = sub
			case strings.HasPrefix(q, p+"/"):
				delete(s.items, q)
				nq := np + strings.TrimPrefix(q, p)
				sub.Dir = path.Dir(nq)
				s.items[nq] = sub
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{})

		return
	}

	writeJSON(w, http.StatusNotFound, map[string]any{"code": "FileNotFound"})
}

// handleTransfer serves /files/move and /files/copy as observed live
// (28.11.2026): {files: [{fromPath, toPath}], autoRename}, toPath being the
// destination folder. A move keeps IDs; a copy makes new ones, folders with
// everything in them. A move onto an existing name fails; a copy onto one
// answers success and does nothing.
func (s *Server) handleTransfer(isCopy bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Files []struct {
				FromPath string `json:"fromPath"`
				ToPath   string `json:"toPath"`
			} `json:"files"`
		}
		if !decode(w, r, &req) {
			return
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		for _, f := range req.Files {
			if code := s.transfer(f.FromPath, f.ToPath, isCopy); code != "" {
				status := http.StatusUnprocessableEntity
				if code == "InvalidFiles" {
					status = http.StatusBadRequest
				}

				writeJSON(w, status, map[string]any{"code": code})

				return
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{"message": "ok"})
	}
}

// transfer moves or copies from into the folder toDir; it returns the live
// error code, or "" on success.
func (s *Server) transfer(from, toDir string, isCopy bool) string {
	if code := s.checkTransfer(from, toDir, isCopy); code != "" {
		return code
	}

	np := path.Join(toDir, s.items[from].Name)
	if _, ok := s.items[np]; ok {
		if isCopy {
			return "" // live: success, nothing copied
		}

		return "MoveFilesTransactionFailed"
	}

	for q, sub := range s.items {
		if q != from && !strings.HasPrefix(q, from+"/") {
			continue
		}

		nq := np + strings.TrimPrefix(q, from)

		if isCopy {
			c := *sub
			s.nextID++
			c.ID = s.nextID
			c.Dir = path.Dir(nq)
			c.data = append([]byte(nil), sub.data...)
			c.UploadedAt = time.Now().UTC().Format(time.RFC3339Nano)

			if !c.IsFolder {
				c.DownloadURL = s.srv.URL + "/download/file/" + strconv.FormatInt(c.ID, 10) + "?purpose=download"
			}

			s.items[nq] = &c

			continue
		}

		delete(s.items, q)
		sub.Dir = path.Dir(nq)
		s.items[nq] = sub
	}

	return ""
}

// checkTransfer returns the live error code for a move or copy that cannot
// be done, or "".
func (s *Server) checkTransfer(from, toDir string, isCopy bool) string {
	pick := func(move, cp string) string {
		if isCopy {
			return cp
		}

		return move
	}

	if _, ok := s.items[from]; !ok {
		return "InvalidFiles"
	}

	if dst, ok := s.items[toDir]; toDir != "/" && (!ok || !dst.IsFolder) {
		return pick("MoveToFilePathNotFoundFailed", "CopyDestinationNotFound")
	}

	if toDir == from || strings.HasPrefix(toDir, from+"/") {
		return pick("MoveParentFileToChildrenFolder", "CopyFilesError")
	}

	return ""
}

// trimNames trims spaces around every name in p, as the real service does
// when it creates folders and files on upload.
func trimNames(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = strings.Trim(seg, " ")
	}

	return strings.Join(segs, "/")
}

// forbiddenNameChars are rejected in upload paths by the real service.
const forbiddenNameChars = `:*?"<>|\\#`

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FilePath string `json:"filePath"`
		FileType string `json:"fileType"`
		Size     int64  `json:"size"`
	}
	if !decode(w, r, &req) {
		return
	}

	if !strings.Contains(req.FileType, "/") || strings.Contains(req.FileType, ";") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "InvalidFiles.0.mimeType"})

		return
	}

	// Like the real service (checked live 27.11.2026).
	if strings.ContainsAny(req.FilePath, forbiddenNameChars) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "InvalidFiles.0.toPath"})

		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Like the real service, which trims spaces around every name.
	req.FilePath = trimNames(req.FilePath)

	// Live (27.11.2026) an interrupted upload keeps its path reserved for
	// more than four minutes; the fake keeps it for good.
	if s.reserved[req.FilePath] {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "UploadReserveError"})

		return
	}

	// Live (27.11.2026) an upload over an existing file is refused.
	if _, ok := s.items[req.FilePath]; ok {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "UploadReserveError"})

		return
	}

	// Live (27.11.2026) fileId in the session answer is the ID the file then
	// has in listings.
	s.nextID++
	sid := "sess-" + strconv.Itoa(len(s.sessions)+1)
	s.sessions[sid] = session{path: req.FilePath, mimeType: req.FileType, id: s.nextID}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": sid, "fileId": strconv.FormatInt(s.nextID, 10), "filePath": req.FilePath, "size": req.Size,
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	sess, ok := s.sessions[r.PathValue("sid")]
	target := sess.path
	s.mu.Unlock()

	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"code": "SessionNotFound"})

		return
	}

	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BadContentType"})

		return
	}

	mr := multipart.NewReader(r.Body, params["boundary"])

	var data []byte

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			s.reserve(target)
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BadMultipart"})

			return
		}

		if part.FormName() == "file" {
			if data, err = io.ReadAll(part); err != nil {
				s.reserve(target)
				writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BadMultipart"})

				return
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The real service creates missing parents when createsFolders is true.
	s.addParents(path.Dir(target))
	it := s.add(target, false, data)
	it.MimeType = sess.mimeType
	it.ID = sess.id
	it.DownloadURL = s.srv.URL + "/download/file/" + strconv.FormatInt(it.ID, 10) + "?purpose=download"
	writeJSON(w, http.StatusOK, map[string]any{"message": "Файлы загружены на Диск"})
}

// reserve keeps p reserved after an interrupted upload.
func (s *Server) reserve(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.reserved[p] = true
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, it := range s.items {
		if it.ID == id && !it.IsFolder {
			_, _ = w.Write(it.data)

			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BadJSON"})

		return false
	}

	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
