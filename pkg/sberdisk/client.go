// Package sberdisk is an unofficial Go client for the SberDisk (sberdisk.ru)
// web API.
//
// The package talks to the same HTTP endpoints the official web application
// uses. Authentication is a browser session cookie supplied by the user; the
// package never asks for or stores a password. The API is undocumented and can
// change without notice.
//
// This project is not affiliated with, endorsed by or supported by SberBank or
// the operator of the SberDisk service.
package sberdisk

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// Default service endpoints.
const (
	DefaultAPIURL    = "https://apigw.sberdisk.ru"
	DefaultUploadURL = "https://upload.sberdisk.ru"
	// webOrigin is the web app the API expects requests from: without an
	// Origin header the live API answers 422 InvalidHeaderOrigin.
	webOrigin = "https://files.sberdisk.ru"
)

// Default politeness limits. The service terms allow the operator to limit or
// block accounts that put load on the service, so the client is conservative.
const (
	DefaultRequestsPerSecond = 4
	DefaultBurst             = 4
	defaultTimeout           = 60 * time.Second
	userAgent                = "sberdisk-bridge (unofficial; +https://github.com/sergio-zerg/sberdisk-bridge)"
	// DefaultListPageSize is the /files page size unless overridden with
	// WithListPageSize. The service accepted 100 in live observations; a
	// larger value must be probed live before it is relied on.
	DefaultListPageSize = 100
)

// Client is a SberDisk API client. It is safe for concurrent use.
type Client struct {
	httpClient *http.Client
	apiURL     string
	uploadURL  string
	cookie     string
	limiter    *rate.Limiter
	pageSize   int
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client used for all requests.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.httpClient = hc }
}

// WithBaseURLs overrides the API and upload endpoints (used in tests).
func WithBaseURLs(apiURL, uploadURL string) Option {
	return func(c *Client) {
		c.apiURL = apiURL
		c.uploadURL = uploadURL
	}
}

// WithListPageSize sets the /files listing page size (cnt). The service's
// accepted maximum is not documented; 100 is the observed default. A
// non-positive size keeps the default.
func WithListPageSize(n int) Option {
	return func(c *Client) {
		if n > 0 {
			c.pageSize = n
		}
	}
}

// WithRateLimit sets the request rate limit. A non-positive rps disables
// limiting, which is only appropriate for tests.
func WithRateLimit(rps float64, burst int) Option {
	return func(c *Client) {
		if rps <= 0 {
			c.limiter = rate.NewLimiter(rate.Inf, 0)

			return
		}

		c.limiter = rate.NewLimiter(rate.Limit(rps), burst)
	}
}

// New returns a Client authenticated with the given session cookie header
// value (the "Cookie" request header copied from a logged-in browser).
func New(cookie string, opts ...Option) (*Client, error) {
	if cookie == "" {
		return nil, ErrNoCookie
	}

	c := &Client{
		httpClient: &http.Client{Timeout: defaultTimeout},
		apiURL:     DefaultAPIURL,
		uploadURL:  DefaultUploadURL,
		cookie:     cookie,
		limiter:    rate.NewLimiter(DefaultRequestsPerSecond, DefaultBurst),
		pageSize:   DefaultListPageSize,
	}
	for _, opt := range opts {
		opt(c)
	}

	if c.pageSize <= 0 {
		c.pageSize = DefaultListPageSize
	}

	if err := validateServiceURL(c.apiURL); err != nil {
		return nil, err
	}

	if err := validateServiceURL(c.uploadURL); err != nil {
		return nil, err
	}

	if c.httpClient.CheckRedirect == nil {
		c.httpClient.CheckRedirect = redirectPolicy
	}

	return c, nil
}

// allowedHost reports whether host may receive the session cookie: the
// service domain *.sberdisk.ru (loopback is allowed for the fake service
// in tests via WithBaseURLs).
func allowedHost(host string) bool {
	host = strings.ToLower(host)
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}

	return host == "sberdisk.ru" || strings.HasSuffix(host, ".sberdisk.ru")
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// validateServiceURL enforces the allowlist for API/upload/download URLs:
// https everywhere except loopback (tests), host within *.sberdisk.ru.
func validateServiceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid service URL %q: %w", raw, err)
	}

	if !allowedHost(u.Hostname()) {
		return fmt.Errorf("service URL host %q is not within sberdisk.ru", u.Hostname())
	}

	if u.Scheme == "http" && isLoopback(u.Hostname()) {
		return nil
	}

	if u.Scheme != "https" {
		return fmt.Errorf("service URL %q must use https", raw)
	}

	return nil
}

