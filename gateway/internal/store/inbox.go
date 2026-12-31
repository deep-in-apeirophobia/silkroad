package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The Telegram inbox (docs/inbox.md): people, their conversations, the
// messages they sent, and the jobs that answer them.

var (
	// ErrLeaseLost means the caller no longer holds the job's lease.
	ErrLeaseLost = errors.New("lease lost")
	// ErrWrongKind means the call does not fit the job's kind.
	ErrWrongKind = errors.New("wrong kind of job")
	// ErrNotAllowed means the person may not use the inbox.
	ErrNotAllowed = errors.New("person not allowed")
	// ErrLimit means a daily limit was reached.
	ErrLimit = errors.New("limit reached")
)

// Person statuses.
const (
	PersonRequested = "requested"
	PersonIgnored   = "ignored"
	PersonAllowed   = "allowed"
	PersonDenied    = "denied"
)

// Kinds of outbound inbox message (Message.Inbox).
const (
	InboxReply   = "reply"   // an answer, or the notice that there is none
	InboxNotice  = "notice"  // the gateway's own words to a person
	InboxRequest = "request" // an access request, to the owner
	InboxError   = "error"   // a failed job, to the owner
)

// Job kinds and states. A job is active while leased and in retry while it
// waits for its next attempt, or for its first if it was made before the
// runner asked. Pair and unpair jobs give and end a person's access to T3 from
// their phone (docs/inbox.md, "T3 Code on a phone").
const (
	JobRoute  = "route"
	JobRun    = "run"
	JobPair   = "pair"
	JobUnpair = "unpair"

	workKinds   = `('route', 'run')`
	accessKinds = `('pair', 'unpair')`

	jobActive    = "active"
	jobRetry     = "retry"
	jobDone      = "done"
	jobFailed    = "failed"
	jobCancelled = "cancelled"
)

// Inbox limits and times, all from docs/inbox.md.
const (
	InboxLease       = 2 * time.Minute
	InboxRetryDelay  = 30 * time.Second
	InboxMaxAttempts = 3
	InboxOpenFor     = 14 * 24 * time.Hour
	InboxRetention   = 30 * 24 * time.Hour

	inboxPerHour        = 30
	inboxPerDay         = 50
	inboxMaxWaiting     = 20
	inboxNoticeEvery    = time.Hour
	inboxRequestsPerDay = 5
	inboxSharesPerDay   = 20
	inboxPairsPerDay    = 10

	// An unpair job is never given up. Its retries get rarer up to this.
	inboxMaxRetryDelay = 10 * time.Minute

	inboxMaxCandidates   = 10
	inboxMaxHistory      = 20
	inboxMaxHistoryBytes = 32 << 10
	inboxTitleRunes      = 60
)

const inboxSchema = `CREATE TABLE inbox_people (
		id           TEXT PRIMARY KEY,
		telegram_id  INTEGER NOT NULL UNIQUE,
		name         TEXT NOT NULL,
		status       TEXT NOT NULL,
		requested_at INTEGER,
		noticed_at   INTEGER NOT NULL DEFAULT 0,
		-- Telegram message id of a /new without text: the next message
		-- starts a conversation.
		new_after    INTEGER NOT NULL DEFAULT 0,
		-- The conversation that takes all their messages, or '' to sort them.
		pinned       TEXT NOT NULL DEFAULT '',
		created_at   INTEGER NOT NULL
	);
	CREATE TABLE inbox_conversations (
		id         TEXT PRIMARY KEY,
		person_id  TEXT NOT NULL,
		title      TEXT NOT NULL,
		thread_id  TEXT NOT NULL DEFAULT '',
		runner     TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		active_at  INTEGER NOT NULL
	);
	CREATE INDEX inbox_conversations_person ON inbox_conversations (person_id, active_at);
	-- conversation_id is '' until the message is routed; job_id is '' while it waits.
	CREATE TABLE inbox_messages (
		seq             INTEGER PRIMARY KEY AUTOINCREMENT,
		id              TEXT NOT NULL UNIQUE,
		person_id       TEXT NOT NULL,
		chat_id         INTEGER NOT NULL,
		telegram_id     INTEGER NOT NULL,
		conversation_id TEXT NOT NULL DEFAULT '',
		job_id          TEXT NOT NULL DEFAULT '',
		text            TEXT NOT NULL,
		sent_at         INTEGER NOT NULL,
		created_at      INTEGER NOT NULL,
		UNIQUE (chat_id, telegram_id)
	);
	CREATE INDEX inbox_messages_person ON inbox_messages (person_id, created_at);
	CREATE INDEX inbox_messages_job ON inbox_messages (job_id);
	CREATE INDEX inbox_messages_conversation ON inbox_messages (conversation_id);
	-- due_at is when an active job's lease ends, or when a retry may start.
	CREATE TABLE inbox_jobs (
		seq             INTEGER PRIMARY KEY AUTOINCREMENT,
		id              TEXT NOT NULL UNIQUE,
		kind            TEXT NOT NULL,
		person_id       TEXT NOT NULL,
		conversation_id TEXT NOT NULL DEFAULT '',
		state           TEXT NOT NULL,
		attempt         INTEGER NOT NULL,
		due_at          INTEGER NOT NULL,
		reply           TEXT NOT NULL DEFAULT '',
		message_id      TEXT NOT NULL DEFAULT '',
		error           TEXT NOT NULL DEFAULT '',
		created_at      INTEGER NOT NULL,
		finished_at     INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX inbox_jobs_state ON inbox_jobs (state, due_at);
	CREATE INDEX inbox_jobs_conversation ON inbox_jobs (conversation_id);
	-- One row per link made; it outlives the link, for the daily limit.
	CREATE TABLE inbox_share_log (created_at INTEGER NOT NULL);
	CREATE TABLE inbox_state (id INTEGER PRIMARY KEY CHECK (id = 1), paused INTEGER NOT NULL);
	INSERT INTO inbox_state (id, paused) VALUES (1, 0);

	ALTER TABLE messages ADD COLUMN inbox TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN person_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN conversation_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN after_id TEXT NOT NULL DEFAULT '';
	CREATE INDEX messages_provider ON messages (address, provider_id) WHERE provider_id <> '';
	CREATE INDEX messages_inbox ON messages (person_id) WHERE inbox <> '';
	ALTER TABLE page_shares ADD COLUMN conversation_id TEXT NOT NULL DEFAULT '';`

