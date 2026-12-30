package ap

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The chat bridge connects people who write to the Telegram bot with T3
// threads in this environment (docs/agent-env.md, "Chat"). It fetches one
// message at a time from the gateway, runs it with the `t3` CLI and returns the
// agent's last message. agent-env/entrypoint.sh starts it.

type chatBridge struct {
	client   func() (*Client, error) // a new one each time: the ServiceAccount token rotates
	ready    func() error            // whether T3 is up
	dir      string                  // each person gets the project <dir>/telegram-<id>
	home     string
	instance string
	logf     func(string, ...any)

	limit time.Duration // for one answer; under the gateway's chatRunLimit
	pause time.Duration // after an error
}

type chatJob struct {
	ID         int64  `json:"id"`
	TelegramID int64  `json:"telegram_id"`
	Chat       int64  `json:"chat"`
	Title      string `json:"title"`
	Thread     string `json:"thread"`
	Intro      string `json:"intro"`
	Text       string `json:"text"`
	Key        string `json:"key"`
}

func (c *cmd) chatBridge(args []string) error {
	port := c.getenv("T3_PORT")
	if port == "" {
		port = "3773"
	}
	fs := c.flags("chat-bridge")
	dir := fs.String("dir", "/data/repos", "")
	workers := fs.Int("workers", 1, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *workers < 1 || *workers > 8 {
		return usagef("usage: ap chat-bridge [--dir DIR] [--workers 1-8]")
	}
	if _, err := c.client(); err != nil {
		return err
	}
	var id [16]byte
	rand.Read(id[:])
	b := chatBridge{client: c.client, ready: func() error { return t3Ready(port) }, dir: *dir, home: c.getenv("HOME"), instance: hex.EncodeToString(id[:]), limit: 30 * time.Minute, pause: 10 * time.Second,
		logf: func(f string, a ...any) { fmt.Fprintf(c.stderr, "chat-bridge: "+f+"\n", a...) }}
	b.logf("started, %d at a time", *workers)
	var wg sync.WaitGroup
	for range *workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if err := b.step(); err != nil {
					b.logf("%v", err)
					time.Sleep(b.pause)
				}
			}
		}()
	}
	wg.Wait() // never: agent-env stops the process
	return nil
}

// t3Ready keeps the bridge from taking messages while T3 starts or stops.
func t3Ready(port string) error {
	cl := http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Get("http://127.0.0.1:" + port + "/.well-known/t3/environment")
	if err != nil {
		return errors.New("T3 is not up")
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("T3 answers HTTP %d", resp.StatusCode)
	}
	return nil
}

func (b *chatBridge) call(path string, in any) ([]byte, error) {
	cl, err := b.client()
	if err != nil {
		return nil, err
	}
	return cl.Do(http.MethodPost, path, in)
}

// step answers one message, or returns after a poll that found none.
func (b *chatBridge) step() error {
	if err := b.ready(); err != nil {
		return err
	}
	data, err := b.call("/v1/chat/next", map[string]string{"instance": b.instance})
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var j chatJob
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("unreadable message: %w", err)
	}
	answer, thread, err := b.run(j)
	if err != nil {
		// Details stay in this log: they can hold paths and settings.
		b.logf("message %d: %v", j.ID, err)
		var limit errChatLimit
		switch {
		case errors.As(err, &limit):
			answer = fmt.Sprintf("This is taking longer than %d minutes. The agent goes on; ask in this thread later how it went.", int(b.limit.Minutes()))
		case usageLimit.MatchString(err.Error()):
			answer = "The agent has reached its usage limit. Try again later."
		default:
			answer = "The agent could not answer. Try again, or start a new thread with /new."
		}
	}
	// Until it is delivered. The gateway answers 404 once it has given up on
	// the message; anything else can pass: a deploy, a rotated token, Telegram.
	path := "/v1/chat/" + strconv.FormatInt(j.ID, 10) + "/done"
	for {
		_, err = b.call(path, map[string]string{"text": answer, "thread": thread})
		var ae *APIError
		if err == nil || (errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusBadRequest)) {
			return err
		}
		b.logf("deliver message %d: %v", j.ID, err)
		time.Sleep(b.pause)
	}
}

// usageLimit matches what providers say when a quota or a balance is used up.
var usageLimit = regexp.MustCompile(`(?i)(usage|rate|spend\w*|hour|weekly) limit|credit balance|quota`)

type errChatLimit struct{ error }

// t3Run is what `t3 thread start` and `send` print with --wait --json (T3
// 0.1.15).
type t3Run struct {
	ThreadID string  `json:"threadId"`
	Status   string  `json:"status"`
	Reply    *string `json:"reply"`
	Error    *string `json:"error"`
}

var errT3Gone = errors.New("the T3 thread is gone")

