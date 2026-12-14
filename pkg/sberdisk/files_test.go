package sberdisk

import (
	"errors"
	"fmt"
	"testing"
)

func TestCleanPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "root", in: "/", want: "/"},
		{name: "trailing slash", in: "/a/b/", want: "/a/b"},
		{name: "dot dot segment", in: "/a/../b", wantErr: true},
		{name: "dot dot at root", in: "/../etc", wantErr: true},
		{name: "exact dot dot", in: "/..", wantErr: true},
		{name: "relative", in: "a/b", wantErr: true},
		{name: "empty", in: "", wantErr: true},
		{name: "control character", in: "/a\x00b", wantErr: true},
		{name: "unicode", in: "/Музыка/трек.mp3", want: "/Музыка/трек.mp3"},
		{name: "fullwidth dot dot", in: "/a/\uff0e\uff0e/b", wantErr: true},
		{name: "one dot leader pair", in: "/\u2024\u2024", wantErr: true},
		{name: "fullwidth single dot", in: "/\uff0e", want: "/\uff0e"},
		{name: "fullwidth dots inside a name", in: "/a\uff0e\uff0eb", want: "/a\uff0e\uff0eb"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := CleanPath(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidPath) {
					t.Fatalf("CleanPath(%q) error = %v, want ErrInvalidPath", tt.in, err)
				}

				return
			}

			if err != nil || got != tt.want {
				t.Fatalf("CleanPath(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestClient_Mkdir_List_Stat(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)
	c := fd.client(t)
	ctx := t.Context()

	if err := c.Mkdir(ctx, "/docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	if err := c.Mkdir(ctx, "/docs"); !errors.Is(err, ErrExists) {
		t.Fatalf("second Mkdir error = %v, want ErrExists", err)
	}

	it, err := c.Stat(ctx, "/docs/")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	if !it.IsFolder || it.Path() != "/docs" {
		t.Fatalf("Stat = %+v, want folder /docs", it)
	}

	if _, err := c.Stat(ctx, "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing error = %v, want ErrNotFound", err)
	}

	if _, err := c.List(ctx, "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("List missing error = %v, want ErrNotFound", err)
	}
}

func TestClient_List_pagination(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)
	c := fd.client(t)

	const n = listPageSize*2 + 5
	for i := range n {
		fd.add(fmt.Sprintf("/f%03d.txt", i), false, []byte("x"))
	}

	items, err := c.List(t.Context(), "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(items) != n {
		t.Fatalf("List returned %d items, want %d", len(items), n)
	}
}

func TestClient_Rename_Trash(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)
	c := fd.client(t)
	ctx := t.Context()
	it := fd.add("/a.txt", false, []byte("hello"))

	if err := c.Rename(ctx, it.ID, "b.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	if err := c.Rename(ctx, it.ID, "x/y"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Rename with slash error = %v, want ErrInvalidPath", err)
	}

	if err := c.Rename(ctx, it.ID, ".."); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Rename to dot dot error = %v, want ErrInvalidPath", err)
	}

	if err := c.Rename(ctx, it.ID, "\uff0e\uff0e"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Rename to fullwidth dot dot error = %v, want ErrInvalidPath", err)
	}

	got, err := c.Stat(ctx, "/b.txt")
	if err != nil {
		t.Fatalf("Stat after rename: %v", err)
	}

	if err := c.Trash(ctx, got.ID); err != nil {
		t.Fatalf("Trash: %v", err)
	}

	if _, err := c.Stat(ctx, "/b.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after trash error = %v, want ErrNotFound", err)
	}
}

func TestClient_About(t *testing.T) {
	t.Parallel()

	fd := newFakeDisk(t)

	q, err := fd.client(t).About(t.Context())
	if err != nil {
		t.Fatalf("About: %v", err)
	}

	want := Quota{Total: 2290291310592, Used: 499094, Trash: 27}
	if q != want {
		t.Fatalf("About = %+v, want %+v", q, want)
	}
}

func TestRenamedName(t *testing.T) {
	t.Parallel()

	// Cases checked live on 27.11.2026.
	tests := []struct {
		old, new string
		folder   bool
		want     string
	}{
		{old: "a.partial", new: "a.txt", want: "a.partial"},
		{old: "b.txt", new: "c.txt", want: "c.txt"},
		{old: "d.txt", new: "e", want: "e.txt"},
		{old: "f", new: "g.txt", want: "g.txt"},
		{old: "file name.partial-1a2b.txt", new: "file name.txt", want: "file name.txt"},
		{old: "Makefile~partial-1a2b", new: "Makefile", want: "Makefile"},
		{old: "a.tar.partial-1a2b.gz", new: "a.tar.gz", want: "a.tar.gz"},
		{old: "v1.2", new: "v2.0", folder: true, want: "v2.0"},
	}

	for _, tt := range tests {
		if got := RenamedName(tt.old, tt.new, tt.folder); got != tt.want {
			t.Errorf("RenamedName(%q, %q, %v) = %q, want %q", tt.old, tt.new, tt.folder, got, tt.want)
		}
	}
}