// inboxPairSchema: whether devices may be paired with T3 for a person.
const inboxPairSchema = `ALTER TABLE inbox_people ADD COLUMN paired INTEGER NOT NULL DEFAULT 0;`

type InboxPerson struct {
	ID         string
	TelegramID int64
	Name       string
	Status     string
	CreatedAt  time.Time
	// Pinned is the conversation that takes their messages, or "" while a
	// model sorts them. It counts only while that one is open.
	Pinned    string
	newAfter  int64
	noticedAt time.Time
	paired    bool
}

type InboxConversation struct {
	ID       string
	Title    string
	ThreadID string
	Runner   string
	ActiveAt time.Time
}

type InboxMessage struct {
	ID     string
	Text   string
	SentAt time.Time
}

type InboxJob struct {
	ID             string
	Kind           string
	PersonID       string
	ConversationID string
	Attempt        int
	LeaseExpiresAt time.Time
	state          string
	messageID      string
}

// InboxCompose builds the outbound messages for an event. It runs inside a
// transaction on the only connection, so it must not touch the store. The
// conversation is zero when there is none.
type InboxCompose func(InboxPerson, InboxConversation) []Message

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newConversationID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return "c" + strings.ToLower(base32.StdEncoding.EncodeToString(b))[:10]
}

// inboxTitle makes a title of text: one line, at most 60 characters.
func inboxTitle(text string) string {
	t := CleanLine(text, inboxTitleRunes)
	if t == "" {
		return "New conversation"
	}
	return t
}

// inTx runs f in a transaction and commits it unless f fails.
func (s *Store) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func insertMessages(ctx context.Context, tx *sql.Tx, msgs []Message, now time.Time) error {
	for _, m := range msgs {
		if err := insertMessage(ctx, tx, m, now); err != nil {
			return err
		}
	}
	return nil
}

// ---- people ----

const personCols = `id, telegram_id, name, status, created_at, new_after, noticed_at, pinned, paired`

func scanPerson(row rowScanner) (InboxPerson, error) {
	var p InboxPerson
	var created, noticed int64
	err := row.Scan(&p.ID, &p.TelegramID, &p.Name, &p.Status, &created, &p.newAfter, &noticed, &p.Pinned, &p.paired)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.CreatedAt, p.noticedAt = fromMS(created), fromMS(noticed)
	return p, err
}

func personByID(ctx context.Context, q queryer, id string) (InboxPerson, error) {
	return scanPerson(q.QueryRowContext(ctx, `SELECT `+personCols+` FROM inbox_people WHERE id = ?`, id))
}

func personByTelegram(ctx context.Context, q queryer, id int64) (InboxPerson, error) {
	return scanPerson(q.QueryRowContext(ctx, `SELECT `+personCols+` FROM inbox_people WHERE telegram_id = ?`, id))
}

func (s *Store) InboxPersonByTelegram(ctx context.Context, id int64) (InboxPerson, error) {
	return personByTelegram(ctx, s.db, id)
}

// InboxPersonStats is a person with the work they have in the inbox.
type InboxPersonStats struct {
	InboxPerson
	Queued  int // messages waiting
	Running int // jobs leased or waiting for a retry
}

func (s *Store) InboxPeople(ctx context.Context) ([]InboxPersonStats, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+personCols+`,
		(SELECT count(*) FROM inbox_messages m WHERE m.person_id = p.id AND m.job_id = ''),
		(SELECT count(*) FROM inbox_jobs j WHERE j.person_id = p.id AND j.state IN ('active', 'retry'))
		FROM inbox_people p ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxPersonStats
	for rows.Next() {
		var v InboxPersonStats
		if v.InboxPerson, err = scanPerson(withExtra{rows, []any{&v.Queued, &v.Running}}); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// withExtra scans extra trailing columns into its own targets.
type withExtra struct {
	rowScanner
	extra []any
}

func (w withExtra) Scan(dst ...any) error { return w.rowScanner.Scan(append(dst, w.extra...)...) }

// RequestInboxAccess records an unknown person's request and queues the
// messages about it. It reports false, and records nothing, when the person
// is known already or the daily limit is reached.
func (s *Store) RequestInboxAccess(ctx context.Context, telegramID int64, name string, now time.Time, compose InboxCompose) (bool, error) {
	done := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM inbox_people WHERE requested_at > ?`,
			ms(now.Add(-24*time.Hour))).Scan(&n); err != nil || n >= inboxRequestsPerDay {
			return err
		}
		p := InboxPerson{ID: "p_" + randomHex(8), TelegramID: telegramID, Name: name, Status: PersonRequested, CreatedAt: now}
		r, err := tx.ExecContext(ctx, `INSERT INTO inbox_people (id, telegram_id, name, status, requested_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (telegram_id) DO NOTHING`, p.ID, telegramID, name, p.Status, ms(now), ms(now))
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil
		}
		done = true
		return insertMessages(ctx, tx, compose(p, InboxConversation{}), now)
	})
	return done && err == nil, err
}

// ensureShareUser puts a Telegram account on the owner's list of people
// (share_users) unless one of them has it already. Everyone allowed in the
// inbox is on that list, and everyone on it with a Telegram account is allowed.
func ensureShareUser(ctx context.Context, tx *sql.Tx, telegramID int64, now time.Time) error {
	label := strconv.FormatInt(telegramID, 10)
	_, err := tx.ExecContext(ctx, `INSERT INTO share_users (`+shareUserCols+`) SELECT ?1, 'telegram:' || ?1, ?2, ?3
		WHERE NOT EXISTS (SELECT 1 FROM share_users WHERE telegram_id = ?2)`, label, telegramID, ms(now))
	return err
}

