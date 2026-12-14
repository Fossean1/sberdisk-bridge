// Command sberdisk-session manages the SberDisk session cookie in the
// system secret store (Keychain on macOS). The cookie itself is never
// printed, logged or passed in argv: it arrives on stdin (store/login),
// is verified against the live API, and only then replaces the saved one.
// A failed verification leaves the previously saved session untouched.
//
// Note: the browser sends a whole Cookie header to apigw.sberdisk.ru
// (api_session on the apigw host plus Authorization and others on the
// parent domain). A single copied pair is not a session — store must
// receive the full header; verify enforces that against the real API.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sergio-zerg/sberdisk-bridge/internal/session"
	"github.com/sergio-zerg/sberdisk-bridge/pkg/sberdisk"
)

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, session.Keyring{})) }

// clientFor builds an API client for cookie. SBERDISK_API_URL and
// SBERDISK_UPLOAD_URL override the endpoints (used by tests against the
// fake service; never set them for real use).
func clientFor(cookie string) (*sberdisk.Client, error) {
	opts := []sberdisk.Option{sberdisk.WithRateLimit(sberdisk.DefaultRequestsPerSecond, sberdisk.DefaultBurst)}

	apiURL, uploadURL := os.Getenv("SBERDISK_API_URL"), os.Getenv("SBERDISK_UPLOAD_URL")
	if apiURL != "" && uploadURL != "" {
		opts = append(opts, sberdisk.WithBaseURLs(apiURL, uploadURL))
	}

	return sberdisk.New(cookie, opts...)
}

// verifyCookie checks a candidate session with a read-only quota request.
func verifyCookie(ctx context.Context, cookie string) error {
	c, err := clientFor(cookie)
	if err != nil {
		return err
	}

	_, err = c.About(ctx)

	return err
}

// classify renders an error without auth details.
func classify(err error) string {
	switch {
	case errors.Is(err, sberdisk.ErrRateLimited):
		var apiErr *sberdisk.APIError
		if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
			return fmt.Sprintf("rate limited by the service, retry after %s", apiErr.RetryAfter)
		}

		return "rate limited by the service"
	case errors.Is(err, sberdisk.ErrUnauthorized):
		return "session invalid or expired (HTTP 401/403); log in again"
	case errors.Is(err, sberdisk.ErrNoCookie):
		return "empty cookie"
	default:
		return err.Error()
	}
}

// hasAPISession reports whether the header carries an api_session cookie
// (matched by name, not substring).
func hasAPISession(cookie string) bool {
	for pair := range strings.SplitSeq(cookie, ";") {
		name, _, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && name == "api_session" {
			return true
		}
	}

	return false
}

// shape describes a cookie header by names and lengths only.
func shape(cookie string) string {
	var parts []string

	for pair := range strings.SplitSeq(cookie, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}

		name, value, _ := strings.Cut(pair, "=")
		parts = append(parts, fmt.Sprintf("%s(len %d)", name, len(value)))
	}

	return fmt.Sprintf("cookies: %s; total %d chars", strings.Join(parts, ", "), len(cookie))
}

// say and sayf write CLI output; a failed write to stdout is not actionable.
func say(w io.Writer, args ...any) {
	//nolint:errcheck // best-effort CLI output
	fmt.Fprintln(w, args...)
}

func sayf(w io.Writer, format string, args ...any) {
	//nolint:errcheck // best-effort CLI output
	fmt.Fprintf(w, format, args...)
}

func usage(w io.Writer) {
	sayf(w, `usage: sberdisk-session <command>

  status          report whether a session is saved (names/lengths only)
  verify          check the saved session against the API (read-only)
  store [--force] read the full Cookie header from stdin, verify it, then
                  save it to the Keychain (a failed verify keeps the old one)
  login           read one Cookie header line from stdin, then store it
  export          print the saved Cookie header to stdout (for wrappers)",
  logout          delete the saved session from the Keychain
`)
}

