package server

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// pageName is the contract's page name rule (docs/pages-api.md).
var pageName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// reservedNames are served by the pages server itself, so they can never be
// pages. The gateway rejects them too.
var reservedNames = map[string]bool{"healthz": true, "metrics": true}

func validName(name string) bool {
	return pageName.MatchString(name) && !reservedNames[name]
}

// maxKeyBytes is S3's object key limit.
const maxKeyBytes = 1024

// splitRequestPath splits a decoded request path "/<name>[/<rest>]" into the
// page name and the rest. hasSlash reports whether a '/' followed the name.
// ok is false if the name is not a valid page name.
func splitRequestPath(p string) (name, rest string, hasSlash, ok bool) {
	if !strings.HasPrefix(p, "/") {
		return "", "", false, false
	}
	name, rest, hasSlash = strings.Cut(p[1:], "/")
	if !validName(name) {
		return "", "", false, false
	}
	return name, rest, hasSlash, true
}

// filePath turns the part of a decoded request path after "/<name>/" into a
// relative object path inside the page's generation. An empty path or one
// ending in '/' means index.html in that directory.
//
// It is the only gate between the request and the object key, so it is
// strict: every segment must be non-empty and not "." or "..", and control
// characters, backslashes and invalid UTF-8 (which S3 keys cannot hold) are
// refused anywhere. Browsers resolve dot segments before sending, so a real
// link never needs them. With these rules the key "sites/<name>/<generation>/<path>" cannot name anything
// outside that prefix, even on a backend or proxy that resolves "..".
func filePath(rest string) (string, bool) {
	if rest == "" || strings.HasSuffix(rest, "/") {
		rest += "index.html"
	}
	if !utf8.ValidString(rest) {
		return "", false
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if !validSegment(seg) {
			return "", false
		}
	}
	return rest, true
}

// validSegment reports whether s is safe as one key segment.
func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f || c == '\\' || c == '/' {
			return false
		}
	}
	return true
}

// validGeneration checks the generation id read from current.json. It is
// written by the gateway, but it still becomes part of a key, so it gets the
// same segment rule as request paths.
func validGeneration(g string) bool {
	return len(g) <= 128 && validSegment(g)
}

func objectKey(name, generation, file string) (string, bool) {
	k := "sites/" + name + "/" + generation + "/" + file
	return k, len(k) <= maxKeyBytes
}

func currentKey(name string) string { return "sites/" + name + "/current.json" }