// AllowInboxPerson allows a person under name, or renames one who is allowed
// already; an empty name keeps the one they have. It reports whether they were
// newly allowed; only then are the composed messages queued.
func (s *Store) AllowInboxPerson(ctx context.Context, telegramID int64, name string, now time.Time, compose InboxCompose) (InboxPerson, bool, error) {
	var p InboxPerson
	added := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := personByTelegram(ctx, tx, telegramID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		added = old.Status != PersonAllowed
		if name == "" {
			name = old.Name
		}
		if name == "" {
			name = "User " + strconv.FormatInt(telegramID, 10)
		}
		if err := ensureShareUser(ctx, tx, telegramID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_people (id, telegram_id, name, status, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (telegram_id) DO UPDATE SET name = excluded.name, status = excluded.status`,
			"p_"+randomHex(8), telegramID, name, PersonAllowed, ms(now)); err != nil {
			return err
		}
		if p, err = personByTelegram(ctx, tx, telegramID); err != nil || !added {
			return err
		}
		return insertMessages(ctx, tx, compose(p, InboxConversation{}), now)
	})
	return p, added && err == nil, err
}

// DecideInboxRequest answers an access request. A person who was allowed or
// denied since keeps that status, so an old button changes nothing; the
// returned person says which.
func (s *Store) DecideInboxRequest(ctx context.Context, personID string, allow bool, now time.Time, compose InboxCompose) (InboxPerson, error) {
	var p InboxPerson
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if p, err = personByID(ctx, tx, personID); err != nil {
			return err
		}
		if p.Status != PersonRequested && p.Status != PersonIgnored {
			return nil
		}
		p.Status = PersonIgnored
		if allow {
			p.Status = PersonAllowed
			if err := ensureShareUser(ctx, tx, p.TelegramID, now); err != nil {
				return err
			}
			if err := insertMessages(ctx, tx, compose(p, InboxConversation{}), now); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_people SET status = ? WHERE id = ?`, p.Status, p.ID)
		return err
	})
	return p, err
}

// DenyInboxPerson takes away a person's access: waiting messages go, open
// jobs lose their lease and nothing queued for them is sent. If they ever asked
// for a pairing code, an unpair job signs their devices out. Their links are
// the caller's to revoke (InboxSharesToRevoke). It returns how many jobs of
// each kind were cancelled.
func (s *Store) DenyInboxPerson(ctx context.Context, telegramID int64, now time.Time) (map[string]int, error) {
	cancelled := map[string]int{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := personByTelegram(ctx, tx, telegramID)
		if err != nil {
			return err
		}
		for _, kind := range []string{JobRoute, JobRun, JobPair} {
			r, err := tx.ExecContext(ctx, `UPDATE inbox_jobs SET state = ?, finished_at = ?
				WHERE person_id = ? AND kind = ? AND state IN ('active', 'retry')`, jobCancelled, ms(now), p.ID, kind)
			if err != nil {
				return err
			}
			n, _ := r.RowsAffected()
			cancelled[kind] = int(n)
		}
		for _, q := range []string{
			`UPDATE inbox_people SET status = 'denied', new_after = 0, pinned = '' WHERE id = ?`,
			`DELETE FROM inbox_messages WHERE job_id = '' AND person_id = ?`,
			`UPDATE messages SET status = 'failed', error = 'the person was denied', body = ''
			 WHERE inbox <> '' AND status = 'queued' AND person_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, p.ID); err != nil {
				return err
			}
		}
		if !p.paired {
			return nil
		}
		if open, err := openAccessJobs(ctx, tx, p.ID); err != nil || open > 0 {
			return err // an earlier removal's
		}
		return newAccessJob(ctx, tx, JobUnpair, p.ID, now)
	})
	return cancelled, err
}

// openAccessJobs counts a person's unfinished pair and unpair jobs.
func openAccessJobs(ctx context.Context, q queryer, personID string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM inbox_jobs
		WHERE person_id = ? AND kind IN `+accessKinds+` AND state IN ('active', 'retry')`, personID).Scan(&n)
	return n, err
}

func newAccessJob(ctx context.Context, tx *sql.Tx, kind, personID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO inbox_jobs (id, kind, person_id, state, attempt, due_at, created_at)
		VALUES (?, ?, ?, ?, 0, ?, ?)`, "job_"+randomHex(8), kind, personID, jobRetry, ms(now), ms(now))
	return err
}

// RequestInboxPairing makes a job that gets the person a pairing code. It
// returns InboxAccepted, InboxDuplicate while an earlier code or a removal is
// still being worked on, or InboxLimited.
func (s *Store) RequestInboxPairing(ctx context.Context, personID string, now time.Time) (string, error) {
	result := InboxAccepted
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := personByID(ctx, tx, personID)
		if err != nil {
			return err
		}
		if p.Status != PersonAllowed {
			return ErrNotAllowed
		}
		if open, err := openAccessJobs(ctx, tx, p.ID); err != nil || open > 0 {
			result = InboxDuplicate
			return err
		}
		var today int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM inbox_jobs WHERE person_id = ? AND kind = ? AND created_at > ?`,
			p.ID, JobPair, ms(now.Add(-24*time.Hour))).Scan(&today); err != nil {
			return err
		}
		if today >= inboxPairsPerDay {
			result = InboxLimited
			return nil
		}
		// Before there is a code, so that no removal can miss it.
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_people SET paired = 1 WHERE id = ?`, p.ID); err != nil {
			return err
		}
		return newAccessJob(ctx, tx, JobPair, p.ID, now)
	})
	return result, err
}

// InboxSendable reports whether an outbound inbox message may still go out:
// it is queued and its person was not denied since.
func (s *Store) InboxSendable(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT m.status = 'queued' AND COALESCE(p.status, '') <> 'denied'
		FROM messages m LEFT JOIN inbox_people p ON p.id = m.person_id WHERE m.id = ?`, id).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// ---- pause ----

func inboxPaused(ctx context.Context, q queryer) (bool, error) {
	var v bool
	err := q.QueryRowContext(ctx, `SELECT paused FROM inbox_state WHERE id = 1`).Scan(&v)
	return v, err
}

func (s *Store) InboxPaused(ctx context.Context) (bool, error) { return inboxPaused(ctx, s.db) }

