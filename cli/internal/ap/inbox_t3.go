package ap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Driving T3 Code through its `t3` command, as version 0.1.15 behaves
// (docs/inbox.md, "Checked against T3 0.1.15"). Message text goes in on stdin,
// never as an argument.

type t3CLI struct {
	path, home      string
	provider, model string
}

// allMessages asks `t3 thread show` for a whole thread.
const allMessages = 100000

// errNoThread: the thread was deleted, or belongs to another T3 database.
var errNoThread = errors.New("the T3 thread does not exist")

// toolError is a t3 or claude command that failed.
type toolError struct {
	what   string // such as "t3 thread send"
	reason string // such as "exit 1"
	detail string // what it printed; may quote a conversation, so not for logs
}

func (e *toolError) Error() string {
	if e.detail == "" {
		return e.what + ": " + e.reason
	}
	return e.what + ": " + e.reason + ": " + e.detail
}

// threadError is a turn that gave no reply.
type threadError struct {
	outcome string
	detail  string // T3's error text; not for logs
	link    string // the thread's address in T3
}

const (
	outcomeWaiting = "the agent waits for an answer in T3"
	outcomeFailed  = "the agent's run failed"
	outcomeAbsent  = "the message did not arrive in the T3 thread"
	outcomeEmpty   = "the agent finished without a reply"
)

func (e *threadError) Error() string {
	if e.detail == "" {
		return e.outcome
	}
	return e.outcome + ": " + e.detail
}

// logText is err without anything that may quote a conversation.
func logText(err error) string {
	var thread *threadError
	var tool *toolError
	switch {
	case errors.As(err, &thread):
		return thread.outcome
	case errors.As(err, &tool):
		return tool.what + ": " + tool.reason
	}
	return err.Error()
}

// runTool runs a program without a shell. On a non-zero exit it returns what
// was printed on stdout and a *toolError.
func runTool(ctx context.Context, what, dir string, env []string, stdin, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", what, ctx.Err())
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" {
		detail = strings.TrimSpace(stdout.String())
	}
	te := &toolError{what: what, reason: "did not run", detail: cutText(detail, 1000)}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		te.reason = exit.ProcessState.String() // "exit status 1", "signal: killed"
	} else {
		te.detail = err.Error()
	}
	return stdout.Bytes(), te
}

func (t *t3CLI) run(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	// Every one of these commands answers in about a second.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return runTool(ctx, "t3 "+args[0]+" "+args[1], "/", []string{"T3CODE_HOME=" + t.home}, stdin, t.path, args...)
}

func (t *t3CLI) runJSON(ctx context.Context, stdin string, out any, args ...string) error {
	data, err := t.run(ctx, stdin, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &toolError{what: "t3 " + args[0] + " " + args[1], reason: "printed something other than JSON"}
	}
	return nil
}

// waitReady waits until the T3 server of this home answers and returns its
// environment ID. Without a server, `t3 project add` would write to the
// database by itself, so nothing may run before this.
func (t *t3CLI) waitReady(ctx context.Context, every time.Duration) (string, error) {
	hc := &http.Client{Timeout: 5 * time.Second}
	for {
		if id := t.ready(ctx, hc); id != "" {
			return id, nil
		}
		if !pause(ctx, every) {
			return "", ctx.Err()
		}
	}
}

func (t *t3CLI) ready(ctx context.Context, hc *http.Client) string {
	data, err := os.ReadFile(filepath.Join(t.home, "userdata", "environment-id"))
	id := strings.TrimSpace(string(data))
	if err != nil || id == "" {
		return ""
	}
	var server struct {
		Origin string `json:"origin"`
	}
	data, err = os.ReadFile(filepath.Join(t.home, "userdata", "server-runtime.json"))
	if err != nil || json.Unmarshal(data, &server) != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.Origin+"/.well-known/t3/environment", nil)
	if err != nil {
		return ""
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var env struct {
		EnvironmentID string `json:"environmentId"`
	}
	if _, err := readJSON(resp.Body, &env); err != nil || env.EnvironmentID != id {
		return ""
	}
	return id
}

// addProject makes dir a T3 project. T3 exits 1 when it already is one.
func (t *t3CLI) addProject(ctx context.Context, dir, title string) error {
	_, err := t.run(ctx, "", "project", "add", "--title="+title, dir)
	var te *toolError
	if errors.As(err, &te) && strings.Contains(te.detail, "ProjectAlreadyExistsError") {
		return nil
	}
	return err
}

type t3Sent struct {
	ThreadID string `json:"threadId"`
	RunID    string `json:"runId"`
}

func (t *t3CLI) start(ctx context.Context, dir, title, prompt string) (t3Sent, error) {
	var s t3Sent
	err := t.runJSON(ctx, prompt, &s, "thread", "start", "--title="+title,
		"--provider="+t.provider, "--model="+t.model, "--json", dir, "-")
	if err == nil && s.ThreadID == "" {
		err = &toolError{what: "t3 thread start", reason: "printed no thread ID"}
	}
	return s, err
}

// send queues a message. It does not use --wait: that keeps a process of
// about 150 MB per job for the whole turn, and the runner has to be able to
// follow a run it did not start anyway.
func (t *t3CLI) send(ctx context.Context, thread, prompt string) (t3Sent, error) {
	var s t3Sent
	err := t.runJSON(ctx, prompt, &s, "thread", "send", "--json", "--", thread, "-")
	s.ThreadID = thread
	return s, err
}

type t3Message struct {
	Role  string `json:"role"` // user, assistant or system
	RunID string `json:"runId"`
	Text  string `json:"text"`
}

