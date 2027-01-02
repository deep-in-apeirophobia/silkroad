package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"agent-platform/gateway/internal/auth"
	"agent-platform/gateway/internal/provider"
	"agent-platform/gateway/internal/store"
)

const (
	maxBodyBytes      = 32 << 10
	maxSubjectBytes   = 256
	maxThreadURLBytes = 2048
	maxIdemKeyBytes   = 255

	// GatewayIdentity sends the gateway's own notices to the owner.
	GatewayIdentity = "gateway"

	ownerNoticeWindow = time.Hour
)

type messageRequest struct {
	Channel        string `json:"channel"`
	To             string `json:"to"`
	Subject        string `json:"subject"`
	Body           string `json:"body"`
	ThreadURL      string `json:"thread_url"`
	IdempotencyKey string `json:"idempotency_key"`
}

type messageResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type messageView struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	CreatedAt string `json:"created_at"`
}

// target is a resolved recipient.
type target struct {
	channel   string
	recipient string // "owner" or "<channel>:<address>", as stored in grants
	address   string // provider-native
	toOwner   bool
}

type httpErr struct {
	status        int
	code, msg     string
	ownerCommand  string
	ownerNotified bool
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := identityFrom(ctx)
	var req messageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	reqHash := requestHash(req)

	if req.IdempotencyKey != "" {
		if len(req.IdempotencyKey) > maxIdemKeyBytes {
			writeError(w, http.StatusBadRequest, "invalid_request", "idempotency_key is too long", "")
			return
		}
		m, err := s.st.MessageByIdempotencyKey(ctx, id.Name, req.IdempotencyKey)
		if err == nil {
			s.replay(w, m, reqHash)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, "idempotency lookup", err)
			return
		}
	}

	if e := validateMessage(req); e != nil {
		writeError(w, e.status, e.code, e.msg, "")
		return
	}
	t, e := s.resolveTarget(req.Channel, req.To)
	if e != nil {
		writeError(w, e.status, e.code, e.msg, "")
		return
	}
	if e := s.checkPermission(ctx, id, t); e != nil {
		if e.ownerCommand != "" {
			writeOwnerCommandError(w, e.status, e.code, e.msg, e.ownerCommand, e.ownerNotified)
		} else {
			writeError(w, e.status, e.code, e.msg, "")
		}
		return
	}

	now := s.now()
	m := store.Message{
		ID:             newMessageID(),
		Identity:       id.Name,
		Channel:        t.channel,
		Recipient:      t.recipient,
		Address:        t.address,
		ToOwner:        t.toOwner,
		Subject:        req.Subject,
		Body:           req.Body,
		ThreadURL:      req.ThreadURL,
		Status:         store.StatusQueued,
		NextAttemptAt:  now.Add(sendLease), // held by this request while it sends
		IdempotencyKey: req.IdempotencyKey,
		RequestHash:    reqHash,
	}
	if err := s.st.InsertMessage(ctx, m, now); err != nil {
		if errors.Is(err, store.ErrExists) { // lost a race with the same key
			if prev, err := s.st.MessageByIdempotencyKey(ctx, id.Name, req.IdempotencyKey); err == nil {
				s.replay(w, prev, reqHash)
				return
			}
		}
		s.internalError(w, "insert message", err)
		return
	}

	// Deliver now, detached from the client connection so a disconnect does
	// not abort a send halfway.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.SendTimeout)
	status, errMsg := s.attempt(sendCtx, m)
	cancel()

	var code int
	var body []byte
	if status == store.StatusFailed {
		// 422, not 5xx: the provider refused this message for good, so the
		// caller must not retry it (the CLI treats 5xx as retryable).
		code = http.StatusUnprocessableEntity
		body = deliveryFailedBody(m.ID, errMsg)
	} else {
		code = http.StatusAccepted
		body, _ = json.Marshal(messageResponse{ID: m.ID, Status: status})
	}
	if err := s.st.SetResponse(context.WithoutCancel(ctx), m.ID, code, string(body)); err != nil {
		s.log.Error("store response", "id", m.ID, "err", err)
	}
	writeRaw(w, code, body)
}

// replay answers a repeated idempotency key with the original response.
func (s *Server) replay(w http.ResponseWriter, m store.Message, reqHash string) {
	if m.RequestHash != reqHash {
		writeError(w, http.StatusConflict, "idempotency_conflict",
			"idempotency_key was already used with a different request", "")
		return
	}
	if m.ResponseCode != 0 {
		writeRaw(w, m.ResponseCode, []byte(m.ResponseBody))
		return
	}
	// No stored response: the first request is still sending, or it died
	// before answering and the background sender took over. Answer from the
	// message's current state, as the first request would have.
	if m.Status == store.StatusFailed {
		writeRaw(w, http.StatusUnprocessableEntity, deliveryFailedBody(m.ID, m.Error))
		return
	}
	writeJSON(w, http.StatusAccepted, messageResponse{ID: m.ID, Status: m.Status})
}