func (s *Store) SetInboxPaused(ctx context.Context, paused bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inbox_state SET paused = ? WHERE id = 1`, paused)
	return err
}

// ---- incoming ----

// InboxIncoming is a text message from a person.
type InboxIncoming struct {
	PersonID  string
	ChatID    int64
	MessageID int64 // Telegram's
	ReplyTo   int64 // the Telegram message it answers, or 0
	New       bool  // sent with /new
	Text      string
	SentAt    time.Time
}

// Results of ReceiveInboxMessage.
const (
	InboxAccepted  = "accepted"
	InboxDuplicate = "duplicate"
	InboxLimited   = "limited"
)

// ReceiveInboxMessage stores a message and, when that takes no judgement,
// its conversation. Over a limit nothing is stored and overLimit's messages
// are queued, at most once an hour. It returns ErrNotAllowed if the person
// lost access.
func (s *Store) ReceiveInboxMessage(ctx context.Context, in InboxIncoming, now time.Time, overLimit InboxCompose) (string, error) {
	result := InboxAccepted
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := personByID(ctx, tx, in.PersonID)
		if err != nil {
			return err
		}
		if p.Status != PersonAllowed {
			return ErrNotAllowed
		}
		var seen, hour, day, waiting int
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM inbox_messages WHERE chat_id = ? AND telegram_id = ?),
			(SELECT count(*) FROM inbox_messages WHERE person_id = ? AND created_at > ?),
			(SELECT count(*) FROM inbox_messages WHERE person_id = ? AND created_at > ?),
			(SELECT count(*) FROM inbox_messages WHERE person_id = ? AND job_id = '')`,
			in.ChatID, in.MessageID, p.ID, ms(now.Add(-time.Hour)), p.ID, ms(now.Add(-24*time.Hour)), p.ID,
		).Scan(&seen, &hour, &day, &waiting); err != nil {
			return err
		}
		if seen > 0 {
			result = InboxDuplicate
			return nil
		}
		if hour >= inboxPerHour || day >= inboxPerDay || waiting >= inboxMaxWaiting {
			result = InboxLimited
			if now.Sub(p.noticedAt) < inboxNoticeEvery {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE inbox_people SET noticed_at = ? WHERE id = ?`, ms(now), p.ID); err != nil {
				return err
			}
			return insertMessages(ctx, tx, overLimit(p, InboxConversation{}), now)
		}
		conv, err := routeWithoutModel(ctx, tx, p, in, now)
		if err != nil {
			return err
		}
		if conv != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET active_at = ? WHERE id = ?`, ms(now), conv); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_people SET new_after = 0 WHERE id = ?`, p.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO inbox_messages
			(id, person_id, chat_id, telegram_id, conversation_id, text, sent_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"in_"+randomHex(8), p.ID, in.ChatID, in.MessageID, conv, in.Text, ms(in.SentAt), ms(now))
		return err
	})
	return result, err
}

// routeWithoutModel picks the conversation when docs/inbox.md says the
// gateway decides, and returns "" when a route job must.
func routeWithoutModel(ctx context.Context, tx *sql.Tx, p InboxPerson, in InboxIncoming, now time.Time) (string, error) {
	// One they asked for keeps their messages until they choose otherwise.
	pinnedNew := func() (string, error) {
		id, err := newConversation(ctx, tx, p.ID, in.Text, now)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE inbox_people SET pinned = ? WHERE id = ?`, id, p.ID)
		}
		return id, err
	}
	if in.New {
		return pinnedNew()
	}
	if in.ReplyTo != 0 {
		// Both the bot's message and the conversation must be this person's.
		var id string
		err := tx.QueryRowContext(ctx, `SELECT c.id FROM inbox_conversations c WHERE c.person_id = ? AND c.id IN (
			SELECT conversation_id FROM messages WHERE channel = 'telegram' AND address = ? AND provider_id = ?
				AND provider_id <> '' AND conversation_id <> ''
			UNION SELECT conversation_id FROM inbox_messages WHERE chat_id = ? AND telegram_id = ?) LIMIT 1`,
			p.ID, strconv.FormatInt(in.ChatID, 10), strconv.FormatInt(in.ReplyTo, 10), in.ChatID, in.ReplyTo).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	if p.newAfter != 0 && in.MessageID > p.newAfter {
		return pinnedNew()
	}
	if p.Pinned != "" {
		c, err := conversationOf(ctx, tx, p.Pinned, p.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
		if err == nil && c.ActiveAt.After(now.Add(-InboxOpenFor)) {
			return c.ID, nil
		}
		// Closed, or deleted by the sweep.
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_people SET pinned = '' WHERE id = ?`, p.ID); err != nil {
			return "", err
		}
	}
	if open, err := openConversations(ctx, tx, p.ID, now, 1); err != nil || len(open) > 0 {
		return "", err
	}
	return newConversation(ctx, tx, p.ID, in.Text, now)
}

func newConversation(ctx context.Context, tx *sql.Tx, personID, title string, now time.Time) (string, error) {
	id := newConversationID()
	_, err := tx.ExecContext(ctx, `INSERT INTO inbox_conversations (id, person_id, title, created_at, active_at) VALUES (?, ?, ?, ?, ?)`,
		id, personID, inboxTitle(title), ms(now), ms(now))
	return id, err
}

// StartNewConversation makes the person's next message start a
// conversation. A redelivered /new that later messages already followed
// changes nothing.
func (s *Store) StartNewConversation(ctx context.Context, personID string, chatID, messageID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inbox_people SET new_after = ? WHERE id = ? AND NOT EXISTS
		(SELECT 1 FROM inbox_messages WHERE chat_id = ? AND telegram_id > ?)`, messageID, personID, chatID, messageID)
	return err
}

// StartNewConversationNow is StartNewConversation for a button, whose message
// may be older than what the person has written since.
func (s *Store) StartNewConversationNow(ctx context.Context, personID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inbox_people SET new_after =
		max(1, COALESCE((SELECT max(telegram_id) FROM inbox_messages WHERE person_id = ?1), 0)) WHERE id = ?1`, personID)
	return err
}

// PinInboxConversation sends the person's messages to one of their
// conversations from now on, or with "" lets a model sort them again.
// It opens the conversation again if that had closed. ErrNotFound if it is not
// theirs.
func (s *Store) PinInboxConversation(ctx context.Context, personID, id string, now time.Time) (InboxConversation, error) {
	var c InboxConversation
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if c, err = conversationOf(ctx, tx, id, personID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET active_at = ? WHERE id = ?`, ms(now), id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_people SET pinned = ?, new_after = 0 WHERE id = ?`, id, personID)
		return err
	})
	return c, err
}

// RenameInboxConversation renames the pinned conversation, or else the one
// used last, and returns it with its old title. ErrNotFound if there is none.
func (s *Store) RenameInboxConversation(ctx context.Context, personID, title string, now time.Time) (InboxConversation, error) {
	var c InboxConversation
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := personByID(ctx, tx, personID)
		if err != nil {
			return err
		}
		if c, err = conversationOf(ctx, tx, p.Pinned, p.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if c.ID == "" || !c.ActiveAt.After(now.Add(-InboxOpenFor)) {
			open, err := openConversations(ctx, tx, p.ID, now, 1)
			if err != nil {
				return err
			}
			if len(open) == 0 {
				return ErrNotFound
			}
			c = open[0]
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_conversations SET title = ? WHERE id = ?`, inboxTitle(title), c.ID)
		return err
	})
	return c, err
}

