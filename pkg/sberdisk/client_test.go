package sberdisk

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sergio-zerg/sberdisk-bridge/internal/fakedisk"
)

const testCookie = fakedisk.Cookie

// fakeDisk adapts the shared fake to the helpers these tests use.
type fakeDisk struct{ *fakedisk.Server }

func newFakeDisk(t *testing.T) *fakeDisk {
	t.Helper()

	return &fakeDisk{fakedisk.New(t)}
}

func (fd *fakeDisk) client(t *testing.T) *Client {
	t.Helper()

	c, err := New(testCookie, WithBaseURLs(fd.URL, fd.URL), WithRateLimit(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

func (fd *fakeDisk) add(p string, folder bool, data []byte) Item {
	if folder {
		return Item{ID: fd.AddFolder(p), Name: path.Base(p), Dir: path.Dir(p), IsFolder: true}
	}

	return Item{ID: fd.AddFile(p, data), Name: path.Base(p), Dir: path.Dir(p), Size: int64(len(data))}
}

func TestNew(t *testing.T) {
	t.Parallel()

	if _, err := New(""); !errors.Is(err, ErrNoCookie) {
		t.Fatalf("New(\"\") error = %v, want ErrNoCookie", err)
	}
}

func TestClient_requiredHeaders(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)

	c, err := New("wrong", WithBaseURLs(fd.URL, fd.URL), WithRateLimit(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.About(t.Context())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("About with bad cookie error = %v, want ErrUnauthorized", err)
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("error = %#v, want *APIError with 401", err)
	}
}

// flakyServer answers /quote with 429 (Retry-After: 0) for the first failGet
// GETs, then succeeds; other paths always fail with 429.
func flakyServer(t *testing.T, failGet int32) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	var gets, posts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodGet {
			if gets.Add(1) <= failGet {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":"RateLimitExceeded","message":"slow down"}`))
				return
			}

			_, _ = w.Write([]byte(`{"all":{"bytes":100},"used":{"bytes":1},"categories":{"trash":{"bytes":0}}}`))
			return
		}

		posts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"RateLimitExceeded"}`))
	}))

	t.Cleanup(srv.Close)

	return srv, &gets, &posts
}

func TestClient_GetRetriesRateLimited(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = old }()

	srv, gets, _ := flakyServer(t, 2)
	c, err := New(testCookie, WithBaseURLs(srv.URL, srv.URL), WithRateLimit(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	q, err := c.About(t.Context())
	if err != nil {
		t.Fatalf("About after 429s: %v", err)
	}

	if q.Total != 100 || gets.Load() != 3 {
		t.Fatalf("quota = %+v, GETs = %d; want 100 and 3", q, gets.Load())
	}
}

func TestClient_PostNotRetriedAndRateLimited(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = old }()

	srv, _, posts := flakyServer(t, 0)
	c, err := New(testCookie, WithBaseURLs(srv.URL, srv.URL), WithRateLimit(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = c.Mkdir(t.Context(), "/x")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("Mkdir error = %v, want ErrRateLimited", err)
	}

	if posts.Load() != 1 {
		t.Fatalf("POSTs = %d, want exactly 1 (no client retry)", posts.Load())
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RetryAfter != 0 {
		t.Fatalf("error = %#v, want parsed Retry-After 0", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	if d := parseRetryAfter("2"); d != 2*time.Second {
		t.Fatalf("seconds = %v", d)
	}

	if d := parseRetryAfter("-5"); d != 0 {
		t.Fatalf("negative = %v", d)
	}

	if d := parseRetryAfter("not-a-date"); d != 0 {
		t.Fatalf("garbage = %v", d)
	}

	future := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	if d := parseRetryAfter(future); d < 80*time.Second || d > 90*time.Second {
		t.Fatalf("http date = %v", d)
	}
}

func TestClient_ListPageSizeOption(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)

	for i := range 5 {
		fd.add("/p"+string(rune('a'+i))+".txt", false, []byte("x"))
	}

	c, err := New(testCookie, WithBaseURLs(fd.URL, fd.URL), WithRateLimit(0, 0), WithListPageSize(2))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	items, err := c.List(t.Context(), "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(items) != 5 {
		t.Fatalf("List returned %d items, want 5 across pages of 2", len(items))
	}
}