func deliveryFailedBody(id, errMsg string) []byte {
	return errorBody("delivery_failed", fmt.Sprintf("%s (message %s)", errMsg, id), "")
}

func requestHash(r messageRequest) string {
	b, _ := json.Marshal([]string{r.Channel, r.To, r.Subject, r.Body, r.ThreadURL})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func validateMessage(r messageRequest) *httpErr {
	bad := func(msg string) *httpErr {
		return &httpErr{status: http.StatusBadRequest, code: "invalid_request", msg: msg}
	}
	switch {
	case strings.TrimSpace(r.Body) == "":
		return bad("body is required")
	case len(r.Body) > maxBodyBytes:
		return bad(fmt.Sprintf("body exceeds %d bytes", maxBodyBytes))
	case !utf8.ValidString(r.Body) || !utf8.ValidString(r.Subject):
		return bad("body and subject must be UTF-8")
	case len(r.Subject) > maxSubjectBytes:
		return bad(fmt.Sprintf("subject exceeds %d bytes", maxSubjectBytes))
	case strings.ContainsAny(r.Subject, "\r\n"):
		return bad("subject must be one line")
	case len(r.ThreadURL) > maxThreadURLBytes:
		return bad("thread_url is too long")
	}
	if r.ThreadURL != "" {
		u, err := url.Parse(r.ThreadURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return bad("thread_url must be an http or https URL")
		}
	}
	return nil
}

// resolveTarget turns the request's channel and to into a recipient.
func (s *Server) resolveTarget(channel, to string) (target, *httpErr) {
	bad := func(code, msg string) (target, *httpErr) {
		return target{}, &httpErr{status: http.StatusBadRequest, code: code, msg: msg}
	}
	if to == "" || to == "owner" {
		if channel == "" {
			channel = s.cfg.DefaultChannel
		}
		if channel == "" {
			return bad("channel_unavailable", "no owner channel is configured on the gateway")
		}
		if _, ok := s.cfg.Providers[channel]; !ok {
			return bad("channel_unavailable", fmt.Sprintf("channel %q is not configured on the gateway", channel))
		}
		addrs := s.cfg.Owner[channel]
		if len(addrs) == 0 {
			return bad("channel_unavailable", fmt.Sprintf("the owner has no %s address configured", channel))
		}
		return target{channel: channel, recipient: "owner", address: strings.Join(addrs, ","), toOwner: true}, nil
	}

	prefix, addr, ok := strings.Cut(to, ":")
	if !ok || prefix == "" || addr == "" {
		return bad("invalid_request", `to must be "owner" or "<channel>:<address>", e.g. telegram:123456 or email:a@example.com`)
	}
	if channel == "" {
		channel = prefix
	} else if channel != prefix {
		return bad("invalid_request", fmt.Sprintf("channel %q does not match recipient %q", channel, to))
	}
	p, ok := s.cfg.Providers[channel]
	if !ok {
		return bad("channel_unavailable", fmt.Sprintf("channel %q is not configured on the gateway", channel))
	}
	addr, err := p.NormalizeAddress(addr)
	if err != nil {
		return bad("invalid_request", err.Error())
	}
	return target{
		channel:   channel,
		recipient: channel + ":" + addr,
		address:   addr,
		// Addressing the owner explicitly is still messaging the owner.
		toOwner: slices.Contains(s.cfg.Owner[channel], addr),
	}, nil
}

// checkPermission applies default-deny: anyone may message the owner, admin
// may message anyone, everyone else needs a grant for the exact recipient.
func (s *Server) checkPermission(ctx context.Context, id auth.Identity, t target) *httpErr {
	if t.toOwner || id.IsAdmin() {
		return nil
	}
	ok, err := s.st.HasGrant(ctx, store.Grant{Identity: id.Name, Channel: t.channel, Recipient: t.recipient})
	if err != nil {
		s.log.Error("grant lookup", "err", err)
		return &httpErr{status: http.StatusInternalServerError, code: "internal", msg: "internal error"}
	}
	if ok {
		return nil
	}
	s.mGrantRequired.Inc()
	cmd := grantCommand(id.Name, t.channel, t.recipient)
	notified := s.notifyOwner(ctx, id.Name, cmd,
		fmt.Sprintf("Grant requested by %s", id.Name),
		fmt.Sprintf("%s tried to send a %s message to %s and was refused: it may message only you.\n\nTo allow it, run:\n\n%s",
			id.Name, t.channel, t.recipient, cmd))
	msg := fmt.Sprintf("%s may not message %s on %s. Ask the owner to run the owner_command; ", id.Name, t.recipient, t.channel)
	if notified {
		msg += "the owner has been notified."
	} else {
		msg += "the gateway could not notify the owner, so pass the command on yourself."
	}
	return &httpErr{
		status:        http.StatusForbidden,
		code:          "grant_required",
		msg:           msg,
		ownerCommand:  cmd,
		ownerNotified: notified,
	}
}

// grantCommand is the exact `ap` command that grants access. Every part is
// restricted to plain ASCII without shell metacharacters (identity names,
// DNS-1123 ServiceAccount names, channel names, NormalizeAddress), so it is
// safe to paste into a shell. Keep it that way when adding a provider.
func grantCommand(identity, channel, recipient string) string {
	return fmt.Sprintf("ap grant add %s --channel %s --to %s", identity, channel, recipient)
}

// notifyOwner queues a message to the owner about a permission wall, at
// most once per identity and command per hour. It reports whether the owner
// has been told: now, or by an earlier notice inside the window.
func (s *Server) notifyOwner(ctx context.Context, identity, command, subject, body string) bool {
	t, e := s.resolveTarget("", "owner")
	if e != nil {
		s.log.Warn("cannot notify owner", "reason", e.msg)
		return false
	}
	now := s.now()
	m := store.Message{
		ID:            newMessageID(),
		Identity:      GatewayIdentity,
		Channel:       t.channel,
		Recipient:     t.recipient,
		Address:       t.address,
		ToOwner:       true,
		Subject:       subject,
		Body:          body,
		Status:        store.StatusQueued,
		NextAttemptAt: now,
	}
	queued, err := s.st.QueueOwnerNotice(ctx, identity, command, m, now, ownerNoticeWindow)
	if err != nil {
		s.log.Error("queue owner notice", "err", err)
		return false
	}
	if queued {
		s.mOwnerNotices.Inc()
		s.Wake()
	}
	return true
}

func (s *Server) handleGetMessage(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r.Context())
	m, err := s.st.GetMessage(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && !id.CanReadAll() && m.Identity != id.Name) {
		writeError(w, http.StatusNotFound, "not_found", "no such message", "")
		return
	}
	if err != nil {
		s.internalError(w, "get message", err)
		return
	}
	writeJSON(w, http.StatusOK, messageView{ID: m.ID, Status: m.Status, Error: m.Error, CreatedAt: rfc3339(m.CreatedAt)})
}