// InboxLoad counts the person's waiting messages and everyone's running jobs.
func (s *Store) InboxLoad(ctx context.Context, personID string) (waiting, running int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM inbox_messages WHERE person_id = ? AND job_id = ''),
		(SELECT count(*) FROM inbox_jobs WHERE state = 'active' AND kind IN `+workKinds+`)`, personID).Scan(&waiting, &running)
	return waiting, running, err
}

const convCols = `c.id, c.title, c.thread_id, c.runner, c.active_at`

func scanConversation(row rowScanner) (InboxConversation, error) {
	var c InboxConversation
	var active int64
	err := row.Scan(&c.ID, &c.Title, &c.ThreadID, &c.Runner, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	c.ActiveAt = fromMS(active)
	return c, err
}

// conversationOf returns the person's conversation id, or a zero one for "".
func conversationOf(ctx context.Context, q queryer, id, personID string) (InboxConversation, error) {
	if id == "" {
		return InboxConversation{}, nil
	}
	return scanConversation(q.QueryRowContext(ctx,
		`SELECT `+convCols+` FROM inbox_conversations c WHERE c.id = ? AND c.person_id = ?`, id, personID))
}

// OpenInboxConversations lists a person's open conversations, latest first.
func (s *Store) OpenInboxConversations(ctx context.Context, personID string, now time.Time, limit int) ([]InboxConversation, error) {
	return openConversations(ctx, s.db, personID, now, limit)
}

func openConversations(ctx context.Context, q queryer, personID string, now time.Time, limit int) ([]InboxConversation, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+convCols+` FROM inbox_conversations c
		WHERE c.person_id = ? AND c.active_at > ? ORDER BY c.active_at DESC, c.id LIMIT ?`, personID, ms(now.Add(-InboxOpenFor)), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxConversation
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---- jobs ----

// InboxCandidate is a conversation a message might belong to.
type InboxCandidate struct {
	InboxConversation
	LastMessage string
	LastReply   string
}

// InboxEntry is one line of a conversation's transcript.
type InboxEntry struct {
	Role string // user or assistant
	Text string
	At   time.Time
}

// InboxClaim is a leased job with what the runner needs for it.
type InboxClaim struct {
	Job          InboxJob
	Person       InboxPerson
	Messages     []InboxMessage // one for a route job
	Conversation InboxConversation
	// History is what a run job's conversation held before it, never nil. The
	// runner needs it when it has to start another thread.
	History    []InboxEntry
	Candidates []InboxCandidate
	// Reclaimed is set when an earlier attempt's lease ran out.
	Reclaimed bool
}

const jobCols = `j.id, j.kind, j.person_id, j.conversation_id, j.attempt, j.due_at, j.state, j.message_id`

func scanJob(row rowScanner) (InboxJob, error) {
	var j InboxJob
	var due int64
	err := row.Scan(&j.ID, &j.Kind, &j.PersonID, &j.ConversationID, &j.Attempt, &due, &j.state, &j.messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	j.LeaseExpiresAt = fromMS(due)
	return j, err
}

// ClaimInboxJob leases the next job to runner, or returns nil when there is
// none. Jobs whose last attempt's lease ran out are given up on the way:
// they are returned, and gaveUp's messages about them queued.
func (s *Store) ClaimInboxJob(ctx context.Context, runner string, now time.Time, gaveUp func(InboxJob) InboxCompose) (*InboxClaim, []InboxJob, error) {
	var claim *InboxClaim
	var dead []InboxJob
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if paused, err := inboxPaused(ctx, tx); err != nil || paused {
			return err
		}
		var err error
		if claim, dead, err = claimOpenJob(ctx, tx, workKinds, now, gaveUp); err != nil {
			return err
		}
		if claim != nil {
			return fillClaim(ctx, tx, claim, runner, now)
		}
		j, err := newJob(ctx, tx, now)
		if err != nil || j.ID == "" {
			return err
		}
		claim = &InboxClaim{Job: j}
		return fillClaim(ctx, tx, claim, runner, now)
	})
	if err != nil {
		return nil, nil, err
	}
	return claim, dead, nil
}

// ClaimInboxAccess is ClaimInboxJob for pair and unpair jobs. The runner asks
// for them apart from the rest, so that neither waits for an agent's turn, and
// pausing the inbox does not stop a removal.
func (s *Store) ClaimInboxAccess(ctx context.Context, now time.Time, gaveUp func(InboxJob) InboxCompose) (*InboxClaim, []InboxJob, error) {
	var claim *InboxClaim
	var dead []InboxJob
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if claim, dead, err = claimOpenJob(ctx, tx, accessKinds, now, gaveUp); err != nil || claim == nil {
			return err
		}
		claim.Person, err = personByID(ctx, tx, claim.Job.PersonID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return claim, dead, nil
}

// claimOpenJob leases the next job of these kinds that is due again, or returns
// nil. It gives up those whose last attempt's lease ran out.
func claimOpenJob(ctx context.Context, tx *sql.Tx, kinds string, now time.Time, gaveUp func(InboxJob) InboxCompose) (*InboxClaim, []InboxJob, error) {
	var dead []InboxJob
	for {
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM inbox_jobs j
			WHERE j.kind IN `+kinds+` AND j.state IN ('active', 'retry') AND j.due_at <= ? ORDER BY j.due_at, j.seq LIMIT 1`, ms(now)))
		if errors.Is(err, ErrNotFound) {
			return nil, dead, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if j.state == jobActive && j.Attempt >= InboxMaxAttempts && j.Kind != JobUnpair {
			if err := giveUpJob(ctx, tx, j, "the runner's lease ran out", now, gaveUp(j)); err != nil {
				return nil, nil, err
			}
			dead = append(dead, j)
			continue
		}
		if j.state == jobActive && j.Attempt == InboxMaxAttempts { // unpair
			if err := tellAboutJob(ctx, tx, j, now, gaveUp(j)); err != nil {
				return nil, nil, err
			}
		}
		claim := &InboxClaim{Reclaimed: j.state == jobActive}
		j.Attempt++
		j.LeaseExpiresAt = now.Add(InboxLease)
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_jobs SET state = ?, attempt = ?, due_at = ? WHERE id = ?`,
			jobActive, j.Attempt, ms(j.LeaseExpiresAt), j.ID); err != nil {
			return nil, nil, err
		}
		claim.Job = j
		return claim, dead, nil
	}
}

// newJob makes a job for the message that has waited longest among those
// whose conversation (or, unrouted, whose person) has no job of that kind.
// It returns a zero job when there is none.
func newJob(ctx context.Context, tx *sql.Tx, now time.Time) (InboxJob, error) {
	var id, person, conv string
	err := tx.QueryRowContext(ctx, `SELECT m.id, m.person_id, m.conversation_id FROM inbox_messages m
		WHERE m.job_id = '' AND NOT EXISTS (SELECT 1 FROM inbox_jobs j WHERE j.state IN ('active', 'retry') AND
			CASE WHEN m.conversation_id = '' THEN j.kind = 'route' AND j.person_id = m.person_id
			ELSE j.kind = 'run' AND j.conversation_id = m.conversation_id END)
		ORDER BY m.seq LIMIT 1`).Scan(&id, &person, &conv)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxJob{}, nil
	}
	if err != nil {
		return InboxJob{}, err
	}
	j := InboxJob{ID: "job_" + randomHex(8), Kind: JobRun, PersonID: person, ConversationID: conv,
		Attempt: 1, LeaseExpiresAt: now.Add(InboxLease)}
	take, arg := `UPDATE inbox_messages SET job_id = ? WHERE job_id = '' AND conversation_id = ?`, conv
	if conv == "" {
		j.Kind = JobRoute
		take, arg = `UPDATE inbox_messages SET job_id = ? WHERE id = ?`, id
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_jobs (id, kind, person_id, conversation_id, state, attempt, due_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, j.ID, j.Kind, person, conv, jobActive, j.Attempt, ms(j.LeaseExpiresAt), ms(now)); err != nil {
		return j, err
	}
	_, err = tx.ExecContext(ctx, take, j.ID, arg)
	return j, err
}

func fillClaim(ctx context.Context, tx *sql.Tx, c *InboxClaim, runner string, now time.Time) error {
	var err error
	if c.Person, err = personByID(ctx, tx, c.Job.PersonID); err != nil {
		return err
	}
	if c.Messages, err = jobMessages(ctx, tx, c.Job.ID); err != nil {
		return err
	}
	if c.Job.Kind == JobRoute {
		convs, err := openConversations(ctx, tx, c.Person.ID, now, inboxMaxCandidates)
		if err != nil {
			return err
		}
		c.Candidates = []InboxCandidate{}
		for _, conv := range convs {
			cand := InboxCandidate{InboxConversation: conv}
			if err := tx.QueryRowContext(ctx, `SELECT
				COALESCE((SELECT text FROM inbox_messages WHERE conversation_id = ? ORDER BY seq DESC LIMIT 1), ''),
				COALESCE((SELECT reply FROM inbox_jobs WHERE conversation_id = ? AND state = 'done' ORDER BY seq DESC LIMIT 1), '')`,
				conv.ID, conv.ID).Scan(&cand.LastMessage, &cand.LastReply); err != nil {
				return err
			}
			c.Candidates = append(c.Candidates, cand)
		}
		return nil
	}
	if c.Conversation, err = conversationOf(ctx, tx, c.Job.ConversationID, c.Person.ID); err != nil {
		return err
	}
	if c.Conversation.Runner != runner {
		c.Conversation.ThreadID = "" // its T3 database is gone
	}
	c.History, err = jobHistory(ctx, tx, c.Job)
	return err
}

func jobMessages(ctx context.Context, tx *sql.Tx, jobID string) ([]InboxMessage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, text, sent_at FROM inbox_messages WHERE job_id = ? ORDER BY seq`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxMessage
	for rows.Next() {
		var m InboxMessage
		var sent int64
		if err := rows.Scan(&m.ID, &m.Text, &sent); err != nil {
			return nil, err
		}
		m.SentAt = fromMS(sent)
		out = append(out, m)
	}
	return out, rows.Err()
}

