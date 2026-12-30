package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ChatThread is one conversation of a person with an agent, over Telegram.
type ChatThread struct {
	ID         int64
	TelegramID int64
	Title      string
	// T3 is the agent's thread. Empty until the first message is picked up.
	T3 string
}

// ChatMessage is something a person wrote, until an agent has answered it.
type ChatMessage struct {
	ID     int64
	Thread ChatThread
	Text   string
	// SentParts is how much of the answer has been delivered.
	SentParts int
}

const chatThreadCols = `t.id,t.telegram_id,t.title,t.t3_thread`

func scanChatThread(r rowScanner, more ...any) (ChatThread, error) {
	var t ChatThread
	err := r.Scan(append([]any{&t.ID, &t.TelegramID, &t.Title, &t.T3}, more...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// CurrentChat is the thread the person's next message goes to; ErrNotFound if
// it starts a new one.
func (s *Store) CurrentChat(ctx context.Context, telegramID int64) (ChatThread, error) {
	return scanChatThread(s.db.QueryRowContext(ctx, `SELECT `+chatThreadCols+` FROM chat_threads t
	 JOIN chat_current c ON c.thread=t.id AND c.telegram_id=t.telegram_id WHERE c.telegram_id=?`, telegramID))
}

// SetCurrentChat switches the person to one of their threads, or with 0 to a
// new one. ErrNotFound if the thread is not theirs.
func (s *Store) SetCurrentChat(ctx context.Context, telegramID, thread int64) (ChatThread, error) {
	if thread == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM chat_current WHERE telegram_id=?`, telegramID)
		return ChatThread{}, err
	}
	t, err := scanChatThread(s.db.QueryRowContext(ctx, `SELECT `+chatThreadCols+` FROM chat_threads t WHERE t.id=? AND t.telegram_id=?`, thread, telegramID))
	if err != nil {
		return t, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO chat_current (telegram_id,thread) VALUES (?,?)
	 ON CONFLICT (telegram_id) DO UPDATE SET thread=excluded.thread`, telegramID, thread)
	return t, err
}

func (s *Store) AddChatThread(ctx context.Context, telegramID int64, title string, now time.Time) (ChatThread, error) {
	r, err := s.db.ExecContext(ctx, `INSERT INTO chat_threads (telegram_id,title,t3_thread,used_at) VALUES (?,?,'',?)`, telegramID, title, ms(now))
	if err != nil {
		return ChatThread{}, err
	}
	id, err := r.LastInsertId()
	if err != nil {
		return ChatThread{}, err
	}
	return s.SetCurrentChat(ctx, telegramID, id)
}

func (s *Store) RenameChatThread(ctx context.Context, id int64, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_threads SET title=? WHERE id=?`, title, id)
	return err
}

// ChatThreads lists the person's latest threads, the last used first.
func (s *Store) ChatThreads(ctx context.Context, telegramID int64, limit int) ([]ChatThread, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+chatThreadCols+` FROM chat_threads t WHERE t.telegram_id=? ORDER BY t.used_at DESC,t.id DESC LIMIT ?`, telegramID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatThread
	for rows.Next() {
		t, err := scanChatThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ChatLoad counts what the person sent since a time, and what still waits.
func (s *Store) ChatLoad(ctx context.Context, telegramID int64, since time.Time) (sent, waiting int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT count(CASE WHEN created_at>? THEN 1 END), count(CASE WHEN state IN ('queued','running') THEN 1 END)
	 FROM chat_messages WHERE telegram_id=?`, ms(since), telegramID).Scan(&sent, &waiting)
	return sent, waiting, err
}

// ChatMessageKnown reports whether the bot has seen this message before:
// Telegram repeats what it was not told had arrived.
func (s *Store) ChatMessageKnown(ctx context.Context, telegramID, update int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM chat_messages WHERE telegram_id=? AND update_id=?`, telegramID, update).Scan(&n)
	return n > 0, err
}

// AddChatMessage queues text for the thread, and forgets answered messages
// older than a week. update is Telegram's id of the message in the chat.
func (s *Store) AddChatMessage(ctx context.Context, t ChatThread, update int64, text string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_messages WHERE state='done' AND created_at<=?`, ms(now.AddDate(0, 0, -7))); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_threads SET used_at=? WHERE id=?`, ms(now), t.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chat_messages (telegram_id,update_id,thread,text,state,instance,started_at,created_at) VALUES (?,?,?,?,'queued','',0,?)`,
		t.TelegramID, update, t.ID, text, ms(now)); err != nil {
		return err
	}
	return tx.Commit()
}

