package web

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Everything shown that came from an agent, a service or a store passes
// through text (or logText) before it reaches a template. html/template then
// escapes it for its context; text makes the escaped result unambiguous to
// a reader: invalid UTF-8, control, format (bidi overrides, zero-width) and
// line-separator characters become visible ‹U+XXXX› markers, runs of
// combining marks are capped, and the length is bounded.

const (
	maxField   = 200
	maxMessage = 300
	maxLogLine = 2000
	maxLogText = 256 << 10
)

func text(s string, max int) string { return cleanText(s, max, false) }

func logText(s string) string { return cleanText(stripANSI(s), maxLogLine, true) }

func cleanText(s string, max int, keepTab bool) string {
	var b strings.Builder
	runes, marks := 0, 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if runes >= max {
			b.WriteString("…")
			break
		}
		runes++
		switch {
		case r == utf8.RuneError && size <= 1:
			b.WriteString("‹?›")
			marks = 0
		case r == '\t' && keepTab:
			b.WriteString("    ")
			marks = 0
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
			marks = 0
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) ||
			unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Co, r) || isNonchar(r):
			fmt.Fprintf(&b, "‹U+%04X›", r)
			marks = 0
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r):
			marks++
			if marks <= 2 {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
			marks = 0
		}
	}
	return b.String()
}

func isNonchar(r rune) bool {
	return (r >= 0xFDD0 && r <= 0xFDEF) || r&0xFFFE == 0xFFFE
}

var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

// serviceNameRe is the service name rule of docs/deploy-api.md. Only
// names that match it get a detail link or are used in a query.
var serviceNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

func validServiceName(s string) bool { return serviceNameRe.MatchString(s) }

// Link is a rendered link: Href is empty when the target is not allowed,
// in which case the template shows Text without a link.
type Link struct {
	Href string
	Text string
}

// tailnetLink allows only https://<host>/... where host is exactly one of
// the given tailnet hostnames. Anything else is shown as text.
func tailnetLink(raw string, hosts ...string) Link {
	l := Link{Text: text(raw, maxField)}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Port() != "" ||
		u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.EscapedPath(), "/") {
		return l
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range hosts {
		if h != "" && host == h {
			l.Href = (&url.URL{Scheme: "https", Host: host, Path: u.Path, RawPath: u.RawPath}).String()
			l.Text = text(host+u.Path, maxField)
			return l
		}
	}
	return l
}

// hostOnly strips a port from a Host header value and lowercases it.
func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func formatBytes(v float64) string {
	const unit = 1024
	if v < unit {
		return fmt.Sprintf("%.0f B", v)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	i := -1
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	if v >= 100 {
		return fmt.Sprintf("%.0f %s", v, units[i])
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func formatRate(v float64) string {
	switch {
	case v == 0:
		return "0"
	case v < 0.01:
		return "<0.01/s"
	case v < 10:
		return fmt.Sprintf("%.2f/s", v)
	default:
		return fmt.Sprintf("%.0f/s", v)
	}
}

func percent(part, whole float64) int {
	if whole <= 0 {
		return 0
	}
	return int(math.Round(100 * part / whole))
}

// ago renders t relative to now: "5m", "3h", "2d", or "in 4d" for the
// future.
func ago(t, now time.Time) string {
	d := now.Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	var s string
	switch {
	case d < time.Minute:
		s = fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		s = fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		s = fmt.Sprintf("%dh", int(d.Hours()))
	default:
		s = fmt.Sprintf("%dd", int(d.Hours()/24))
	}
	if future {
		return "in " + s
	}
	return s
}

// Stamp is a time shown relatively with the absolute UTC time as a tooltip.
type Stamp struct {
	Rel, Abs string
}

func stamp(raw string, now time.Time) Stamp {
	if raw == "" {
		return Stamp{Rel: "—"}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return Stamp{Rel: text(raw, 40)}
	}
	return Stamp{Rel: ago(t, now), Abs: t.UTC().Format("2006-01-02 15:04:05Z")}
}