// Message listing for the panel: recent messages, bodies truncated.
const (
	defaultMessageList = 50
	maxMessageList     = 200
	listedBodyBytes    = 512
)

type messageListView struct {
	ID        string `json:"id"`
	Identity  string `json:"identity"`
	Channel   string `json:"channel"`
	To        string `json:"to"`
	Subject   string `json:"subject,omitempty"`
	Body      string `json:"body"`
	Truncated bool   `json:"body_truncated,omitempty"`
	ThreadURL string `json:"thread_url,omitempty"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	CreatedAt string `json:"created_at"`
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r.Context())
	limit := defaultMessageList
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxMessageList {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("limit must be from 1 to %d", maxMessageList), "")
			return
		}
		limit = n
	}
	who := id.Name
	if id.CanReadAll() {
		who = ""
	}
	msgs, err := s.st.ListMessages(r.Context(), who, limit)
	if err != nil {
		s.internalError(w, "list messages", err)
		return
	}
	views := make([]messageListView, 0, len(msgs))
	for _, m := range msgs {
		body, cut := truncateUTF8(m.Body, listedBodyBytes)
		if m.Inbox != "" && id.IsViewer() {
			// Private conversations are for the owner, not the panel.
			m.Subject, body, cut = "", "", false
		}
		views = append(views, messageListView{
			ID: m.ID, Identity: m.Identity, Channel: m.Channel, To: m.Recipient, Subject: m.Subject,
			Body: body, Truncated: cut, ThreadURL: m.ThreadURL, Status: m.Status, Error: m.Error,
			CreatedAt: rfc3339(m.CreatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": views})
}

type grantView struct {
	Identity string `json:"identity,omitempty"`
	Channel  string `json:"channel"`
	To       string `json:"to"`
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r.Context())
	grants, err := s.st.ListGrants(r.Context(), id.Name)
	if err != nil {
		s.internalError(w, "list grants", err)
		return
	}
	views := make([]grantView, 0, len(grants))
	for _, g := range grants {
		views = append(views, grantView{Channel: g.Channel, To: g.Recipient})
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": id.Name, "kind": id.Kind, "grants": views})
}

func newMessageID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "msg_" + hex.EncodeToString(b)
}

// ---- delivery ----

const (
	maxAttempts  = 6
	sendLease    = 2 * time.Minute
	firstBackoff = 30 * time.Second
	maxBackoff   = 30 * time.Minute
	pollInterval = 5 * time.Second
)

func backoff(attempts int) time.Duration {
	d := firstBackoff
	for i := 1; i < attempts && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// render builds what the provider delivers. Messages to the owner name the
// sending identity; each provider places the T3 deep link itself. On the
// owner's Telegram chat, pages the message links get Share buttons.
func (s *Server) render(m store.Message) provider.Message {
	subject, body := m.Subject, m.Body
	if m.ToOwner {
		if subject == "" {
			subject = "Message from " + m.Identity
		} else if m.Identity != GatewayIdentity {
			subject = "[" + m.Identity + "] " + subject
		}
	}
	pm := provider.Message{To: m.Address, Subject: subject, Body: body, Link: m.ThreadURL}
	if m.Inbox != "" {
		// Part of its text comes from outside, so pages it links get no
		// Share buttons.
		if m.Inbox == store.InboxRequest {
			pm.Buttons = inboxRequestButtons(m.PersonID)
		}
		return pm
	}
	if m.ToOwner && m.Channel == "telegram" && s.telegramButtons(m.Address) {
		pm.Buttons = shareButtons(s.linkedPages(subject+"\n"+body, nil), "p")
	}
	return pm
}

// attempt makes one delivery attempt and records the outcome. It returns
// the new status and error text.
func (s *Server) attempt(ctx context.Context, m store.Message) (string, string) {
	if m.Inbox != "" {
		// The person may have been denied since the message was claimed.
		ok, err := s.st.InboxSendable(ctx, m.ID)
		if err != nil {
			s.log.Error("check inbox message", "id", m.ID, "err", err)
			return store.StatusQueued, "" // due again when its lease runs out
		}
		if !ok {
			const msg = "the person was denied"
			if err := s.st.RecordAttempt(context.WithoutCancel(ctx), m.ID, store.StatusFailed, msg, "", s.now(), s.now()); err != nil {
				s.log.Error("record attempt", "id", m.ID, "err", err)
			}
			return store.StatusFailed, msg
		}
	}
	attempts := m.Attempts + 1
	status, errMsg, providerID := store.StatusSent, "", ""
	next := s.now()

	p, ok := s.cfg.Providers[m.Channel]
	if !ok {
		status, errMsg = store.StatusFailed, fmt.Sprintf("channel %q is no longer configured", m.Channel)
	} else if pid, err := p.Send(ctx, s.render(m)); err != nil {
		errMsg = err.Error()
		switch {
		case provider.IsPermanent(err):
			status = store.StatusFailed
			s.mAttempts.Inc(m.Channel, "permanent_error")
		case attempts >= maxAttempts:
			status = store.StatusFailed
			errMsg = fmt.Sprintf("gave up after %d attempts: %s", attempts, errMsg)
			s.mAttempts.Inc(m.Channel, "transient_error")
		default:
			status = store.StatusQueued
			next = next.Add(max(backoff(attempts), provider.RetryAfter(err)))
			s.mAttempts.Inc(m.Channel, "transient_error")
		}
	} else {
		providerID = pid
		s.mAttempts.Inc(m.Channel, "ok")
	}

	if status != store.StatusQueued {
		s.mMessages.Inc(m.Channel, status)
	}
	log := s.log.With("id", m.ID, "identity", m.Identity, "channel", m.Channel, "attempt", attempts, "status", status)
	if errMsg != "" {
		log.Warn("delivery attempt failed", "err", errMsg)
	} else {
		log.Info("message sent")
	}
	if err := s.st.RecordAttempt(context.WithoutCancel(ctx), m.ID, status, errMsg, providerID, next, s.now()); err != nil {
		s.log.Error("record attempt", "id", m.ID, "err", err)
	}
	return status, errMsg
}

// Wake asks the background sender to look for due messages now.
func (s *Server) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ProcessDue sends every queued message that is due and returns how many it
// attempted.
func (s *Server) ProcessDue(ctx context.Context) int {
	n := 0
	for ctx.Err() == nil {
		now := s.now()
		batch, err := s.st.ClaimDue(ctx, now, now.Add(sendLease), 20)
		if err != nil {
			s.log.Error("claim due messages", "err", err)
			return n
		}
		if len(batch) == 0 {
			return n
		}
		for _, m := range batch {
			if ctx.Err() != nil {
				// Shutting down. Claimed but unsent messages are retried
				// when their lease runs out.
				return n
			}
			// A send in progress finishes even during shutdown: aborting it
			// would record a failure for a message the provider may have
			// accepted, and it would be sent twice.
			sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.SendTimeout)
			s.attempt(sendCtx, m)
			cancel()
			n++
		}
	}
	return n
}

// RunSender retries queued messages until ctx is done.
func (s *Server) RunSender(ctx context.Context) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		s.ProcessDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}
