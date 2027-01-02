package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

// The HTTP half of the Telegram inbox (docs/inbox.md): the runner's job calls
// and the owner's admin calls. inbox_telegram.go is the bot's half.

const (
	inboxMaxWait = 25 * time.Second // under the server's 30 s read timeout
	// inboxRecheck is how often a waiting claim looks for leases that ran
	// out and retries that are due, which nothing announces.
	inboxRecheck = 2 * time.Second

	inboxMaxReply      = 32 << 10
	inboxReplyParts    = 4
	inboxExcerptRunes  = 300
	inboxMaxErrorRunes = 2000
	inboxMaxIDBytes    = 200

	telegramMaxUnits = 4096 // UTF-16 code units in one message
	personNameRunes  = 64
)

func (s *Server) inboxConfigured() bool {
	return s.cfg.InboxIdentity != "" && s.cfg.TelegramOwner != 0
}

// inboxOn refuses calls while the inbox is not configured.
func (s *Server) inboxOn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.inboxConfigured() {
			writeError(w, http.StatusBadRequest, "inbox_unavailable", "the inbox is not configured on this gateway", "")
			return
		}
		next(w, r)
	}
}

// inboxRunner allows only the configured inbox identity, not even admin.
func (s *Server) inboxRunner(next http.HandlerFunc) http.HandlerFunc {
	return s.inboxOn(func(w http.ResponseWriter, r *http.Request) {
		if identityFrom(r.Context()).Name != s.cfg.InboxIdentity {
			writeError(w, http.StatusForbidden, "forbidden", "only the inbox identity may call this endpoint", "")
			return
		}
		next(w, r)
	})
}

// inboxChanged returns a channel that closes at the next inboxNotify.
func (s *Server) inboxChanged() <-chan struct{} {
	s.inboxMu.Lock()
	defer s.inboxMu.Unlock()
	return s.inboxNews
}

// inboxNotify makes waiting claims look again.
func (s *Server) inboxNotify() {
	s.inboxMu.Lock()
	defer s.inboxMu.Unlock()
	close(s.inboxNews)
	s.inboxNews = make(chan struct{})
}

// ---- wire format ----

type inboxJobView struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Attempt        int    `json:"attempt"`
	LeaseExpiresAt string `json:"lease_expires_at"`
}

type inboxPersonRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type inboxMessageView struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	SentAt string `json:"sent_at"`
}

type inboxCandidateView struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	LastMessage string `json:"last_message"`
	LastReply   string `json:"last_reply"`
	ActiveAt    string `json:"active_at"`
}

type inboxConversationView struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	ThreadID *string `json:"thread_id"`
}

type inboxEntryView struct {
	Role string `json:"role"`
	Text string `json:"text"`
	At   string `json:"at"`
}

type inboxRouteClaim struct {
	Job        inboxJobView         `json:"job"`
	Person     inboxPersonRef       `json:"person"`
	Message    inboxMessageView     `json:"message"`
	Candidates []inboxCandidateView `json:"candidates"`
}

type inboxRunClaim struct {
	Job          inboxJobView          `json:"job"`
	Person       inboxPersonRef        `json:"person"`
	Conversation inboxConversationView `json:"conversation"`
	Messages     []inboxMessageView    `json:"messages"`
	History      []inboxEntryView      `json:"history"`
}

type inboxAccessClaim struct {
	Job    inboxJobView   `json:"job"`
	Person inboxPersonRef `json:"person"`
}

func excerpt(text string, runes int) string {
	n := 0
	for i := range text {
		if n == runes {
			return text[:i]
		}
		n++
	}
	return text
}