type t3Thread struct {
	Thread struct {
		Status          string `json:"status"`
		ActiveRunID     string `json:"activeRunId"`
		PendingRequests int    `json:"pendingRequestCount"`
		Archived        bool   `json:"archived"`
		Link            string `json:"link"`
	} `json:"thread"`
	Messages []t3Message `json:"messages"` // oldest first
	Error    string      `json:"error"`
}

func (s *t3Thread) busy() bool {
	switch s.Thread.Status {
	case "idle", "completed", "failed", "cancelled", "interrupted", "rolled_back":
		return false
	}
	return true
}

func (s *t3Thread) unusable() bool { return s.Thread.Archived || s.Thread.PendingRequests > 0 }

// find returns the index of the last message mine accepts, or -1.
func (s *t3Thread) find(mine func(t3Message) bool) int {
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if mine(s.Messages[i]) {
			return i
		}
	}
	return -1
}

// byMarker matches a job's prompt. Only its first characters count: a person
// can write anything after them.
func byMarker(marker string) func(t3Message) bool {
	return func(m t3Message) bool { return m.Role == "user" && strings.HasPrefix(m.Text, marker) }
}

func byRun(id string) func(t3Message) bool {
	return func(m t3Message) bool { return m.Role == "user" && m.RunID == id }
}

func (t *t3CLI) show(ctx context.Context, thread string, messages int) (*t3Thread, error) {
	var s t3Thread
	err := t.runJSON(ctx, "", &s, "thread", "show", "--json", fmt.Sprintf("--messages=%d", messages), "--", thread)
	var te *toolError
	if errors.As(err, &te) {
		for _, gone := range []string{"is no longer available", "was not found", "is not a thread id"} {
			if strings.Contains(te.detail, gone) {
				return nil, errNoThread
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// findThread looks for the thread that a job started, among the project's
// newest. It returns "" if there is none.
func (t *t3CLI) findThread(ctx context.Context, dir, marker string) (string, error) {
	var threads []t3Sent
	err := t.runJSON(ctx, "", &threads, "thread", "list", "--json", "--project="+dir)
	var te *toolError
	if errors.As(err, &te) && strings.Contains(te.detail, "No T3 Code project matches") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for i, th := range threads {
		if i == 5 {
			break
		}
		s, err := t.show(ctx, th.ThreadID, allMessages)
		if errors.Is(err, errNoThread) {
			continue
		}
		if err != nil {
			return "", err
		}
		if s.find(byMarker(marker)) >= 0 {
			return th.ThreadID, nil
		}
	}
	return "", nil
}

// wait follows a thread until the turn that began with the message mine
// accepts has ended, and returns its last reply. Turns T3 adds by itself count
// as part of it: after a background task, or to go on after a restart.
func (t *t3CLI) wait(ctx context.Context, thread string, mine func(t3Message) bool, tm inboxTiming) (string, error) {
	var (
		delay      = tm.pollMin
		background time.Time // since when only background tasks are left
		errorsSeen int
		last       string // the previous ending, "" for a reply
		same       int    // how often in a row it was seen
	)
	for {
		s, err := t.show(ctx, thread, 1)
		if err == nil && s.Thread.PendingRequests == 0 && s.busy() {
			if s.Thread.ActiveRunID != "" || s.Thread.Status != "waiting" {
				background = time.Time{}
			} else if background.IsZero() {
				background = time.Now()
			}
			if background.IsZero() || time.Since(background) < tm.background {
				errorsSeen, same = 0, 0
				if !pause(ctx, delay) {
					return "", ctx.Err()
				}
				delay = min(delay*5/4, tm.pollMax)
				continue
			}
		}
		if err == nil {
			s, err = t.show(ctx, thread, allMessages)
		}
		if err != nil {
			if errorsSeen++; errorsSeen == 5 || errors.Is(err, errNoThread) || ctx.Err() != nil {
				return "", err
			}
			if !pause(ctx, tm.pollMin) {
				return "", ctx.Err()
			}
			continue
		}
		errorsSeen = 0

		reply, end := s.result(mine)
		outcome := ""
		if end != nil {
			outcome = end.outcome
		}
		if outcome != last {
			last, same = outcome, 0
		}
		same++
		// Look more than once before believing an ending that may only be a
		// moment between two of T3's own runs, or before the first.
		need := 1
		switch {
		case outcome == outcomeAbsent:
			need = 5
		case outcome == outcomeFailed, outcome == outcomeEmpty, !background.IsZero() && !s.busy():
			need = 2
		}
		if same >= need {
			if end != nil {
				return "", end
			}
			return reply, nil
		}
		if !pause(ctx, tm.pollMin) {
			return "", ctx.Err()
		}
	}
}

// result reads the end of a turn from a thread that is no longer working on it.
func (s *t3Thread) result(mine func(t3Message) bool) (string, *threadError) {
	fail := func(outcome, detail string) (string, *threadError) {
		return "", &threadError{outcome: outcome, detail: cutText(detail, 1000), link: s.Thread.Link}
	}
	if s.Thread.PendingRequests > 0 {
		return fail(outcomeWaiting, "")
	}
	i := s.find(mine)
	if i < 0 {
		return fail(outcomeAbsent, "")
	}
	reply, superseded := "", false
	for _, m := range s.Messages[i+1:] {
		if m.Role == "user" && m.RunID != s.Messages[i].RunID {
			superseded = true // the owner wrote in T3; the status is about that
			break
		}
		if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
			reply = m.Text
		}
	}
	if !superseded {
		switch s.Thread.Status {
		case "failed", "cancelled", "interrupted", "rolled_back":
			return fail(outcomeFailed, orDefault(s.Error, s.Thread.Status))
		}
	}
	if reply == "" {
		return fail(outcomeEmpty, "")
	}
	return reply, nil
}
