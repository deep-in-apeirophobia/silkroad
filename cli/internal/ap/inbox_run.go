package ap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// `ap inbox run`: the runner of the Telegram inbox. It claims jobs from the
// gateway and carries each one through T3 (docs/inbox.md, "The runner"). The
// gateway owns all state, so the runner can be killed at any point: its leases
// run out and the jobs are claimed again.

type inboxJob struct {
	Job struct {
		ID      string `json:"id"`
		Kind    string `json:"kind"`
		Attempt int    `json:"attempt"`
	} `json:"job"`
	Person struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"person"`

	// Kind "route".
	Message    inboxMessage     `json:"message"`
	Candidates []inboxCandidate `json:"candidates"`

	// Kind "run".
	Conversation struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		ThreadID string `json:"thread_id"`
	} `json:"conversation"`
	Messages []inboxMessage `json:"messages"`
	History  []inboxHistory `json:"history"`
}

type inboxMessage struct {
	Text   string `json:"text"`
	SentAt string `json:"sent_at"`
}

type inboxHistory struct {
	Role string `json:"role"`
	Text string `json:"text"`
	At   string `json:"at"`
}

type inboxCandidate struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	LastMessage string    `json:"last_message"`
	LastReply   string    `json:"last_reply"`
	ActiveAt    time.Time `json:"active_at"`
}

// inboxTiming holds every delay, so that tests can shorten them.
type inboxTiming struct {
	claimWait  int           // seconds the gateway holds a claim open
	heartbeat  time.Duration // leases last 2 minutes
	retryMin   time.Duration // first pause after a failed gateway call
	retryMax   time.Duration
	callLimit  time.Duration // how long to retry one job call
	runLimit   time.Duration
	pollMin    time.Duration // between looks at a turn an earlier attempt began; grows to pollMax
	pollMax    time.Duration
	background time.Duration // how long a finished turn may wait for background tasks
	classify   time.Duration
}

var defaultInboxTiming = inboxTiming{
	claimWait:  25,
	heartbeat:  30 * time.Second,
	retryMin:   time.Second,
	retryMax:   time.Minute,
	callLimit:  15 * time.Minute,
	runLimit:   30 * time.Minute,
	pollMin:    15 * time.Second,
	pollMax:    time.Minute,
	background: 10 * time.Minute,
	classify:   60 * time.Second,
}

const (
	maxInboxReply = 32 << 10
	maxTitle      = 60
)

var (
	// errLeaseLost ends a job without a word to the gateway: someone else has
	// it, it is finished, or the person was denied.
	errLeaseLost = errors.New("lease lost")
	inboxID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type inboxRunner struct {
	c           *cmd
	http        *http.Client
	t3          *t3CLI
	claude      string
	routerModel string
	dir         string // one folder per person
	runnerID    string
	time        inboxTiming

	logMu sync.Mutex
}

func (c *cmd) inboxRun(args []string) error {
	fs := c.flags("inbox run")
	t3Path := fs.String("t3", "/opt/t3/t3", "")
	claude := fs.String("claude", "claude", "")
	dir := fs.String("dir", "/data/inbox", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("usage: ap inbox run [--t3 PATH] [--claude PATH] [--dir PATH]")
	}
	home := c.getenv("T3CODE_HOME")
	if home == "" {
		return usagef("ap inbox run needs T3CODE_HOME, the state directory of the T3 server to use")
	}
	workers, err := strconv.Atoi(orDefault(c.getenv("AP_INBOX_CONCURRENCY"), "1"))
	if err != nil || workers < 1 || workers > 16 {
		return usagef("AP_INBOX_CONCURRENCY must be a number from 1 to 16")
	}
	if _, err := c.client(); err != nil {
		return err
	}
	timing := defaultInboxTiming
	if c.inboxTiming != nil {
		timing = *c.inboxTiming
	}
	hc := c.httpClient
	if hc == nil {
		// Longer than the claim's long poll.
		hc = &http.Client{Timeout: time.Duration(timing.claimWait)*time.Second + 20*time.Second}
	}
	r := &inboxRunner{
		c:    c,
		http: hc,
		t3: &t3CLI{
			path: *t3Path, home: home,
			provider: orDefault(c.getenv("AP_INBOX_PROVIDER"), "claudeAgent"),
			model:    orDefault(c.getenv("AP_INBOX_MODEL"), "claude-sonnet-5-5"),
		},
		claude:      *claude,
		routerModel: orDefault(c.getenv("AP_INBOX_ROUTER_MODEL"), "haiku"),
		dir:         *dir,
		time:        timing,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	r.logf("waiting for T3 in %s", home)
	if r.runnerID, err = r.t3.waitReady(ctx, timing.retryMin); err != nil {
		return nil // stopped
	}
	r.logf("started, runner %s, %d jobs at once", r.runnerID, workers)
	var wg sync.WaitGroup
	work := func(claim string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.work(ctx, claim)
		}()
	}
	for range workers {
		work("/v1/inbox/claim")
	}
	if c.getenv("AP_INBOX_MOBILE") == "1" {
		r.logf("pairing phones too")
		work("/v1/inbox/access/claim")
	}
	wg.Wait()
	r.logf("stopped")
	return nil
}

// logf writes one line to the pod log. Pass IDs and errors made for logs only,
// never message text or names.
func (r *inboxRunner) logf(format string, a ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.c.stderr, "ap inbox: "+format+"\n", a...)
}

// call makes one gateway request. Credentials are read again each time: the
// kubelet replaces the ServiceAccount token while the runner lives.
func (r *inboxRunner) call(ctx context.Context, path string, in, out any) error {
	cfg, err := LoadConfig(r.c.getenv)
	if err != nil {
		return err
	}
	data, err := NewClient(cfg, r.http).DoContext(ctx, http.MethodPost, path, in)
	if err != nil {
		return err
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("unexpected gateway response: %w", err)
		}
	}
	return nil
}

// work claims jobs at one of the gateway's two queues and does them, one by one.
func (r *inboxRunner) work(ctx context.Context, claim string) {
	delay := r.time.retryMin
	for ctx.Err() == nil {
		var j inboxJob
		err := r.call(ctx, claim+"?wait="+strconv.Itoa(r.time.claimWait), map[string]string{"runner": r.runnerID}, &j)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.logf("claim failed, next try in %s: %v", delay, err)
			pause(ctx, delay)
			delay = min(2*delay, r.time.retryMax)
			continue
		}
		delay = r.time.retryMin
		if j.Job.ID != "" {
			r.handle(ctx, &j)
		}
	}
}

// handle carries one job to its end: completed, failed, or dropped because
// the lease is gone or the runner stops.
func (r *inboxRunner) handle(ctx context.Context, j *inboxJob) {
	id := j.Job.ID
	if !inboxID.MatchString(id) || !inboxID.MatchString(j.Person.ID) ||
		(j.Job.Kind == "run" && !inboxID.MatchString(j.Conversation.ID)) {
		r.logf("claimed a job with an unusable ID; leaving it to its lease")
		pause(ctx, r.time.retryMin)
		return
	}
	r.logf("job %s: %s, attempt %d", id, j.Job.Kind, j.Job.Attempt)

	jobCtx, lose := context.WithCancelCause(ctx)
	defer lose(nil)
	go r.keepLease(jobCtx, j, lose)

	runCtx, cancel := context.WithTimeout(jobCtx, r.time.runLimit)
	defer cancel()
	var err error
	switch j.Job.Kind {
	case "route":
		err = r.route(runCtx, jobCtx, j)
	case "run":
		err = r.run(runCtx, jobCtx, j)
	case "pair":
		err = r.pair(runCtx, jobCtx, j)
	case "unpair":
		err = r.unpair(runCtx, jobCtx, j)
	default:
		err = fmt.Errorf("this runner does not know %q jobs", j.Job.Kind)
	}
	switch {
	case ctx.Err() != nil:
		r.logf("job %s: left unfinished, stopping", id)
		return
	case errors.Is(err, errLeaseLost) || errors.Is(context.Cause(jobCtx), errLeaseLost):
		r.logf("job %s: lease lost, dropped", id)
		return
	case err == nil:
		r.logf("job %s: done", id)
		return
	}
	if runCtx.Err() != nil {
		err = fmt.Errorf("not finished after %s: %w", r.time.runLimit, err)
	}
	r.logf("job %s: failed: %s", id, logText(err))
	body := map[string]any{"error": cutText(err.Error(), 2000)}
	var te *threadError
	if errors.As(err, &te) && te.link != "" {
		body["thread_url"] = te.link
	}
	if err := r.jobCall(jobCtx, j, "fail", body, nil); err != nil && ctx.Err() == nil {
		r.logf("job %s: could not report the failure: %v", id, err)
	}
}

// keepLease renews the lease until ctx ends, and ends the job when the gateway
// says it is no longer ours.
func (r *inboxRunner) keepLease(ctx context.Context, j *inboxJob, lose context.CancelCauseFunc) {
	for pause(ctx, r.time.heartbeat) {
		if err := r.jobCall(ctx, j, "heartbeat", map[string]any{}, nil); errors.Is(err, errLeaseLost) {
			lose(errLeaseLost)
			return
		}
	}
}

// jobCall posts to one of the job's endpoints, retrying network and server
// errors. Any answer that means the job is not ours is errLeaseLost.
func (r *inboxRunner) jobCall(ctx context.Context, j *inboxJob, action string, body map[string]any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, r.time.callLimit)
	defer cancel()
	body["attempt"] = j.Job.Attempt
	for delay := r.time.retryMin; ; delay = min(2*delay, r.time.retryMax) {
		err := r.call(ctx, "/v1/inbox/jobs/"+j.Job.ID+"/"+action, body, out)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests {
			if apiErr.Code == "lease_lost" || (apiErr.Status == http.StatusNotFound && action != "route") {
				return errLeaseLost
			}
			// 401: the token may be rotating or TokenReview slow; try again.
			if apiErr.Status != http.StatusUnauthorized {
				return err
			}
		}
		if err == nil {
			return nil
		}
		if !pause(ctx, delay) {
			return err
		}
	}
}

// route answers a route job: which conversation the message belongs to.
func (r *inboxRunner) route(ctx, jobCtx context.Context, j *inboxJob) error {
	id, title, err := r.classify(ctx, j)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		r.logf("job %s: classifier: %s; using the most recent conversation", j.Job.ID, logText(err))
		id, title = fallbackRoute(j, time.Now())
	}
	if id != "" {
		err := r.jobCall(jobCtx, j, "route", map[string]any{"conversation_id": id}, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			return err
		}
		title = messageTitle(j.Message.Text) // the conversation is gone
	}
	return r.jobCall(jobCtx, j, "route", map[string]any{"title": title}, nil)
}

// fallbackRoute is the choice without a model: the conversation used in the
// last 6 hours, or a new one.
func fallbackRoute(j *inboxJob, now time.Time) (id, title string) {
	var best inboxCandidate
	for _, c := range j.Candidates {
		if now.Sub(c.ActiveAt) <= 6*time.Hour && c.ActiveAt.After(best.ActiveAt) {
			best = c
		}
	}
	if best.ID != "" {
		return best.ID, ""
	}
	return "", messageTitle(j.Message.Text)
}

func messageTitle(text string) string {
	return orDefault(oneLine(text, maxTitle), "New conversation")
}

// run answers a run job: it brings the messages into the conversation's
// thread, waits for the agent and returns its reply.
func (r *inboxRunner) run(ctx, jobCtx context.Context, j *inboxJob) error {
	dir := filepath.Join(r.dir, j.Person.ID)
	_, statErr := os.Stat(dir)
	if err := writePersonFolder(dir, j.Person.ID, j.Person.Name); err != nil {
		return err
	}
	thread := j.Conversation.ThreadID
	if j.Job.Attempt > 1 {
		reply, next, err := r.resume(ctx, jobCtx, j, dir)
		if err != nil {
			return err
		}
		if reply != "" {
			return r.complete(jobCtx, j, reply)
		}
		thread = next
	}

	if thread != "" {
		turn, err := r.t3.send(ctx, thread, inboxPrompt(j, nil))
		if err == nil {
			return r.complete(jobCtx, j, turn.Reply)
		}
		var te *toolError
		if errors.As(err, &te) {
			// t3 refused the message. An archived thread, or one stuck on a
			// question nobody here can answer, never takes another.
			state, serr := r.t3.show(ctx, thread, 20)
			if serr == nil && state.unusable() {
				r.logf("job %s: thread cannot take messages, starting another", j.Job.ID)
				err = errNoThread
			}
		}
		if !errors.Is(err, errNoThread) {
			return err
		}
	}

	name := personName(j.Person.Name)
	title := name + ": " + orDefault(oneLine(j.Conversation.Title, maxTitle), "Telegram")
	if statErr != nil {
		if err := r.t3.addProject(ctx, dir, name); err != nil {
			return err
		}
	}
	turn, err := r.t3.start(ctx, dir, title, inboxPrompt(j, j.History))
	if errors.Is(err, errNoProject) {
		if err := r.t3.addProject(ctx, dir, name); err != nil {
			return err
		}
		turn, err = r.t3.start(ctx, dir, title, inboxPrompt(j, j.History))
	}
	if turn.ThreadID != "" { // also after a failed turn, so that a retry goes on there
		if err := r.recordThread(jobCtx, j, turn.ThreadID); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	return r.complete(jobCtx, j, turn.Reply)
}

// deviceLabel marks the codes and sessions made for a person. T3 puts a code's
// label on the session it is exchanged for, whatever the device calls itself.
func deviceLabel(personID string) string { return "inbox:" + personID }

// pair answers a pair job with a one-time code for the T3 Code app. The
// person's project is made first, so that they find it in the app.
func (r *inboxRunner) pair(ctx, jobCtx context.Context, j *inboxJob) error {
	dir := filepath.Join(r.dir, j.Person.ID)
	if err := writePersonFolder(dir, j.Person.ID, j.Person.Name); err != nil {
		return err
	}
	if err := r.t3.addProject(ctx, dir, personName(j.Person.Name)); err != nil {
		return err
	}
	code, expires, err := r.t3.pairingCode(ctx, deviceLabel(j.Person.ID))
	if err != nil {
		return err
	}
	return r.jobCall(jobCtx, j, "access", map[string]any{"code": code, "expires_at": expires}, nil)
}

// unpair answers an unpair job once T3 has no code or session of the person.
func (r *inboxRunner) unpair(ctx, jobCtx context.Context, j *inboxJob) error {
	if err := r.t3.revokeDevices(ctx, deviceLabel(j.Person.ID)); err != nil {
		return err
	}
	return r.jobCall(jobCtx, j, "access", map[string]any{}, nil)
}

// resume looks for what an earlier attempt left, so that the agent does not get
// a message twice. It returns the reply if that attempt's turn gave one.
// Otherwise the message has to be sent (again): to thread, or to a new one if
// thread is "".
func (r *inboxRunner) resume(ctx, jobCtx context.Context, j *inboxJob, dir string) (reply, thread string, err error) {
	marker := inboxMarker(j.Job.ID)
	mine := byMarker(marker)
	var state *t3Thread
	if thread = j.Conversation.ThreadID; thread != "" {
		state, err = r.t3.show(ctx, thread, allMessages)
		if errors.Is(err, errNoThread) {
			thread, state = "", nil
		} else if err != nil {
			return "", "", err
		}
	}
	if state == nil || (state.unusable() && state.find(mine) < 0) {
		// The earlier attempt may have started another thread and died before
		// the gateway heard of it.
		found, err := r.t3.findThread(ctx, dir, marker)
		if err != nil || found == "" {
			return "", "", err
		}
		thread = found
		if err := r.recordThread(jobCtx, j, thread); err != nil {
			return "", "", err
		}
		if state, err = r.t3.show(ctx, thread, allMessages); err != nil {
			return "", "", err
		}
	}
	if !state.unusable() && (state.find(mine) >= 0 || state.busy()) {
		reply, err = r.t3.wait(ctx, thread, mine, r.time)
		var te *threadError
		if err == nil || !errors.As(err, &te) {
			return reply, thread, err
		}
		// The message never arrived, or its turn failed and T3 has given it up.
		r.logf("job %s: sending again: %s", j.Job.ID, logText(err))
		if te.outcome != outcomeWaiting {
			return "", thread, nil
		}
	} else if !state.unusable() {
		return "", thread, nil
	}
	r.logf("job %s: thread cannot take messages, starting another", j.Job.ID)
	return "", "", nil
}

func (r *inboxRunner) recordThread(ctx context.Context, j *inboxJob, thread string) error {
	return r.jobCall(ctx, j, "thread", map[string]any{"thread_id": thread, "runner": r.runnerID}, nil)
}

func (r *inboxRunner) complete(ctx context.Context, j *inboxJob, reply string) error {
	return r.jobCall(ctx, j, "complete", map[string]any{"reply": cutText(reply, maxInboxReply)}, nil)
}

// pause waits for d and reports whether ctx is still alive.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// cutText shortens s to at most n bytes without splitting a character.
func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const more = "..."
	s = s[:n-len(more)]
	for len(s) > 0 {
		if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s + more
}

// oneLine makes outside text safe as a title or name: no control characters or
// text direction overrides, single spaces, at most n characters.
func oneLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Bidi_Control, r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = strings.TrimSpace(string(r[:n]))
	}
	return s
}