// jobHistory is the conversation before job j, oldest first: what each
// earlier job was asked, then what it answered.
func jobHistory(ctx context.Context, tx *sql.Tx, j InboxJob) ([]InboxEntry, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT j.seq AS job, 0 AS part, m.seq AS msg, m.text, m.sent_at FROM inbox_messages m JOIN inbox_jobs j ON j.id = m.job_id
			WHERE m.conversation_id = ?1 AND j.id <> ?2
		UNION ALL
		SELECT j.seq, 1, 0, j.reply, j.finished_at FROM inbox_jobs j
			WHERE j.conversation_id = ?1 AND j.id <> ?2 AND j.state = 'done'
		ORDER BY job DESC, part DESC, msg DESC LIMIT ?3`, j.ConversationID, j.ID, inboxMaxHistory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InboxEntry{}
	size := 0
	for rows.Next() {
		var seq, part, msg, at int64
		e := InboxEntry{Role: "user"}
		if err := rows.Scan(&seq, &part, &msg, &e.Text, &at); err != nil {
			return nil, err
		}
		if size += len(e.Text); size > inboxMaxHistoryBytes {
			break
		}
		if part == 1 {
			e.Role = "assistant"
		}
		e.At = fromMS(at)
		out = append(out, e)
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// heldJob returns the job if the caller still holds attempt's lease. A lease
// past its time counts until someone else claims the job.
func heldJob(ctx context.Context, tx *sql.Tx, id, kind string, attempt int) (InboxJob, InboxPerson, error) {
	j, p, err := findJob(ctx, tx, id, kind)
	if err == nil && ((p.Status != PersonAllowed && j.Kind != JobUnpair) || j.state != jobActive || j.Attempt != attempt) {
		err = ErrLeaseLost
	}
	return j, p, err
}

func findJob(ctx context.Context, tx *sql.Tx, id, kind string) (InboxJob, InboxPerson, error) {
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM inbox_jobs j WHERE j.id = ?`, id))
	if err != nil {
		return j, InboxPerson{}, err
	}
	if kind != "" && j.Kind != kind {
		return j, InboxPerson{}, ErrWrongKind
	}
	p, err := personByID(ctx, tx, j.PersonID)
	return j, p, err
}

