// Package source holds the panel's three read-only data sources: the
// gateway's GET endpoints, VictoriaMetrics and VictoriaLogs. Every response
// is size-limited and every call is bounded by the caller's context. Nothing
// here interprets what it reads; the web package cleans and escapes it.
package source

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// ErrNotFound is returned when the source answers 404: for the gateway that
// is a missing object or an endpoint this gateway does not have yet.
var ErrNotFound = errors.New("not found")

// readLimited reads at most limit bytes of body and fails if there is more,
// so a hostile or broken upstream cannot make the panel buffer without
// bound.
func readLimited(body io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response larger than %d bytes", limit)
	}
	return b, nil
}

// statusError describes a non-2xx answer without copying much of the body:
// at most a short, single-line excerpt.
func statusError(resp *http.Response, excerpt string) error {
	excerpt = shortLine(excerpt, 160)
	if excerpt == "" {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, excerpt)
}

// shortLine keeps the first line of s, at most n bytes, on a rune boundary.
func shortLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > n {
		s = s[:n]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}
