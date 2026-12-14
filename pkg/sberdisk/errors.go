package sberdisk

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Sentinel errors. Use errors.Is to match them.
var (
	ErrNoCookie     = errors.New("sberdisk: session cookie is empty")
	ErrUnauthorized = errors.New("sberdisk: session is missing or expired")
	ErrNotFound     = errors.New("sberdisk: not found")
	ErrExists       = errors.New("sberdisk: already exists")
	ErrInvalidPath  = errors.New("sberdisk: invalid path")
	ErrIsFolder     = errors.New("sberdisk: is a folder")
	// ErrRateLimited marks HTTP 429 and rate-limit error codes. The service
	// may also answer its abuse filter with a bare 403 (see docs/api.md);
	// that stays ErrUnauthorized unless the code names rate limiting.
	ErrRateLimited = errors.New("sberdisk: rate limited")
)

// maxErrorBody limits how much of an error response is read.
const maxErrorBody = 64 << 10

// APIError is a non-2xx response from the service.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	// Code is the service error code, e.g. "TargetFileExists".
	Code string
	// Message is the human-readable message from the service (Russian).
	Message string
	// RetryAfter is the parsed Retry-After header, if the service sent one.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("sberdisk: %s %s: http %d: %s", e.Method, e.Path, e.StatusCode, e.Code)
	}

	return fmt.Sprintf("sberdisk: %s %s: http %d", e.Method, e.Path, e.StatusCode)
}

// rateLimitCode reports whether a service error code names rate limiting.
func rateLimitCode(code string) bool {
	c := strings.ToLower(code)

	return strings.Contains(c, "ratelimit") || strings.Contains(c, "too many") ||
		strings.Contains(c, "toomany") || strings.Contains(c, "frequent") ||
		strings.Contains(c, "blocked") || strings.Contains(c, "abuse") ||
		strings.Contains(c, "temporary")
}

// retryable reports whether a GET may be retried after this error: rate
// limiting and server errors. Posts are never retried here (upload sessions
// are not idempotent); callers see ErrRateLimited and decide.
func (e *APIError) retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || rateLimitCode(e.Code) ||
		e.StatusCode >= 500
}

// parseRetryAfter parses a Retry-After header (seconds or HTTP date).
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}

	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}

		return time.Duration(secs) * time.Second
	}

	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}

	return 0
}

// Is maps service errors to the package sentinels.
func (e *APIError) Is(target error) bool {
	switch {
	case errors.Is(target, ErrRateLimited):
		return e.StatusCode == http.StatusTooManyRequests || rateLimitCode(e.Code)
	case errors.Is(target, ErrUnauthorized):
		return e.StatusCode == http.StatusUnauthorized ||
			(e.StatusCode == http.StatusForbidden && !rateLimitCode(e.Code))
	case errors.Is(target, ErrNotFound):
		// Live: a missing folder is 422 ParentDirectoryNotFound; trashing an
		// item that is already in the trash is 422 ErrorPostDelete
		// ("Файл не найден.").
		return e.StatusCode == http.StatusNotFound || e.Code == "ParentDirectoryNotFound" ||
			e.Code == "ErrorPostDelete" ||
			// move/copy (live 28.11.2026): a missing source, a missing
			// destination folder
			e.Code == "InvalidFiles" || e.Code == "MoveToFilePathNotFoundFailed" ||
			e.Code == "CopyDestinationNotFound"
	case errors.Is(target, ErrExists):
		// MoveFilesTransactionFailed: a move onto an existing name (live
		// 28.11.2026).
		return e.StatusCode == http.StatusConflict || e.Code == "TargetFileExists" ||
			e.Code == "MoveFilesTransactionFailed"
	default:
		return false
	}
}

func newAPIError(req *http.Request, resp *http.Response) error {
	apiErr := &APIError{
		Method:     req.Method,
		Path:       redactedPath(req.URL.Path),
		StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
	}

	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err == nil && json.Unmarshal(raw, &body) == nil {
		apiErr.Code = body.Code
		apiErr.Message = body.Message
	}

	return apiErr
}