// redirectPolicy refuses redirects off the allowlist and strips the session
// cookie whenever the host changes.
func redirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}

	if !allowedHost(req.URL.Hostname()) {
		return fmt.Errorf("refusing redirect to host %q", req.URL.Hostname())
	}

	if req.URL.Scheme == "http" && !isLoopback(req.URL.Hostname()) {
		return fmt.Errorf("refusing redirect to http://%s", req.URL.Host)
	}

	if len(via) > 0 && via[0].URL.Hostname() != req.URL.Hostname() {
		req.Header.Del("Cookie")
	}

	return nil
}

// redactedPath hides upload session ids in error messages/logs.
func redactedPath(p string) string {
	const marker = "/upload/file/"
	if i := strings.Index(p, marker); i >= 0 {
		return p[:i+len(marker)] + "***"
	}

	return p
}

// newRequest builds a request with the headers the service requires.
func (c *Client) newRequest(ctx context.Context, method, url string, body io.Reader, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	req.Header.Set("Cookie", c.cookie)
	// The service rejects requests without these headers (422 InvalidLanguage).
	req.Header.Set("Language", "ru")
	req.Header.Set("Platform", "web")
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Referer", webOrigin+"/")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	return req, nil
}

// retryBaseDelay and maxGetRetries bound the GET retry loop in send. They
// are variables so tests can shrink the delays.
var (
	retryBaseDelay = 200 * time.Millisecond
	maxGetRetries  = 3
	// maxRetryWait caps a single Retry-After wait; longer values surface as
	// ErrRateLimited instead of parking a GET for hours.
	maxRetryWait = 2 * time.Minute
)

// jitter returns a random delay in [0, bound] (crypto/rand; it only spreads
// retries, but there is no reason to use a weak generator).
func jitter(bound time.Duration) time.Duration {
	if bound <= 0 {
		return 0
	}

	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		return 0
	}

	n := int64(b[0])<<56 | int64(b[1])<<48 | int64(b[2])<<40 | int64(b[3])<<32 |
		int64(b[4])<<24 | int64(b[5])<<16 | int64(b[6])<<8 | int64(b[7])

	if n < 0 {
		n = -n
	}

	return time.Duration(n % (int64(bound) + 1))
}

// retryWait returns how long to wait before the next attempt: the service's
// Retry-After when present, else exponential backoff with jitter.
func retryWait(err error, attempt int) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return apiErr.RetryAfter
	}

	wait := retryBaseDelay << attempt
	if wait <= 0 {
		wait = retryBaseDelay
	}

	return wait + jitter(retryBaseDelay)
}

// send waits for the rate limiter, performs the request and converts non-2xx
// responses into *APIError. The caller must close the response body.
//
// GET requests are retried a bounded number of times on rate limiting and
// 5xx (honoring Retry-After); other methods are never retried here because
// upload sessions are not idempotent — callers get ErrRateLimited instead.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(req.Context()); err != nil {
			return nil, fmt.Errorf("rate limit: %w", err)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if uerr, ok := errors.AsType[*url.Error](err); ok {
				return nil, fmt.Errorf("%s %s: %w", req.Method, redactedPath(req.URL.Path), uerr.Err)
			}

			return nil, fmt.Errorf("%s %s: %w", req.Method, redactedPath(req.URL.Path), err)
		}

		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return resp, nil
		}

		err = newAPIError(req, resp)
		_ = resp.Body.Close() // error body is fully read; close error is not actionable

		var apiErr *APIError
		_ = errors.As(err, &apiErr)

		if req.Method != http.MethodGet || attempt >= maxGetRetries || apiErr == nil || !apiErr.retryable() {
			return nil, err
		}

		wait := retryWait(err, attempt)
		if wait > maxRetryWait {
			return nil, err
		}

		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

// doJSON sends in (if not nil) as JSON and decodes the response into out (if
// not nil).
func (c *Client) doJSON(ctx context.Context, method, url string, in, out any) error {
	var (
		body  io.Reader
		ctype string
	)

	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}

		body = bytes.NewReader(buf)
		ctype = "application/json"
	}

	req, err := c.newRequest(ctx, method, url, body, ctype)
	if err != nil {
		return err
	}

	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }() // read-only body; close error is not actionable

	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		if err != nil {
			return fmt.Errorf("drain response: %w", err)
		}

		return nil
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode response: %w", err)
	}

	return nil
}
