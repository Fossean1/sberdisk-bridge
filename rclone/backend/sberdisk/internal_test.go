package sberdisk

import (
	"testing"
	"time"

	"github.com/sergio-zerg/sberdisk-bridge/pkg/sberdisk"
)

func TestParseTime(t *testing.T) {
	want := time.Date(2026, 11, 27, 3, 43, 11, 0, time.UTC)

	// Format seen on the live API.
	got := parseTime(sberdisk.Item{UploadedAt: "Fri Nov 27 2026 03:43:11 GMT+0000"})
	if !got.Equal(want) {
		t.Fatalf("parseTime(live format) = %v, want %v", got, want)
	}

	if got := parseTime(sberdisk.Item{UploadedAt: "2026-11-27T03:43:11Z"}); !got.Equal(want) {
		t.Fatalf("parseTime(RFC 3339) = %v, want %v", got, want)
	}
}

func TestPartialName(t *testing.T) {
	tests := []struct {
		base, want string
		ok         bool
	}{
		{base: "file name.txt", want: "file name.sdpartial-1a2b.txt", ok: true},
		{base: "Makefile", want: "Makefile~sdpartial-1a2b", ok: true},
		{base: "a.tar.gz", want: "a.tar.sdpartial-1a2b.gz", ok: true},
		{base: ".bashrc", ok: false},
	}

	for _, tt := range tests {
		got, ok := partialName(tt.base, "1a2b")
		if got != tt.want || ok != tt.ok {
			t.Errorf("partialName(%q) = %q, %v; want %q, %v", tt.base, got, ok, tt.want, tt.ok)
		}

		// Renaming the temporary file must give base back.
		if ok && sberdisk.RenamedName(got, tt.base, false) != tt.base {
			t.Errorf("rename of %q to %q would not give %q", got, tt.base, tt.base)
		}
	}
}
