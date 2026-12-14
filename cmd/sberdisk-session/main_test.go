package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sergio-zerg/sberdisk-bridge/internal/session"
)

type memStore struct{ v string }

func (m *memStore) Load() (string, error) {
	if m.v == "" {
		return "", session.ErrNone
	}

	return m.v, nil
}

func (m *memStore) Save(cookie string) error { m.v = cookie; return nil }
func (m *memStore) Delete() error            { m.v = ""; return nil }

const goodCookie = "api_session=SECRETGOODSESSION; Authorization=SECRETGOODAUTH"

// fakeAPI accepts only goodCookie and records nothing about secrets.
func fakeAPI(t *testing.T) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get("Cookie") != goodCookie {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"InvalidAuthorization"}`))

			return
		}

		_, _ = w.Write([]byte(`{"all":{"bytes":1000},"used":{"bytes":10},"categories":{"trash":{"bytes":0}}}`))
	}))
	t.Cleanup(srv.Close)

	t.Setenv("SBERDISK_API_URL", srv.URL)
	t.Setenv("SBERDISK_UPLOAD_URL", srv.URL)

	return srv
}

func TestStoreVerifyBeforeSave(t *testing.T) {
	fakeAPI(t)

	st := &memStore{v: "api_session=OLDSECRET"}
	var out strings.Builder

	// Bad candidate: verification fails, the old session is kept.
	if code := run([]string{"store"}, strings.NewReader("Authorization=WRONGSECRET\n"), &out, st); code != 1 {
		t.Fatalf("store bad code = %d, want 1; out=%s", code, &out)
	}

	if st.v != "api_session=OLDSECRET" {
		t.Fatalf("failed store replaced the saved session with %q", st.v)
	}

	// Good candidate: verified and saved.
	out.Reset()

	if code := run([]string{"store"}, strings.NewReader(goodCookie+"\n"), &out, st); code != 0 {
		t.Fatalf("store good code = %d, want 0; out=%s", code, &out)
	}

	if st.v != goodCookie {
		t.Fatalf("saved = %q, want the good cookie", st.v)
	}

	// Output must never contain secret values.
	for _, secret := range []string{"SECRETGOODSESSION", "SECRETGOODAUTH", "WRONGSECRET", "OLDSECRET"} {
		if strings.Contains(out.String(), secret) {
			t.Fatalf("output leaks secret %q: %s", secret, &out)
		}
	}
}

func TestVerifyAndStatus(t *testing.T) {
	fakeAPI(t)
	// logout wipes the dedicated browser profile; keep it in a temp dir.
	t.Setenv("SBERDISK_BROWSER_PROFILE", t.TempDir()+"/sberdisk-bridge-browser")

	st := &memStore{v: goodCookie}
	var out strings.Builder

	if code := run([]string{"verify"}, strings.NewReader(""), &out, st); code != 0 {
		t.Fatalf("verify good code = %d; out=%s", code, &out)
	}

	if !strings.Contains(out.String(), "session valid") {
		t.Fatalf("verify out = %q", &out)
	}

	out.Reset()

	if code := run([]string{"status"}, strings.NewReader(""), &out, st); code != 0 {
		t.Fatalf("status code = %d", code)
	}

	if !strings.Contains(out.String(), "api_session(len") || strings.Contains(out.String(), "SECRET") {
		t.Fatalf("status out = %q (names/lengths only)", &out)
	}

	// Expired session: verify fails, logout still works.
	st.v = "api_session=EXPIREDSECRET"

	if code := run([]string{"verify"}, strings.NewReader(""), &out, st); code != 1 {
		t.Fatalf("verify expired code = %d, want 1", code)
	}

	if code := run([]string{"logout"}, strings.NewReader(""), &out, st); code != 0 || st.v != "" {
		t.Fatalf("logout code = %d saved=%q", code, st.v)
	}
}