// readCookieInput reads the Cookie header from stdin (one line for login,
// all input for store). Trailing whitespace/newlines are trimmed.
func readCookieInput(r io.Reader, oneLine bool) (string, error) {
	if oneLine {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}

		return strings.TrimSpace(line), nil
	}

	data, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

// storeCookie verifies (unless force) and only then saves the candidate.
func storeCookie(ctx context.Context, st session.Store, cookie string, force bool, out io.Writer) int {
	if cookie == "" || !strings.Contains(cookie, "=") {
		say(out, "store: input does not look like a Cookie header (no name=value); nothing saved")

		return 1
	}

	// A single truncated pair must never replace a working session, even
	// with --force: the header the browser sends to apigw always carries
	// api_session.
	if !hasAPISession(cookie) {
		say(out, "store: missing api_session cookie (incomplete header); nothing saved")

		return 1
	}

	if !force {
		if err := verifyCookie(ctx, cookie); err != nil {
			sayf(out, "store: verification failed (%s); previously saved session kept\n", classify(err))

			return 1
		}
	}

	if err := st.Save(cookie); err != nil {
		sayf(out, "store: save failed: %v\n", err)

		return 1
	}

	sayf(out, "session saved: %s\n", shape(cookie))

	return 0
}

func run(args []string, in io.Reader, out io.Writer, st session.Store) int { //nolint:gocyclo // CLI dispatch: each case is a few lines
	ctx := context.Background()

	if len(args) == 0 {
		usage(out)

		return 2
	}

	switch args[0] {
	case "status":
		cookie, err := st.Load()
		if errors.Is(err, session.ErrNone) {
			say(out, "no session saved")

			return 1
		}

		if err != nil {
			sayf(out, "status: %v\n", err)

			return 1
		}

		sayf(out, "session saved: %s\n", shape(cookie))

		return 0
	case "verify":
		cookie, err := st.Load()
		if errors.Is(err, session.ErrNone) {
			say(out, "verify: no session saved; run login first")

			return 1
		}

		if err != nil {
			sayf(out, "verify: %v\n", err)

			return 1
		}

		c, err := clientFor(cookie)
		if err != nil {
			sayf(out, "verify: %s\n", classify(err))

			return 1
		}

		q, err := c.About(ctx)
		if err != nil {
			sayf(out, "verify: %s\n", classify(err))

			if errors.Is(err, sberdisk.ErrRateLimited) {
				return 2
			}

			return 1
		}

		sayf(out, "session valid: total=%d used=%d free=%d\n", q.Total, q.Used, q.Total-q.Used)

		return 0
	case "store", "login":
		force := len(args) > 1 && args[1] == "--force"

		cookie, err := readCookieInput(in, args[0] == "login")
		if err != nil {
			sayf(out, "store: read input: %v\n", err)

			return 1
		}

		return storeCookie(ctx, st, cookie, force, out)
	case "export":
		// Print the cookie to stdout — for the rclone wrapper, which captures
		// it into an environment variable. Keychain ACLs created by this
		// binary do not let security(1) read the item without a GUI prompt,
		// so cross-tool reads go through the creator. Never use interactively:
		// the value lands in the caller's variable, not on screen.
		cookie, err := st.Load()
		if err != nil {
			say(out, "export: no session saved")

			return 1
		}

		say(out, cookie)

		return 0
	case "logout":
		// The dedicated browser profile is a second credential store
		// (persistent cookies incl. api_session): wipe it here too so a
		// direct binary logout matches the shell wrapper semantics.
		if profile := os.Getenv("SBERDISK_BROWSER_PROFILE"); profile != "" && filepath.Base(profile) == "sberdisk-bridge-browser" {
			_ = os.RemoveAll(profile) //nolint:gosec // path constrained to the dedicated browser-profile basename above
		} else if home, err := os.UserHomeDir(); err == nil {
			_ = os.RemoveAll(filepath.Join(home, ".local/share/sberdisk-bridge-browser"))
		}

		if err := st.Delete(); err != nil {
			sayf(out, "logout: %v\n", err)

			return 1
		}

		say(out, "session deleted")

		return 0
	default:
		usage(out)

		return 2
	}
}