func inboxClaimJSON(c *store.InboxClaim) any {
	job := inboxJobView{c.Job.ID, c.Job.Kind, c.Job.Attempt, rfc3339(c.Job.LeaseExpiresAt)}
	person := inboxPersonRef{c.Person.ID, c.Person.Name}
	if c.Job.Kind == store.JobPair || c.Job.Kind == store.JobUnpair {
		return inboxAccessClaim{job, person}
	}
	msgs := make([]inboxMessageView, 0, len(c.Messages))
	for _, m := range c.Messages {
		msgs = append(msgs, inboxMessageView{m.ID, m.Text, rfc3339(m.SentAt)})
	}
	if c.Job.Kind == store.JobRoute {
		out := inboxRouteClaim{Job: job, Person: person, Message: msgs[0], Candidates: []inboxCandidateView{}}
		for _, v := range c.Candidates {
			out.Candidates = append(out.Candidates, inboxCandidateView{v.ID, v.Title,
				excerpt(v.LastMessage, inboxExcerptRunes), excerpt(v.LastReply, inboxExcerptRunes), rfc3339(v.ActiveAt)})
		}
		return out
	}
	out := inboxRunClaim{Job: job, Person: person, Messages: msgs,
		Conversation: inboxConversationView{ID: c.Conversation.ID, Title: c.Conversation.Title}}
	if c.Conversation.ThreadID != "" {
		out.Conversation.ThreadID = &c.Conversation.ThreadID
	}
	out.History = make([]inboxEntryView, 0, len(c.History))
	for _, e := range c.History {
		out.History = append(out.History, inboxEntryView{e.Role, e.Text, rfc3339(e.At)})
	}
	return out
}

// ---- jobs ----

func validInboxID(v string) bool { return v != "" && len(v) <= inboxMaxIDBytes }

func (s *Server) handleInboxClaim(w http.ResponseWriter, r *http.Request) {
	s.inboxPoll(w, r, &s.inboxPolled, nil)
}