// DropChatRuns ends runs of another bridge instance, or started before a time,
// and returns whose they were: nobody will answer them.
func (s *Store) DropChatRuns(ctx context.Context, instance string, before time.Time) ([]ChatThread, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+chatThreadCols+`,m.id FROM chat_messages m JOIN chat_threads t ON t.id=m.thread
	 WHERE m.state='running' AND (m.instance<>? OR m.started_at<?)`, instance, ms(before))
	if err != nil {
		return nil, err
	}
	var threads []ChatThread
	var ids []int64
	for rows.Next() {
		var id int64
		t, err := scanChatThread(rows, &id)
		if err != nil {
			rows.Close()
			return nil, err
		}
		threads, ids = append(threads, t), append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var dropped []ChatThread
	for i, id := range ids {
		// Another poll may have dropped it just now.
		if mine, err := s.FinishChatMessage(ctx, id); err != nil {
			return dropped, err
		} else if mine {
			dropped = append(dropped, threads[i])
		}
	}
	return dropped, nil
}

// NextChatMessage hands out the oldest waiting message whose thread is not
// busy, and marks it running. ErrNotFound if there is none.
func (s *Store) NextChatMessage(ctx context.Context, instance string, now time.Time) (ChatMessage, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `UPDATE chat_messages SET state='running',instance=?,started_at=? WHERE id=(
	 SELECT m.id FROM chat_messages m WHERE m.state='queued' AND NOT EXISTS (
	  SELECT 1 FROM chat_messages r WHERE r.thread=m.thread AND r.state='running') ORDER BY m.id LIMIT 1) RETURNING id`, instance, ms(now)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ChatMessage{}, ErrNotFound
	}
	if err != nil {
		return ChatMessage{}, err
	}
	return s.RunningChatMessage(ctx, id)
}

func (s *Store) RunningChatMessage(ctx context.Context, id int64) (ChatMessage, error) {
	m := ChatMessage{ID: id}
	var err error
	m.Thread, err = scanChatThread(s.db.QueryRowContext(ctx, `SELECT `+chatThreadCols+`,m.text,m.sent_parts FROM chat_messages m
	 JOIN chat_threads t ON t.id=m.thread WHERE m.id=? AND m.state='running'`, id), &m.Text, &m.SentParts)
	return m, err
}

func (s *Store) SetChatSentParts(ctx context.Context, id int64, n int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_messages SET sent_parts=? WHERE id=?`, n, id)
	return err
}

func (s *Store) SetChatT3Thread(ctx context.Context, id int64, t3 string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_threads SET t3_thread=? WHERE id=?`, t3, id)
	return err
}

// FinishChatMessage ends a run and forgets what was written. It reports
// whether the message was running.
func (s *Store) FinishChatMessage(ctx context.Context, id int64) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE chat_messages SET state='done',text='' WHERE id=? AND state='running'`, id)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// ChatRunning counts the answers in progress that began after a time, for one
// person or with 0 for all.
func (s *Store) ChatRunning(ctx context.Context, telegramID int64, after time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM chat_messages WHERE state='running' AND started_at>? AND (?=0 OR telegram_id=?)`,
		ms(after), telegramID, telegramID).Scan(&n)
	return n, err
}

func (s *Store) DeleteChats(ctx context.Context, telegramID int64) error {
	for _, table := range []string{"chat_messages", "chat_current", "chat_threads"} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE telegram_id=?`, telegramID); err != nil {
			return err
		}
	}
	return nil
}