// t3 runs the t3 CLI. One call costs many seconds of CPU, so there is one per
// answer, which waits, and no polling.
func (b *chatBridge) t3(stdin string, limit time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "t3", args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // it closes its session
	cmd.WaitDelay = 10 * time.Second
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, errChatLimit{fmt.Errorf("t3 %s: no result in %s", strings.Join(args[:2], " "), limit)}
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		// Not any "was not found": the message would be sent a second time.
		if thread := args[len(args)-2]; args[1] == "send" && (strings.Contains(msg, "Thread "+thread+" was not found") || strings.Contains(msg, "Thread "+thread+" is no longer available")) {
			return nil, errT3Gone
		}
		err = fmt.Errorf("t3 %s: %w: %.300s", strings.Join(args[:2], " "), err, msg)
	}
	return stdout.Bytes(), err
}

// run gets an answer from the job's thread, or from a new one if it has none
// or T3 no longer knows it. The thread is returned with an error too, if known.
func (b *chatBridge) run(j chatJob) (answer, thread string, err error) {
	if err := b.saveKey(j); err != nil {
		return "", "", err
	}
	var r t3Run
	err = errT3Gone
	if j.Thread != "" {
		r, err = b.ask(j.Text, "send", "--", j.Thread, "-")
		r.ThreadID = j.Thread
	}
	if errors.Is(err, errT3Gone) {
		r, err = b.start(j)
	}
	if err != nil {
		return "", r.ThreadID, err
	}
	if r.Reply != nil {
		answer = *r.Reply
	}
	return answer, r.ThreadID, nil
}

// ask runs `t3 thread <args>` and waits for the agent.
func (b *chatBridge) ask(text, verb string, args ...string) (t3Run, error) {
	var r t3Run
	out, err := b.t3(text, b.limit, append([]string{"thread", verb, "--wait", "--json"}, args...)...)
	// With --wait, t3 prints the run and exits 1 if it failed, and 2 if the
	// agent waits for an answer.
	if json.Unmarshal(out, &r) != nil || r.ThreadID == "" {
		return r, cmp.Or(err, fmt.Errorf("t3 thread %s: no run in its output", verb))
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return r, nil
	case errors.As(err, &exit) && exit.ExitCode() == 2:
		reply := "The agent is waiting for an answer that can only be given inside T3. Ask the owner, or start over with /new."
		if r.Reply != nil && *r.Reply != "" {
			reply = *r.Reply + "\n\n" + reply
		}
		r.Reply = &reply
		return r, nil
	}
	reason := ""
	if r.Error != nil {
		reason = firstLine(*r.Error)
	}
	return r, fmt.Errorf("the run ended as %s: %s", r.Status, reason)
}

func (b *chatBridge) start(j chatJob) (t3Run, error) {
	project := filepath.Join(b.dir, chatProject(j.TelegramID))
	_, statErr := os.Stat(project)
	if err := os.MkdirAll(project, 0o755); err != nil {
		return t3Run{}, err
	}
	add := func() {
		// Fails if T3 has it already, which is fine.
		_, _ = b.t3("", 2*time.Minute, "project", "add", "--title="+chatProject(j.TelegramID), "--", project)
	}
	if statErr != nil {
		add()
	}
	title := fmt.Sprintf("Telegram #%d: %s", j.Chat, j.Title)
	start := func() (t3Run, error) {
		return b.ask(j.Intro+j.Text, "start", "--title="+title, "--", project, "-")
	}
	r, err := start()
	if err != nil && strings.Contains(err.Error(), "No T3 Code project") {
		add()
		r, err = start()
	}
	var limit errChatLimit
	if errors.As(err, &limit) {
		// The agent goes on. Find its thread, so that the person can too.
		r.ThreadID = b.find(project, title)
	}
	return r, err
}

func (b *chatBridge) find(project, title string) string {
	out, err := b.t3("", 2*time.Minute, "thread", "list", "--json", "--project", project)
	var threads []struct {
		ThreadID string `json:"threadId"`
		Title    string `json:"title"`
	}
	if err != nil || json.Unmarshal(out, &threads) != nil {
		return ""
	}
	for _, t := range threads { // newest first
		if t.Title == title {
			return t.ThreadID
		}
	}
	return ""
}

// ---- the person's key ----

func chatProject(telegramID int64) string { return "telegram-" + strconv.FormatInt(telegramID, 10) }

var chatProjectDir = regexp.MustCompile(`^telegram-[1-9][0-9]{0,18}$`)

// chatKeyFile is outside the project, because agents publish whole folders.
func chatKeyFile(home, project string) string {
	return filepath.Join(home, ".local", "state", "ap-chat", project)
}

func (b *chatBridge) saveKey(j chatJob) error {
	f := chatKeyFile(b.home, chatProject(j.TelegramID))
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return err
	}
	// Two answers to one person may write it at once, with the same content.
	return os.WriteFile(f, []byte(j.Key), 0o600)
}

var chatKeyPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// chatKeyHere returns the key of the person whose project the working
// directory is in, or "".
func chatKeyHere(getenv func(string) string) string {
	dir, err := os.Getwd()
	if err != nil || getenv("HOME") == "" {
		return ""
	}
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		if chatProjectDir.MatchString(part) {
			key, err := os.ReadFile(chatKeyFile(getenv("HOME"), part))
			if err == nil && chatKeyPattern.Match(key) {
				return string(key)
			}
		}
	}
	return ""
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return fmt.Sprintf("%.200s", s)
}