func finishJob(ctx context.Context, tx *sql.Tx, id, state, errMsg string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE inbox_jobs SET state = ?, error = ?, finished_at = ? WHERE id = ?`, state, errMsg, ms(now), id)
	return err
}

func giveUpJob(ctx context.Context, tx *sql.Tx, j InboxJob, errMsg string, now time.Time, compose InboxCompose) error {
	if err := finishJob(ctx, tx, j.ID, jobFailed, errMsg, now); err != nil {
		return err
	}
	return tellAboutJob(ctx, tx, j, now, compose)
}

// tellAboutJob queues compose's messages about a job.
func tellAboutJob(ctx context.Context, tx *sql.Tx, j InboxJob, now time.Time, compose InboxCompose) error {
	p, err := personByID(ctx, tx, j.PersonID)
	if err != nil {
		return err
	}
	c, err := conversationOf(ctx, tx, j.ConversationID, p.ID)
	if err != nil {
		return err
	}
	return insertMessages(ctx, tx, compose(p, c), now)
}

// HeartbeatInboxJob extends the lease and returns its end and the person.
func (s *Store) HeartbeatInboxJob(ctx context.Context, id string, attempt int, now time.Time) (time.Time, InboxPerson, error) {
	until := now.Add(InboxLease)
	var p InboxPerson
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if _, p, err = heldJob(ctx, tx, id, "", attempt); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_jobs SET due_at = ? WHERE id = ?`, ms(until), id)
		return err
	})
	return until, p, err
}

// RouteInboxJob finishes a route job: its message goes to conversation
// conv, which must be the same person's (else ErrNotFound), or to a new one
// titled title when conv is empty.
func (s *Store) RouteInboxJob(ctx context.Context, id string, attempt int, conv, title string, now time.Time) (InboxConversation, error) {
	var c InboxConversation
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		j, p, err := heldJob(ctx, tx, id, JobRoute, attempt)
		if err != nil {
			return err
		}
		if conv == "" {
			if conv, err = newConversation(ctx, tx, p.ID, title, now); err != nil {
				return err
			}
		}
		if c, err = conversationOf(ctx, tx, conv, p.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET active_at = ? WHERE id = ?`, ms(now), c.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_messages SET conversation_id = ?, job_id = '' WHERE job_id = ?`, c.ID, j.ID); err != nil {
			return err
		}
		return finishJob(ctx, tx, j.ID, jobDone, "", now)
	})
	return c, err
}

// SetInboxThread records the T3 thread of a run job's conversation.
func (s *Store) SetInboxThread(ctx context.Context, id string, attempt int, thread, runner string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		j, _, err := heldJob(ctx, tx, id, JobRun, attempt)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_conversations SET thread_id = ?, runner = ? WHERE id = ?`, thread, runner, j.ConversationID)
		return err
	})
}

// CompleteInboxJob finishes a run job and queues compose's messages, at
// least one. It returns the first message's id. Repeated for the same
// attempt it returns that id again, with repeated set, and queues nothing.
func (s *Store) CompleteInboxJob(ctx context.Context, id string, attempt int, reply string, now time.Time, compose InboxCompose) (msgID string, repeated bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		j, p, err := findJob(ctx, tx, id, JobRun)
		if err != nil {
			return err
		}
		if p.Status == PersonAllowed && j.state == jobDone && j.Attempt == attempt {
			msgID, repeated = j.messageID, true
			return nil
		}
		if j, p, err = heldJob(ctx, tx, id, JobRun, attempt); err != nil {
			return err
		}
		c, err := conversationOf(ctx, tx, j.ConversationID, p.ID)
		if err != nil {
			return err
		}
		msgs := compose(p, c)
		msgID = msgs[0].ID
		if err := insertMessages(ctx, tx, msgs, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET active_at = ? WHERE id = ?`, ms(now), c.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_jobs SET reply = ?, message_id = ? WHERE id = ?`, reply, msgID, j.ID); err != nil {
			return err
		}
		return finishJob(ctx, tx, j.ID, jobDone, "", now)
	})
	return msgID, repeated, err
}

// FinishInboxAccess finishes a pair or unpair job and returns whose it was.
func (s *Store) FinishInboxAccess(ctx context.Context, id, kind string, attempt int, now time.Time) (InboxPerson, error) {
	var p InboxPerson
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if _, p, err = heldJob(ctx, tx, id, kind, attempt); err != nil {
			return err
		}
		if kind == JobUnpair {
			if _, err := tx.ExecContext(ctx, `UPDATE inbox_people SET paired = 0 WHERE id = ?`, p.ID); err != nil {
				return err
			}
		}
		return finishJob(ctx, tx, id, jobDone, "", now)
	})
	return p, err
}

// FailInboxJob ends an attempt: the job is retried later, or after the last
// attempt given up, which queues compose's messages. It reports whether it
// was given up. An unpair job goes on being retried after those messages.
func (s *Store) FailInboxJob(ctx context.Context, id string, attempt int, errMsg string, now time.Time, compose func(InboxJob) InboxCompose) (kind string, gaveUp bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		j, _, err := heldJob(ctx, tx, id, "", attempt)
		if err != nil {
			return err
		}
		kind = j.Kind
		delay := InboxRetryDelay
		switch {
		case kind == JobUnpair:
			delay = min(time.Duration(attempt)*InboxRetryDelay, inboxMaxRetryDelay)
			if attempt == InboxMaxAttempts {
				if err := tellAboutJob(ctx, tx, j, now, compose(j)); err != nil {
					return err
				}
			}
		case attempt >= InboxMaxAttempts:
			gaveUp = true
			return giveUpJob(ctx, tx, j, errMsg, now, compose(j))
		}
		_, err = tx.ExecContext(ctx, `UPDATE inbox_jobs SET state = ?, error = ?, due_at = ? WHERE id = ?`,
			jobRetry, errMsg, ms(now.Add(delay)), id)
		return err
	})
	return kind, gaveUp, err
}

// CountInboxQueued counts messages no job has taken yet.
func (s *Store) CountInboxQueued(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM inbox_messages WHERE job_id = ''`).Scan(&n)
	return n, err
}

// ---- shares ----