// inboxPoll holds a claim open until claim returns a job or the time is up.
// polled, guarded by inboxMu, records that the runner asked.
func (s *Server) inboxPoll(w http.ResponseWriter, r *http.Request, polled *time.Time, claim func(context.Context) (any, error)) {
	wait := time.Duration(0)
	if r.URL.Query().Has("wait") {
		n, err := strconv.Atoi(r.URL.Query().Get("wait"))
		if err != nil || n < 0 || n > int(inboxMaxWait/time.Second) {
			writeError(w, http.StatusBadRequest, "invalid_request", "wait must be from 0 to 25 seconds", "")
			return
		}
		wait = time.Duration(n) * time.Second
	}
	var req struct {
		Runner string `json:"runner"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validInboxID(req.Runner) {
		writeError(w, http.StatusBadRequest, "invalid_request", "runner must be the T3 environment id", "")
		return
	}
	if claim == nil {
		claim = func(ctx context.Context) (any, error) { return s.claimInboxJob(ctx, req.Runner) }
	}
	ctx := r.Context()
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.inboxMu.Lock()
		*polled = s.now()
		s.inboxMu.Unlock()
		changed := s.inboxChanged() // before looking, so nothing slips between
		if s.stopping.Err() != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		job, err := claim(ctx)
		if ctx.Err() != nil {
			return // the runner hung up; a job just claimed waits out its lease
		}
		if err != nil {
			s.internalError(w, "claim inbox job", err)
			return
		}
		if job != nil {
			writeJSON(w, http.StatusOK, job)
			return
		}
		recheck := time.NewTimer(inboxRecheck)
		select {
		case <-ctx.Done():
		case <-s.stopping.Done():
		case <-changed:
		case <-recheck.C:
		case <-deadline.C:
			recheck.Stop()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		recheck.Stop()
	}
}

func (s *Server) inboxLeaseRanOut(j store.InboxJob) store.InboxCompose {
	return s.inboxFailed(j, "the runner's lease ran out on every attempt", "")
}

// claimInboxJob returns the wire form of the next route or run job, or nil.
func (s *Server) claimInboxJob(ctx context.Context, runner string) (any, error) {
	claim, dead, err := s.st.ClaimInboxJob(ctx, runner, s.now(), s.inboxLeaseRanOut)
	if err != nil {
		return nil, err
	}
	s.inboxClaimed(claim, dead)
	if claim == nil {
		return nil, nil
	}
	if claim.Job.Kind == store.JobRun {
		s.inboxTyping(claim.Person.TelegramID) // the first heartbeat is 30 s away
	}
	return inboxClaimJSON(claim), nil
}

// inboxClaimed counts and logs a claim, nil if there was no job, and the jobs
// given up on the way.
func (s *Server) inboxClaimed(claim *store.InboxClaim, dead []store.InboxJob) {
	for _, j := range dead {
		s.mInboxJobs.Inc(j.Kind, "expired")
		s.mInboxJobs.Inc(j.Kind, "failed")
		s.log.Warn("inbox job given up: its lease ran out", "job", j.ID, "kind", j.Kind)
	}
	if len(dead) > 0 {
		s.Wake()
	}
	if claim != nil {
		if claim.Reclaimed {
			s.mInboxJobs.Inc(claim.Job.Kind, "expired")
		}
		s.log.Info("inbox job claimed", "job", claim.Job.ID, "kind", claim.Job.Kind, "attempt", claim.Job.Attempt,
			"conversation", claim.Job.ConversationID)
	}
}

// decodeInboxJob reads a job call's body into req, whose attempt field
// attempt points at.
func (s *Server) decodeInboxJob(w http.ResponseWriter, r *http.Request, req any, attempt *int) bool {
	if !decodeJSON(w, r, req) {
		return false
	}
	if *attempt < 1 {
		writeError(w, http.StatusBadRequest, "invalid_request", "attempt is required", "")
		return false
	}
	return true
}

func (s *Server) inboxJobError(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, store.ErrLeaseLost):
		writeError(w, http.StatusConflict, "lease_lost", "the job is finished, was claimed again or was cancelled", "")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no such job", "")
	case errors.Is(err, store.ErrWrongKind):
		writeError(w, http.StatusBadRequest, "invalid_request", "this call is for the other kind of job", "")
	default:
		s.internalError(w, what, err)
	}
}

func (s *Server) handleInboxHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt int `json:"attempt"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	until, p, err := s.st.HeartbeatInboxJob(r.Context(), r.PathValue("id"), req.Attempt, s.now())
	if err != nil {
		s.inboxJobError(w, "inbox heartbeat", err)
		return
	}
	if p.Status == store.PersonAllowed { // not while someone is being removed
		s.inboxTyping(p.TelegramID)
	}
	writeJSON(w, http.StatusOK, map[string]string{"lease_expires_at": rfc3339(until)})
}

// inboxTyping shows "typing" in the chat, in the background: the lease must
// not depend on Telegram.
func (s *Server) inboxTyping(chat int64) {
	t, ok := s.cfg.Providers["telegram"].(interface {
		Typing(ctx context.Context, chatID int64) error
	})
	if !ok {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := t.Typing(ctx, chat); err != nil {
			s.log.Info("telegram: could not show typing", "err", err)
		}
	}()
}

func (s *Server) handleInboxRoute(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt        int    `json:"attempt"`
		ConversationID string `json:"conversation_id"`
		Title          string `json:"title"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	if (req.ConversationID == "") == (strings.TrimSpace(req.Title) == "") {
		writeError(w, http.StatusBadRequest, "invalid_request", "send either conversation_id or title", "")
		return
	}
	c, err := s.st.RouteInboxJob(r.Context(), r.PathValue("id"), req.Attempt, req.ConversationID, req.Title, s.now())
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such job, or no such conversation of this person", "")
		return
	}
	if err != nil {
		s.inboxJobError(w, "route inbox job", err)
		return
	}
	s.mInboxJobs.Inc(store.JobRoute, "done")
	s.inboxNotify()
	writeJSON(w, http.StatusOK, map[string]string{"id": c.ID, "title": c.Title})
}

func (s *Server) handleInboxThread(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt  int    `json:"attempt"`
		ThreadID string `json:"thread_id"`
		Runner   string `json:"runner"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	if !validInboxID(req.ThreadID) || !validInboxID(req.Runner) {
		writeError(w, http.StatusBadRequest, "invalid_request", "thread_id and runner are required", "")
		return
	}
	if err := s.st.SetInboxThread(r.Context(), r.PathValue("id"), req.Attempt, req.ThreadID, req.Runner); err != nil {
		s.inboxJobError(w, "record inbox thread", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInboxComplete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt int    `json:"attempt"`
		Reply   string `json:"reply"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	if strings.TrimSpace(req.Reply) == "" || len(req.Reply) > inboxMaxReply {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("reply must be 1 to %d bytes", inboxMaxReply), "")
		return
	}
	id := r.PathValue("id")
	msgID, repeated, err := s.st.CompleteInboxJob(r.Context(), id, req.Attempt, req.Reply, s.now(),
		func(p store.InboxPerson, c store.InboxConversation) []store.Message {
			var msgs []store.Message
			for i, part := range splitTelegram(c.Title+"\n\n"+strings.TrimSpace(req.Reply), telegramMaxUnits, inboxReplyParts) {
				m := s.inboxMessage(store.InboxReply, p, c, part)
				m.Identity = s.cfg.InboxIdentity
				if i > 0 {
					m.AfterID = msgs[i-1].ID
				}
				msgs = append(msgs, m)
			}
			return msgs
		})
	if err != nil {
		s.inboxJobError(w, "complete inbox job", err)
		return
	}
	if !repeated {
		s.mInboxJobs.Inc(store.JobRun, "done")
		s.log.Info("inbox job done", "job", id, "message", msgID)
		s.Wake()
		s.inboxNotify() // messages that arrived meanwhile
	}
	writeJSON(w, http.StatusAccepted, messageResponse{ID: msgID, Status: store.StatusQueued})
}

func (s *Server) handleInboxFail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Attempt   int    `json:"attempt"`
		Error     string `json:"error"`
		ThreadURL string `json:"thread_url"`
	}
	if !s.decodeInboxJob(w, r, &req, &req.Attempt) {
		return
	}
	if e := validateMessage(messageRequest{Body: "x", ThreadURL: req.ThreadURL}); e != nil {
		writeError(w, e.status, e.code, e.msg, "")
		return
	}
	id := r.PathValue("id")
	msg := store.CleanLine(req.Error, inboxMaxErrorRunes)
	if msg == "" {
		msg = "no error given"
	}
	kind, gaveUp, err := s.st.FailInboxJob(r.Context(), id, req.Attempt, msg, s.now(), func(j store.InboxJob) store.InboxCompose {
		return s.inboxFailed(j, msg, req.ThreadURL)
	})
	if err != nil {
		s.inboxJobError(w, "fail inbox job", err)
		return
	}
	// The error text may quote the person, so it stays out of the log.
	s.log.Warn("inbox job attempt failed", "job", id, "kind", kind, "attempt", req.Attempt, "given_up", gaveUp)
	if gaveUp {
		s.mInboxJobs.Inc(kind, "failed")
		s.Wake()
		s.inboxNotify()
	} else {
		s.mInboxJobs.Inc(kind, "retry")
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- outbound messages ----

// inboxMessage is a message to p's own chat. Its recipient names no Telegram
// id, since the inbox identity can list the messages it sent.
func (s *Server) inboxMessage(kind string, p store.InboxPerson, c store.InboxConversation, body string) store.Message {
	to := p.ID
	if c.ID != "" {
		to = c.ID
	}
	return store.Message{
		ID:             newMessageID(),
		Identity:       GatewayIdentity,
		Channel:        "telegram",
		Recipient:      "inbox:" + to,
		Address:        strconv.FormatInt(p.TelegramID, 10),
		Body:           body,
		Status:         store.StatusQueued,
		NextAttemptAt:  s.now(),
		Inbox:          kind,
		PersonID:       p.ID,
		ConversationID: c.ID,
	}
}

func (s *Server) inboxNotice(body string) store.InboxCompose {
	return func(p store.InboxPerson, c store.InboxConversation) []store.Message {
		return []store.Message{s.inboxMessage(store.InboxNotice, p, c, body)}
	}
}

// usageLimit matches what providers say when a quota or a balance is used up.
var usageLimit = regexp.MustCompile(`(?i)(usage|rate|spend\w*|hour|weekly) limit|credit balance|quota`)

// inboxFailed tells the person that a job was given up, and the owner why. For
// an unpair job, which goes on, it tells only the owner.
func (s *Server) inboxFailed(j store.InboxJob, errMsg, threadURL string) store.InboxCompose {
	return func(p store.InboxPerson, c store.InboxConversation) []store.Message {
		text := "Sorry, something went wrong and I could not answer. Please send your message again later."
		if usageLimit.MatchString(errMsg) {
			text = "Sorry, the agent has reached its usage limit, so I could not answer. Please send your message again later."
		}
		if j.Kind == store.JobPair {
			text = "Sorry, I could not make a code for the T3 Code app. Please send /mobile again later."
		}
		if c.ID != "" {
			text = c.Title + "\n\n" + text
		}
		var msgs []store.Message
		if j.Kind != store.JobUnpair {
			msgs = append(msgs, s.inboxMessage(store.InboxReply, p, c, text))
		}
		t, e := s.resolveTarget("", "owner")
		if e != nil {
			s.log.Warn("cannot tell the owner about a failed inbox job", "job", j.ID, "reason", e.msg)
			return msgs
		}
		body := fmt.Sprintf("Job %s for %s was given up: %s", j.ID, p.Name, errMsg)
		if j.Kind == store.JobUnpair {
			body = fmt.Sprintf("%s was removed, but may still be signed in to T3 Code on a phone. Signing them out failed %d times and is still being tried: %s\n\n"+
				"By hand, in the cluster-untrusted pod: t3 auth session list, then t3 auth session revoke for each one labelled inbox:%s",
				p.Name, j.Attempt, errMsg, p.ID)
		}
		if c.ID != "" {
			body += "\n\nConversation: " + c.Title + " (" + c.ID + ")"
		}
		if c.ThreadID != "" {
			body += "\nThread ID: " + c.ThreadID
		}
		return append(msgs, store.Message{
			ID: newMessageID(), Identity: GatewayIdentity, Channel: t.channel, Recipient: t.recipient, Address: t.address, ToOwner: true,
			Subject: "Inbox job failed", Body: body, ThreadURL: threadURL, Status: store.StatusQueued, NextAttemptAt: s.now(),
			Inbox: store.InboxError, ConversationID: c.ID,
		})
	}
}

// splitTelegram cuts text into at most maxParts messages of up to limit
// UTF-16 units, at line breaks where one is near the end of a part, else at
// a space. The last part may be longer: the provider shortens it.
func splitTelegram(text string, limit, maxParts int) []string {
	var parts []string
	rest := strings.TrimSpace(text)
	for rest != "" {
		cut := utf16Prefix(rest, limit)
		if cut == len(rest) || len(parts) == maxParts-1 {
			return append(parts, rest)
		}
		half := utf16Prefix(rest, limit/2)
		if i := strings.LastIndexByte(rest[:cut+1], '\n'); i > half {
			cut = i
		} else if i := strings.LastIndexByte(rest[:cut+1], ' '); i > half {
			cut = i
		}
		if part := strings.TrimRight(rest[:cut], " \n"); part != "" {
			parts = append(parts, part)
		}
		// Keep the next line's indentation.
		rest = strings.TrimLeft(strings.TrimPrefix(rest[cut:], " "), "\n")
	}
	return parts
}

// utf16Prefix returns the length in bytes of the longest prefix of s that
// has at most limit UTF-16 units.
func utf16Prefix(s string, limit int) int {
	units := 0
	for i, r := range s {
		if units += max(utf16.RuneLen(r), 1); units > limit {
			return i
		}
	}
	return len(s)
}

// ---- shares ----

// handleInboxShare makes a link to a page, or with "app" publishes the page at
// the person's own address. Neither asks anyone (docs/inbox.md, "Sharing").
func (s *Server) handleInboxShare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Page    string `json:"page"`
		TTLDays *int   `json:"ttl_days"`
		App     string `json:"app"`
		Replace bool   `json:"replace"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	invalid := func(msg string) { writeError(w, http.StatusBadRequest, "invalid_request", msg, "") }
	days := maxUserLinkDays
	if req.TTLDays != nil {
		days = *req.TTLDays
	}
	switch {
	case days < 1 || days > maxUserLinkDays:
		invalid(fmt.Sprintf("ttl_days must be an integer from 1 to %d", maxUserLinkDays))
		return
	case req.App != "" && (req.TTLDays != nil || !validSlug(req.App) || !validSubdomain(req.App)):
		invalid("app must be usable as a host name, and an app has no ttl_days")
		return
	case req.App == "" && req.Replace:
		invalid("replace is only for an app")
		return
	case !validSlug(req.Page):
		invalid("invalid page name")
		return
	}
	if !s.sharingReady(w) {
		return
	}
	if req.App != "" && s.cfg.ShareWildcardDomain == "" {
		writeError(w, http.StatusBadRequest, "storage_unavailable", "apps are not configured on this gateway (AP_SHARE_WILDCARD_DOMAIN)", "")
		return
	}
	conv := r.PathValue("id")
	forbidden := func(msg string) { writeError(w, http.StatusForbidden, "forbidden", msg, "") }
	if !strings.HasPrefix(req.Page, conv+"-") {
		forbidden("the page name must start with the conversation id and a dash")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	// The first is stricter: an app is public without anyone's approval, so
	// only while its person is being answered.
	person, notAllowed := s.st.InboxAnswering, "an app can only be published while its person is being answered"
	if req.App == "" {
		person, notAllowed = s.st.InboxConversationPerson, "no such conversation, or its person may not use the inbox"
	}
	p, err := person(ctx, conv)
	var v store.Share
	if err == nil {
		v, err = s.createInboxShare(ctx, p, req.App, shareRequest{Page: req.Page, Days: days, Conversation: conv, Owner: s.cfg.InboxIdentity, Replace: req.Replace})
	}
	var se storageFailure
	var refused shareRefusal
	var taken slugInUse
	switch {
	case errors.As(err, &se):
		s.storageError(w, "share_put", err)
	case errors.As(err, &refused):
		writeError(w, http.StatusConflict, "conflict", refused.Error(), "")
	case errors.As(err, &taken):
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("%s shows page %q of this person; if this is a new version of that app, repeat with --replace, else choose another name",
			s.shareJSON(taken.Share).URL, taken.Page), "")
	case errors.Is(err, errPageBusy):
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("page %q is being published; try again when it is done", req.Page), "")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no page %q", req.Page), "")
	case errors.Is(err, errNotPageOwner):
		forbidden("the page belongs to another identity")
	case errors.Is(err, store.ErrNotAllowed):
		forbidden(notAllowed)
	case errors.Is(err, store.ErrLimit):
		forbidden("the daily limit of inbox links is reached")
	case err != nil:
		s.internalError(w, "create inbox share", err)
	default:
		s.log.Info("inbox share created", "share", v.ID, "conversation", conv, "app", req.App != "")
		if req.App != "" {
			s.appPublished(ctx, p, v)
		}
		writeJSON(w, http.StatusOK, s.shareJSON(v))
	}
}

// createInboxShare makes a link, or with app publishes at p's own address.
func (s *Server) createInboxShare(ctx context.Context, p store.InboxPerson, app string, req shareRequest) (store.Share, error) {
	if app != "" {
		user, err := s.inboxUser(ctx, p)
		if err != nil {
			return store.Share{}, err
		}
		v, err := s.createUserShare(ctx, store.ShareRequest{Label: user.Label, Slug: app + "." + user.Label, Page: req.Page}, req)
		return v, err
	}
	s.shareUserMu.Lock() // so that removing p either sees the link or stops it
	defer s.shareUserMu.Unlock()
	user, err := s.inboxUser(ctx, p)
	if err != nil {
		return store.Share{}, err
	}
	req.User = user.Label
	return s.createShare(ctx, req)
}

// inboxUser is the entry on the owner's list that a person publishes as: their
// Telegram one, else the Bluesky account their Telegram account belongs to.
func (s *Server) inboxUser(ctx context.Context, p store.InboxPerson) (store.ShareUser, error) {
	users, err := s.st.ShareUsers(ctx, p.TelegramID)
	if err != nil {
		return store.ShareUser{}, err
	}
	if len(users) == 0 {
		return store.ShareUser{}, store.ErrNotAllowed
	}
	return users[len(users)-1], nil // sorted: telegram: comes after bluesky:
}

// appPublished tells the person about an app nobody asked them about, with a
// way to take it down.
func (s *Server) appPublished(ctx context.Context, p store.InboxPerson, v store.Share) {
	tg := s.cfg.Providers["telegram"]
	if tg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.SendTimeout)
	defer cancel()
	if _, err := tg.Send(ctx, provider.Message{
		To:      strconv.FormatInt(p.TelegramID, 10),
		Body:    "Published: " + s.shareJSON(v).URL + "\n\nAnyone can open it. A new address can take a few minutes until browsers accept it.",
		Buttons: [][]provider.Button{{{Text: "Remove", Data: string(btnRevokeApp) + v.ID}}},
	}); err != nil {
		s.log.Warn("inbox: tell a person about their app", "person", p.ID, "err", err)
	}
}

// revokeDeniedShares removes the links made for people who were denied. The
// sweep repeats it for links that could not be removed at once.
func (s *Server) revokeDeniedShares(ctx context.Context) error {
	if s.cfg.Pages == nil {
		return nil
	}
	shares, err := s.st.InboxSharesToRevoke(ctx)
	if err != nil {
		s.log.Error("list links of denied people", "err", err)
		return err
	}
	var failed error
	for _, v := range shares {
		if err := s.removeShare(ctx, v); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.mStorageErrors.Inc("share_delete")
			s.log.Error("revoke a denied person's link", "share", v.ID, "err", err)
			failed = err
		}
	}
	return failed
}

