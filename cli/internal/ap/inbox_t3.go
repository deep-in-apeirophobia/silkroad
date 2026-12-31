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
	"slices"
	"strings"
	"syscall"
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
	code   int    // exit code, if it has one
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
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // t3 closes its session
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
		te.code = exit.ExitCode()
	} else {
		te.detail = err.Error()
	}
	return stdout.Bytes(), te
}

func (t *t3CLI) run(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	// Every one of these commands answers at once, but starting t3 takes about
	// a second of CPU, and over 15 on a busy small node.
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

// phoneScopes is what a person's phone may do. orchestration:operate can start an
// agent with full access, so this is no boundary against them (docs/inbox.md);
// it leaves out the terminal, T3's settings and other people's sessions.
// Without filesystem:read the app shows no files or images, and takes the
// pairing for one from an old version.
var phoneScopes = []string{"orchestration:read", "orchestration:operate", "filesystem:read"}

const pairingTTL = "15m"

// pairingCode makes a one-time code. The session it is exchanged for gets label.
func (t *t3CLI) pairingCode(ctx context.Context, label string) (code string, expires time.Time, err error) {
	args := []string{"auth", "pairing", "create", "--json", "--label=" + label, "--ttl=" + pairingTTL}
	for _, s := range phoneScopes {
		args = append(args, "--scope="+s)
	}
	var v struct {
		Credential string    `json:"credential"`
		ExpiresAt  time.Time `json:"expiresAt"`
	}
	if err := t.runJSON(ctx, "", &v, args...); err != nil {
		return "", time.Time{}, err
	}
	if v.Credential == "" {
		return "", time.Time{}, &toolError{what: "t3 auth pairing", reason: "printed no code"}
	}
	return v.Credential, v.ExpiresAt, nil
}

// revokeDevices revokes the codes and sessions with label, and T3 closes their
// connections. Codes go first: one used in between is then among the sessions.
func (t *t3CLI) revokeDevices(ctx context.Context, label string) error {
	for _, kind := range []string{"pairing", "session"} {
		ids, err := t.labelled(ctx, kind, label)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := t.run(ctx, "", "auth", kind, "revoke", "--", id); err != nil {
				return err
			}
		}
	}
	// t3 also exits with 0 when it revoked nothing.
	left, err := t.labelled(ctx, "session", label)
	if err == nil && len(left) > 0 {
		err = fmt.Errorf("%d sessions are left after revoking them", len(left))
	}
	return err
}

// labelled lists the IDs of the pairing codes or sessions with label.
func (t *t3CLI) labelled(ctx context.Context, kind, label string) ([]string, error) {
	var list []struct {
		ID        string `json:"id"` // of a code
		Label     string `json:"label"`
		SessionID string `json:"sessionId"`
		Client    struct {
			Label string `json:"label"`
		} `json:"client"`
	}
	if err := t.runJSON(ctx, "", &list, "auth", kind, "list", "--json"); err != nil {
		return nil, err
	}
	var ids []string
	for _, v := range list {
		if v.Label == label || v.Client.Label == label {
			ids = append(ids, v.ID+v.SessionID) // one of them is empty
		}
	}
	return ids, nil
}

// t3Turn is what start and send print once the turn has ended.
type t3Turn struct {
	ThreadID string `json:"threadId"`
	Status   string `json:"status"`
	Reply    string `json:"reply"`
	Error    string `json:"error"`
}

var errNoProject = errors.New("the folder is not a T3 project")

// start starts a thread and waits for its first turn to end. The thread is
// returned with a *threadError too.
func (t *t3CLI) start(ctx context.Context, dir, title, prompt string) (t3Turn, error) {
	return t.turn(ctx, prompt, "thread", "start", "--wait", "--title="+title,
		"--provider="+t.provider, "--model="+t.model, "--json", dir, "-")
}

// send gives a thread a message and waits for that turn to end.
func (t *t3CLI) send(ctx context.Context, thread, prompt string) (t3Turn, error) {
	return t.turn(ctx, prompt, "thread", "send", "--wait", "--json", "--", thread, "-")
}

// turn runs one t3 command for the whole turn. The process takes about 150 MB
// meanwhile, but asking again and again would cost more: every t3 command is
// seconds of CPU. A turn that ended badly is a *threadError; any other error
// means that t3 did not say how it ended.
func (t *t3CLI) turn(ctx context.Context, prompt string, args ...string) (t3Turn, error) {
	var v t3Turn
	what := "t3 " + args[0] + " " + args[1]
	data, err := runTool(ctx, what, "/", []string{"T3CODE_HOME=" + t.home}, prompt, t.path, args...)
	if json.Unmarshal(data, &v) != nil || v.ThreadID == "" {
		var te *toolError
		switch {
		case errors.As(err, &te) && goneThread(te):
			return v, errNoThread
		case errors.As(err, &te) && strings.Contains(te.detail, "No T3 Code project matches"):
			return v, errNoProject
		case err == nil:
			err = &toolError{what: what, reason: "printed no thread ID"}
		}
		return v, err
	}
	// t3 exits with 1 after a failed turn and 2 if the agent waits for an answer.
	var te *toolError
	switch {
	case errors.As(err, &te) && te.code == 2:
		return v, &threadError{outcome: outcomeWaiting}
	case err != nil || v.Status != "completed":
		return v, &threadError{outcome: outcomeFailed, detail: cutText(orDefault(v.Error, v.Status), 1000)}
	case strings.TrimSpace(v.Reply) == "":
		return v, &threadError{outcome: outcomeEmpty}
	}
	return v, nil
}

// goneThread reports whether t3 refused because it does not know the thread.
func goneThread(te *toolError) bool {
	for _, gone := range []string{"is no longer available", "was not found", "is not a thread id"} {
		if strings.Contains(te.detail, gone) {
			return true
		}
	}
	return false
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

func (t *t3CLI) show(ctx context.Context, thread string, messages int) (*t3Thread, error) {
	var s t3Thread
	err := t.runJSON(ctx, "", &s, "thread", "show", "--json", fmt.Sprintf("--messages=%d", messages), "--", thread)
	var te *toolError
	if errors.As(err, &te) && goneThread(te) {
		return nil, errNoThread
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// findThread looks for the thread that a job started, among the project's
// newest. It returns "" if there is none.
func (t *t3CLI) findThread(ctx context.Context, dir, marker string) (string, error) {
	type listed struct {
		ThreadID  string    `json:"threadId"`
		CreatedAt time.Time `json:"createdAt"`
	}
	var threads []listed
	err := t.runJSON(ctx, "", &threads, "thread", "list", "--json", "--project="+dir)
	var te *toolError
	if errors.As(err, &te) && strings.Contains(te.detail, "No T3 Code project matches") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// T3 lists what changed last first, and closing a session that was idle for
	// two minutes, as long as a lease, is a change.
	slices.SortStableFunc(threads, func(a, b listed) int { return b.CreatedAt.Compare(a.CreatedAt) })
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

// wait is for a turn that an earlier attempt began, which no t3 command can be
// told to wait for. It follows a thread until the turn that began with the message mine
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
