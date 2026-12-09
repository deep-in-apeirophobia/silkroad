// Package githubtest is an in-process fake of the parts of the GitHub REST
// API the gateway uses: the Contents API on one repository and branch,
// GET /repos/{repo}, and the compare endpoint over a fixed commit graph.
package githubtest

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
)

// Server is a fake GitHub API. Token, when set, is required as a bearer
// token on every request.
type Server struct {
	*httptest.Server
	Token string

	mu      sync.Mutex
	repo    string
	branch  string
	files   map[string][]byte // path -> content
	Commits []Commit
	// Default branch per repository, and the commits reachable from it.
	DefaultBranch map[string]string
	Reachable     map[string]map[string]bool // repo -> sha -> on default branch
	Known         map[string]map[string]bool // repo -> sha -> exists
	Requests      []string                   // "METHOD path"
	FailNext      int                        // answer the next N requests with 500
}

// Commit is one write through the Contents API.
type Commit struct {
	Method, Path, Message, Branch string
}

// New starts a fake hosting repo on branch.
func New(repo, branch string) *Server {
	s := &Server{
		repo: repo, branch: branch, files: map[string][]byte{},
		DefaultBranch: map[string]string{}, Reachable: map[string]map[string]bool{}, Known: map[string]map[string]bool{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func blobSHA(b []byte) string {
	h := sha1.New()
	h.Write([]byte("blob "))
	h.Write([]byte(itoa(len(b))))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}

// File returns a file's content.
func (s *Server) File(path string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[path]
	return b, ok
}

// SetFile writes a file directly.
func (s *Server) SetFile(path string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = b
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, code int, m string) {
	writeJSON(w, code, map[string]string{"message": m})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests = append(s.Requests, r.Method+" "+r.URL.EscapedPath())
	if s.Token != "" && r.Header.Get("Authorization") != "Bearer "+s.Token {
		msg(w, 401, "Bad credentials")
		return
	}
	if s.FailNext > 0 {
		s.FailNext--
		msg(w, 500, "boom")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/")
	if !ok {
		msg(w, 404, "Not Found")
		return
	}
	parts := strings.SplitN(rest, "/", 4) // owner, name, kind, path
	if len(parts) < 2 {
		msg(w, 404, "Not Found")
		return
	}
	repo := parts[0] + "/" + parts[1]
	if len(parts) == 2 && r.Method == "GET" {
		db, ok := s.DefaultBranch[repo]
		if !ok {
			msg(w, 404, "Not Found")
			return
		}
		writeJSON(w, 200, map[string]any{"full_name": repo, "default_branch": db})
		return
	}
	if len(parts) == 4 && parts[2] == "compare" && r.Method == "GET" {
		base, head, ok := strings.Cut(parts[3], "...")
		if !ok || base != s.DefaultBranch[repo] || !s.Known[repo][head] {
			msg(w, 404, "Not Found")
			return
		}
		status := "diverged"
		if s.Reachable[repo][head] {
			status = "behind"
		}
		writeJSON(w, 200, map[string]any{"status": status})
		return
	}
	if repo != s.repo || len(parts) < 3 || parts[2] != "contents" {
		msg(w, 404, "Not Found")
		return
	}
	path := ""
	if len(parts) == 4 {
		path = parts[3]
	}
	switch r.Method {
	case "GET":
		if ref := r.URL.Query().Get("ref"); ref != s.branch {
			msg(w, 404, "No commit found for the ref "+ref)
			return
		}
		if b, ok := s.files[path]; ok {
			writeJSON(w, 200, map[string]any{"type": "file", "path": path, "sha": blobSHA(b),
				"encoding": "base64", "content": wrap(base64.StdEncoding.EncodeToString(b))})
			return
		}
		var entries []map[string]any
		var paths []string
		for p := range s.files {
			if strings.HasPrefix(p, path+"/") {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		for _, p := range paths {
			sub := strings.TrimPrefix(p, path+"/")
			if strings.Contains(sub, "/") {
				entries = append(entries, map[string]any{"type": "dir", "path": path + "/" + strings.Split(sub, "/")[0]})
				continue
			}
			entries = append(entries, map[string]any{"type": "file", "path": p, "sha": blobSHA(s.files[p])})
		}
		if entries == nil {
			msg(w, 404, "Not Found")
			return
		}
		writeJSON(w, 200, entries)
	case "PUT", "DELETE":
		var in struct {
			Message, Content, SHA, Branch string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Message == "" || in.Branch != s.branch {
			msg(w, 422, "Invalid request")
			return
		}
		cur, exists := s.files[path]
		if r.Method == "DELETE" {
			if !exists {
				msg(w, 404, "Not Found")
				return
			}
			if in.SHA != blobSHA(cur) {
				msg(w, 409, "does not match "+blobSHA(cur))
				return
			}
			delete(s.files, path)
			s.Commits = append(s.Commits, Commit{"DELETE", path, in.Message, in.Branch})
			writeJSON(w, 200, map[string]any{"content": nil})
			return
		}
		if exists && in.SHA != blobSHA(cur) {
			msg(w, 409, path+" does not match "+blobSHA(cur))
			return
		}
		if !exists && in.SHA != "" {
			msg(w, 422, `"sha" wasn't supplied`)
			return
		}
		b, err := base64.StdEncoding.DecodeString(in.Content)
		if err != nil {
			msg(w, 422, "content is not valid Base64")
			return
		}
		s.files[path] = b
		s.Commits = append(s.Commits, Commit{"PUT", path, in.Message, in.Branch})
		code := 201
		if exists {
			code = 200
		}
		writeJSON(w, code, map[string]any{"content": map[string]any{"path": path, "sha": blobSHA(b)}})
	default:
		msg(w, 405, "Method not allowed")
	}
}

// wrap breaks base64 into 60-column lines, as GitHub does.
func wrap(s string) string {
	var b strings.Builder
	for len(s) > 60 {
		b.WriteString(s[:60] + "\n")
		s = s[60:]
	}
	b.WriteString(s)
	return b.String()
}