// InboxAnswering returns who a conversation is with if a run job for it is
// active, so that its agent speaks for that person right now. Otherwise it
// returns ErrNotAllowed.
func (s *Store) InboxAnswering(ctx context.Context, conversation string) (InboxPerson, error) {
	p, err := scanPerson(s.db.QueryRowContext(ctx, `SELECT `+personCols+` FROM inbox_people p WHERE p.status = 'allowed' AND p.id =
		(SELECT person_id FROM inbox_jobs WHERE conversation_id = ? AND kind = 'run' AND state = 'active' LIMIT 1)`, conversation))
	if errors.Is(err, ErrNotFound) {
		err = ErrNotAllowed
	}
	return p, err
}

// InboxConversationPerson returns the allowed person a conversation is with, or
// ErrNotAllowed.
func (s *Store) InboxConversationPerson(ctx context.Context, conversation string) (InboxPerson, error) {
	p, err := scanPerson(s.db.QueryRowContext(ctx, `SELECT `+personCols+` FROM inbox_people p WHERE p.status = 'allowed' AND p.id =
		(SELECT person_id FROM inbox_conversations WHERE id = ?)`, conversation))
	if errors.Is(err, ErrNotFound) {
		err = ErrNotAllowed
	}
	return p, err
}

// AddInboxShare stores a share made for v.ConversationID. The person's
// status and the daily limit are checked in the same transaction, so a
// concurrent deny either stops the share or sees it.
func (s *Store) AddInboxShare(ctx context.Context, v Share, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := inboxShareAllowed(ctx, tx, v.ConversationID, now); err != nil {
			return err
		}
		// Keeps the conversation, and so who the link was for, at least as
		// long as the link.
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET active_at = ? WHERE id = ?`, ms(now), v.ConversationID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_share_log (created_at) VALUES (?)`, ms(now)); err != nil {
			return err
		}
		return insertShare(ctx, tx, v)
	})
}

// InboxShareAllowed returns ErrNotAllowed or ErrLimit when a share for the
// conversation would be refused.
func (s *Store) InboxShareAllowed(ctx context.Context, conversation string, now time.Time) error {
	return inboxShareAllowed(ctx, s.db, conversation, now)
}

func inboxShareAllowed(ctx context.Context, q queryer, conversation string, now time.Time) error {
	var allowed, made int
	if err := q.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM inbox_conversations c JOIN inbox_people p ON p.id = c.person_id WHERE c.id = ? AND p.status = 'allowed'),
		(SELECT count(*) FROM inbox_share_log WHERE created_at > ?)`,
		conversation, ms(now.Add(-24*time.Hour))).Scan(&allowed, &made); err != nil {
		return err
	}
	if allowed == 0 {
		return ErrNotAllowed
	}
	if made >= inboxSharesPerDay {
		return ErrLimit
	}
	return nil
}

// ShareNames maps the ids of people's apps and links to whose they are: the name
// the owner knows them by, or else their entry on the list. An app outlives the
// conversation it was made in, so its address counts first.
func (s *Store) ShareNames(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, COALESCE(q.name, p.name, u.subject, '') FROM page_shares s
		LEFT JOIN share_users u ON u.label = s.user_label OR s.slug LIKE '%.' || u.label
		LEFT JOIN inbox_people q ON q.telegram_id = u.telegram_id
		LEFT JOIN inbox_conversations c ON c.id = s.conversation_id
		LEFT JOIN inbox_people p ON p.id = c.person_id
		WHERE s.conversation_id <> '' OR s.user_label <> '' OR s.slug LIKE '%.%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// InboxSharesToRevoke lists the shares made for people who were denied. One at
// the address of somebody still on the owner's list stays: their Telegram
// account has only changed.
func (s *Store) InboxSharesToRevoke(ctx context.Context) ([]Share, error) {
	return s.queryShares(ctx, `SELECT `+shareCols+` FROM page_shares s JOIN inbox_conversations c ON c.id = s.conversation_id
		JOIN inbox_people p ON p.id = c.person_id WHERE p.status = 'denied' AND NOT EXISTS (
			SELECT 1 FROM share_users u LEFT JOIN inbox_people q ON q.telegram_id = u.telegram_id
			WHERE (u.label = s.user_label OR s.slug LIKE '%.' || u.label) AND COALESCE(q.status, '') <> 'denied')
		ORDER BY s.id`)
}

// ---- retention ----

// SweepInbox deletes conversations without activity for InboxRetention, with
// their messages, jobs and replies, and other inbox rows of that age. People
// stay: their status is what keeps strangers out.
func (s *Store) SweepInbox(ctx context.Context, now time.Time) (int, error) {
	old := ms(now.Add(-InboxRetention))
	n := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		const gone = `(SELECT id FROM inbox_conversations WHERE active_at <= ?)`
		for _, q := range []string{
			`DELETE FROM inbox_messages WHERE conversation_id IN ` + gone,
			`DELETE FROM inbox_jobs WHERE conversation_id IN ` + gone,
			`DELETE FROM messages WHERE inbox <> '' AND conversation_id IN ` + gone,
			`DELETE FROM inbox_messages WHERE conversation_id = '' AND created_at <= ?`,
			`DELETE FROM inbox_jobs WHERE conversation_id = '' AND created_at <= ? AND NOT (kind = 'unpair' AND state IN ('active', 'retry'))`,
			`DELETE FROM messages WHERE inbox <> '' AND conversation_id = '' AND created_at <= ?`,
			`DELETE FROM inbox_share_log WHERE created_at <= ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, old); err != nil {
				return err
			}
		}
		r, err := tx.ExecContext(ctx, `DELETE FROM inbox_conversations WHERE active_at <= ?`, old)
		if err != nil {
			return err
		}
		c, _ := r.RowsAffected()
		n = int(c)
		return nil
	})
	return n, err
}

// CleanLine turns untrusted text into one line of at most max characters,
// without control, formatting or other invisible code points.
func CleanLine(text string, max int) string {
	var b strings.Builder
	n := 0
	for _, w := range strings.Fields(text) {
		w = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.C, r) {
				return -1
			}
			return r
		}, w)
		if w == "" {
			continue
		}
		if b.Len() > 0 {
			w = " " + w
		}
		for _, r := range w {
			if n == max {
				return strings.TrimSpace(b.String())
			}
			b.WriteRune(r)
			n++
		}
	}
	return b.String()
}