// ---- admin ----

type inboxPersonView struct {
	ID         string `json:"id"`
	TelegramID int64  `json:"telegram_id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Queued     int    `json:"queued"`
	Running    int    `json:"running"`
	CreatedAt  string `json:"created_at"`
}

func inboxPersonJSON(p store.InboxPersonStats) inboxPersonView {
	return inboxPersonView{p.ID, p.TelegramID, p.Name, p.Status, p.Queued, p.Running, rfc3339(p.CreatedAt)}
}

func (s *Server) handleInboxPeople(w http.ResponseWriter, r *http.Request) {
	people, err := s.st.InboxPeople(r.Context())
	if err != nil {
		s.internalError(w, "list inbox people", err)
		return
	}
	paused, err := s.st.InboxPaused(r.Context())
	if err != nil {
		s.internalError(w, "read inbox state", err)
		return
	}
	views := make([]inboxPersonView, 0, len(people))
	for _, p := range people {
		views = append(views, inboxPersonJSON(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"paused": paused, "people": views})
}

// handleInboxPause serves PUT (pause) and DELETE (resume).
func (s *Server) handleInboxPause(w http.ResponseWriter, r *http.Request) {
	if err := s.setInboxPaused(r.Context(), r.Method == http.MethodPut); err != nil {
		s.internalError(w, "pause inbox", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setInboxPaused(ctx context.Context, paused bool) error {
	if err := s.st.SetInboxPaused(ctx, paused); err != nil {
		return err
	}
	s.log.Info("inbox paused or resumed", "paused", paused)
	s.inboxNotify()
	return nil
}

// SweepInbox deletes conversations past their retention.
func (s *Server) SweepInbox(ctx context.Context) {
	n, err := s.st.SweepInbox(ctx, s.now())
	if err != nil {
		if ctx.Err() == nil {
			s.mSweepErrors.Inc()
			s.log.Error("sweep: inbox", "err", err)
		}
		return
	}
	if n > 0 {
		s.log.Info("sweep: deleted old inbox conversations", "conversations", n)
	}
}
