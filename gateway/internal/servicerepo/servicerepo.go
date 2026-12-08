// Package servicerepo is the services repository (docs/deploy-api.md):
// one services/<name>.yaml per service, written by the gateway and applied
// by Flux. The gateway uses it through the Repo interface; GitHub (the
// Contents API) is the first implementation, Memory is for tests.
package servicerepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/github"
)

// Dir holds the release files.
const Dir = "services"

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("changed concurrently")
)

// File is one release file.
type File struct {
	Name    string // service name: services/<Name>.yaml
	Content []byte
	Version string // opaque; pass back to Put and Delete
}

// Repo stores release files. Implementations must be safe for concurrent
// use.
type Repo interface {
	// Get returns services/<name>.yaml, or ErrNotFound.
	Get(ctx context.Context, name string) (File, error)
	// List returns every services/*.yaml.
	List(ctx context.Context) ([]File, error)
	// Put writes the file. version is "" to create, or the Version from
	// Get to replace; a stale version is ErrConflict.
	Put(ctx context.Context, name string, content []byte, version, message string) error
	// Delete removes the file at version; ErrNotFound if absent.
	Delete(ctx context.Context, name, version, message string) error
}

func path(name string) string { return Dir + "/" + name + ".yaml" }

// ---- GitHub ----

// GitHub stores files with the Contents API on one branch.
type GitHub struct {
	client *github.Client
	repo   string
	branch string

	// GitHub rejects concurrent commits to one branch now and then; one
	// writer at a time avoids that. Reads are cached by blob SHA, so a
	// listing costs one call plus one per changed file.
	writeMu sync.Mutex
	mu      sync.Mutex
	cache   map[string]File // by path; Version is the blob SHA
}

// NewGitHub returns a Repo for owner/name on branch.
func NewGitHub(client *github.Client, repo, branch string) *GitHub {
	return &GitHub{client: client, repo: repo, branch: branch, cache: map[string]File{}}
}

func mapErr(err error) error {
	switch {
	case errors.Is(err, github.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errors.Is(err, github.ErrConflict):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}

func (g *GitHub) Get(ctx context.Context, name string) (File, error) {
	f, err := g.client.GetFile(ctx, g.repo, g.branch, path(name))
	if err != nil {
		return File{}, mapErr(err)
	}
	out := File{Name: name, Content: f.Content, Version: f.SHA}
	g.mu.Lock()
	g.cache[path(name)] = out
	g.mu.Unlock()
	return out, nil
}

func (g *GitHub) List(ctx context.Context) ([]File, error) {
	entries, err := g.client.ListDir(ctx, g.repo, g.branch, Dir)
	if err != nil {
		return nil, mapErr(err)
	}
	var out []File
	seen := map[string]bool{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(strings.TrimPrefix(e.Path, Dir+"/"), ".yaml")
		if !ok || strings.Contains(name, "/") {
			continue
		}
		seen[e.Path] = true
		g.mu.Lock()
		c, hit := g.cache[e.Path]
		g.mu.Unlock()
		if !hit || c.Version != e.SHA {
			c, err = g.Get(ctx, name)
			if errors.Is(err, ErrNotFound) {
				continue // deleted since the listing
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, c)
	}
	g.mu.Lock()
	for p := range g.cache {
		if !seen[p] {
			delete(g.cache, p)
		}
	}
	g.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (g *GitHub) Put(ctx context.Context, name string, content []byte, version, message string) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	sha, err := g.client.PutFile(ctx, g.repo, g.branch, path(name), content, version, message)
	if err != nil {
		return mapErr(err)
	}
	g.mu.Lock()
	g.cache[path(name)] = File{Name: name, Content: append([]byte(nil), content...), Version: sha}
	g.mu.Unlock()
	return nil
}

func (g *GitHub) Delete(ctx context.Context, name, version, message string) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	if err := g.client.DeleteFile(ctx, g.repo, g.branch, path(name), version, message); err != nil {
		return mapErr(err)
	}
	g.mu.Lock()
	delete(g.cache, path(name))
	g.mu.Unlock()
	return nil
}

// ---- in memory ----

// Memory is an in-memory Repo for tests and local runs.
type Memory struct {
	mu      sync.Mutex
	files   map[string]File
	n       int
	Commits []string // commit messages, in order
	// Err, when set, is returned by every call.
	Err error
	// PutLost, when set, is returned by Put after the write has landed: a
	// commit whose response never arrived.
	PutLost error
}

func NewMemory() *Memory { return &Memory{files: map[string]File{}} }

func (m *Memory) Get(ctx context.Context, name string) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return File{}, m.Err
	}
	f, ok := m.files[name]
	if !ok {
		return File{}, ErrNotFound
	}
	f.Content = bytes.Clone(f.Content)
	return f, nil
}

func (m *Memory) List(ctx context.Context) ([]File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return nil, m.Err
	}
	var out []File
	for _, f := range m.files {
		f.Content = bytes.Clone(f.Content)
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Memory) Put(ctx context.Context, name string, content []byte, version, message string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	if cur, ok := m.files[name]; (ok && cur.Version != version) || (!ok && version != "") {
		return ErrConflict
	}
	m.n++
	m.files[name] = File{Name: name, Content: bytes.Clone(content), Version: fmt.Sprintf("v%d", m.n)}
	m.Commits = append(m.Commits, message)
	return m.PutLost
}

func (m *Memory) Delete(ctx context.Context, name, version, message string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	cur, ok := m.files[name]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != version {
		return ErrConflict
	}
	delete(m.files, name)
	m.Commits = append(m.Commits, message)
	return nil
}

// Raw returns a file's content; for tests.
func (m *Memory) Raw(name string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	return bytes.Clone(f.Content), ok
}

// SetRaw writes a file directly, as a hand edit would; for tests.
func (m *Memory) SetRaw(name string, content []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	m.files[name] = File{Name: name, Content: bytes.Clone(content), Version: fmt.Sprintf("v%d", m.n)}
}

// ---- Flux receiver ----

// Receiver pokes a Flux notification-controller Receiver so Flux syncs the
// services repository at once instead of on its interval.
type Receiver struct {
	URL  string // secret: the path holds the receiver's token digest
	HTTP *http.Client
}

func NewReceiver(url string) *Receiver {
	return &Receiver{URL: url, HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Poke sends the webhook. Errors never include the URL.
func (r *Receiver) Poke(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "POST", r.URL, strings.NewReader("{}"))
	if err != nil {
		return errors.New("flux receiver: invalid URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return errors.New("flux receiver: request failed")
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("flux receiver: HTTP %d", resp.StatusCode)
	}
	return nil
}
