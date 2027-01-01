// Package store is the data layer for messages, chats and contacts.
// Every query uses parameters; external input is never concatenated.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// DefaultLimit is used when the caller passes no limit.
	DefaultLimit = 50
	// MaxLimit is the hard cap on rows per query.
	MaxLimit = 200
)

// ClampLimit normalizes a limit requested by the caller.
func ClampLimit(n int) int {
	if n <= 0 {
		return DefaultLimit
	}
	if n > MaxLimit {
		return MaxLimit
	}
	return n
}

type Chat struct {
	JID  string
	Name string
	// NameSource says where Name comes from: "group_subject" (chosen by a
	// group member), "address_book" (saved by the user in their address
	// book) or "self_chosen" (chosen by the other person). Only
	// "address_book" is a name the user trusts.
	NameSource string
	IsGroup    bool
	LastMsgAt  time.Time
}

type Contact struct {
	JID      string
	PushName string
	FullName string
	Phone    string
}

type Message struct {
	ID         string
	ChatJID    string
	ChatName   string // read-only
	SenderJID  string
	SenderName string // read-only: name in the user's address book
	SenderPush string // read-only: name chosen by the sender
	FromMe     bool
	TS         time.Time
	Text       string
	Kind       string
	// Media, if not nil, records how to download the attachment so it
	// can be converted to text on this machine. Write-only.
	Media *MediaRef
	// Protected marks a view-once or disappearing message: Text is only
	// the placeholder and nothing that comes later can replace it. Write-only.
	Protected bool
}

// MediaRef is the data needed to download and decrypt a WhatsApp
// attachment. It is deleted from the database as soon as it is used.
type MediaRef struct {
	Kind          string // "audio" or "image"
	DirectPath    string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    uint64
	Mimetype      string
	Seconds       uint32
}

// MediaResult is what happened to an attachment that was asked to be converted.
type MediaResult struct {
	MessageID string
	Kind      string
	Outcome   string // fixed text, safe to display
	Converted bool
}

// MediaJob is an attachment waiting to be converted to text.
type MediaJob struct {
	ChatJID  string
	ID       string
	Attempts int
	MediaRef
}

type Store struct {
	db *sql.DB

	mu      sync.RWMutex
	blocked map[string]bool
}

// DSN builds the SQLite DSN for a file on disk.
func DSN(path string) string {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "busy_timeout(10000)")
	// Freed pages are overwritten with zeros: deleted data does not stay in the file.
	q.Add("_pragma", "secure_delete(1)")
	return "file:" + path + "?" + q.Encode()
}

// Open opens (and migrates) the message database. For tests: Open(ctx, ":memory:").
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection: it serializes writes and makes :memory: one
	// shared database.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migration: %w", err)
	}
	if err := addColumn(ctx, db, "messages", "protected", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migration: %w", err)
	}
	s := &Store{db: db, blocked: map[string]bool{}}
	rows, err := db.QueryContext(ctx, `SELECT jid FROM blocked`)
	if err != nil {
		db.Close()
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			db.Close()
			return nil, err
		}
		s.blocked[jid] = true
	}
	if err := rows.Err(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Meta returns a single value stored in the database ("" if missing).
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetMeta stores a single value in the database.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// addColumn adds a column to a database created by an earlier version.
// The names are constants in the code, never external input.
func addColumn(ctx context.Context, db *sql.DB, table, column, def string) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+def)
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS chats (
  jid          TEXT PRIMARY KEY,
  name         TEXT NOT NULL DEFAULT '',
  is_group     INTEGER NOT NULL DEFAULT 0,
  last_msg_at  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS contacts (
  jid        TEXT PRIMARY KEY,
  push_name  TEXT NOT NULL DEFAULT '',
  full_name  TEXT NOT NULL DEFAULT '',
  phone      TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS messages (
  id          TEXT NOT NULL,
  chat_jid    TEXT NOT NULL REFERENCES chats(jid),
  sender_jid  TEXT NOT NULL,
  from_me     INTEGER NOT NULL,
  ts          INTEGER NOT NULL,
  text        TEXT NOT NULL DEFAULT '',
  kind        TEXT NOT NULL,
  protected   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (chat_jid, id)
);
CREATE TABLE IF NOT EXISTS blocked (
  jid  TEXT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS chat_addr (
  chat_jid  TEXT PRIMARY KEY,
  addr_jid  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (
  key    TEXT PRIMARY KEY,
  value  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS dismissed (
  chat_jid  TEXT PRIMARY KEY,
  until_ts  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS media (
  chat_jid         TEXT NOT NULL,
  id               TEXT NOT NULL,
  kind             TEXT NOT NULL,
  direct_path      TEXT NOT NULL DEFAULT '',
  media_key        BLOB,
  file_sha256      BLOB,
  file_enc_sha256  BLOB,
  file_length      INTEGER NOT NULL DEFAULT 0,
  mimetype         TEXT NOT NULL DEFAULT '',
  seconds          INTEGER NOT NULL DEFAULT 0,
  status           TEXT NOT NULL DEFAULT 'pending',
  attempts         INTEGER NOT NULL DEFAULT 0,
  error            TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (chat_jid, id),
  FOREIGN KEY (chat_jid, id) REFERENCES messages(chat_jid, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_media_status ON media(status, kind);
CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_jid, ts);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(ts);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  text, content='messages', content_rowid='rowid',
  tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, text) VALUES (new.rowid, new.text);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, text) VALUES ('delete', old.rowid, old.text);
END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF text ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, text) VALUES ('delete', old.rowid, old.text);
  INSERT INTO messages_fts(rowid, text) VALUES (new.rowid, new.text);
END;
`

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

// SetBlocklist replaces the list of excluded chats and deletes from the
// database everything already stored for them. From then on those chats
// are neither stored nor returned.
func (s *Store) SetBlocklist(ctx context.Context, jids []string) error {
	set := map[string]bool{}
	for _, j := range jids {
		if j != "" {
			set[j] = true
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM blocked`); err != nil {
		return err
	}
	for j := range set {
		if _, err := tx.ExecContext(ctx, `INSERT INTO blocked (jid) VALUES (?)`, j); err != nil {
			return err
		}
	}
	var purged int64
	for _, q := range []string{
		// Explicit, without relying on foreign keys being enabled.
		`DELETE FROM media WHERE chat_jid IN (SELECT jid FROM blocked)`,
		`DELETE FROM messages WHERE chat_jid IN (SELECT jid FROM blocked)`,
		`DELETE FROM chats WHERE jid IN (SELECT jid FROM blocked)`,
		`DELETE FROM contacts WHERE jid IN (SELECT jid FROM blocked)`,
		`DELETE FROM dismissed WHERE chat_jid IN (SELECT jid FROM blocked)`,
		`DELETE FROM chat_addr WHERE chat_jid IN (SELECT jid FROM blocked) OR addr_jid IN (SELECT jid FROM blocked)`,
	} {
		res, err := tx.ExecContext(ctx, q)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		purged += n
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.blocked = set
	s.mu.Unlock()
	if purged == 0 {
		return nil
	}
	// So that deleted data cannot be recovered from the file: compact the
	// search index, rewrite the database and empty the WAL.
	for _, q := range []string{
		`INSERT INTO messages_fts(messages_fts) VALUES ('optimize')`,
		`VACUUM`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("the excluded chat was deleted, but scrubbing the database file failed (%s): %w", q, err)
		}
	}
	return nil
}

// Blocked reports whether a chat is excluded.
func (s *Store) Blocked(jid string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blocked[jid]
}

func upsertChat(ctx context.Context, e execer, c Chat) error {
	_, err := e.ExecContext(ctx, `
INSERT INTO chats (jid, name, is_group, last_msg_at) VALUES (?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
  name        = CASE WHEN excluded.name <> '' THEN excluded.name ELSE chats.name END,
  is_group    = MAX(chats.is_group, excluded.is_group),
  last_msg_at = MAX(chats.last_msg_at, excluded.last_msg_at)`,
		c.JID, c.Name, c.IsGroup, unix(c.LastMsgAt))
	return err
}

// UpsertChat creates or updates a chat. An empty name does not overwrite
// the existing one and last_msg_at only moves forward.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	if s.Blocked(c.JID) {
		return nil
	}
	return upsertChat(ctx, s.db, c)
}

// UpsertContact creates or updates a contact. Empty fields do not overwrite.
func (s *Store) UpsertContact(ctx context.Context, c Contact) error {
	if s.Blocked(c.JID) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO contacts (jid, push_name, full_name, phone) VALUES (?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
  push_name = CASE WHEN excluded.push_name <> '' THEN excluded.push_name ELSE contacts.push_name END,
  full_name = CASE WHEN excluded.full_name <> '' THEN excluded.full_name ELSE contacts.full_name END,
  phone     = CASE WHEN excluded.phone     <> '' THEN excluded.phone     ELSE contacts.phone     END`,
		c.JID, c.PushName, c.FullName, c.Phone)
	return err
}

// SyncAddressBookContact stores a contact read from the full address book.
// Unlike UpsertContact, the address book name is always replaced (even
// with an empty one): the address book is the only source of that value.
func (s *Store) SyncAddressBookContact(ctx context.Context, c Contact) error {
	if s.Blocked(c.JID) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO contacts (jid, push_name, full_name, phone) VALUES (?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
  full_name = excluded.full_name,
  push_name = CASE WHEN excluded.push_name <> '' THEN excluded.push_name ELSE contacts.push_name END,
  phone     = CASE WHEN excluded.phone     <> '' THEN excluded.phone     ELSE contacts.phone     END`,
		c.JID, c.PushName, c.FullName, c.Phone)
	return err
}

// UpsertMessages stores messages in one transaction. It creates the chat
// if missing and moves its last_msg_at forward. If the message already
// exists, it is updated only when it comes from the same sender: the
// sender picks the id, so another participant cannot overwrite someone
// else's message by reusing its id. A protected message (view-once or
// disappearing) is never replaced; if a stored message arrives again
// marked as protected, its content is swapped for the placeholder and its
// pending attachment is deleted. Messages from excluded chats are dropped
// silently.
func (s *Store) UpsertMessages(ctx context.Context, msgs []Message) error {
	kept := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if !s.Blocked(m.ChatJID) {
			kept = append(kept, m)
		}
	}
	msgs = kept
	if len(msgs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range msgs {
		if m.ID == "" || m.ChatJID == "" {
			return fmt.Errorf("message without id or chat")
		}
		isGroup := strings.HasSuffix(m.ChatJID, "@g.us")
		if err := upsertChat(ctx, tx, Chat{JID: m.ChatJID, IsGroup: isGroup, LastMsgAt: m.TS}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO messages (id, chat_jid, sender_jid, from_me, ts, text, kind, protected) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chat_jid, id) DO UPDATE SET text = excluded.text, kind = excluded.kind, protected = excluded.protected
  WHERE messages.sender_jid = excluded.sender_jid AND messages.from_me = excluded.from_me
    AND messages.protected = 0
    AND (excluded.protected = 1 OR NOT EXISTS (SELECT 1 FROM media md
                    WHERE md.chat_jid = messages.chat_jid AND md.id = messages.id AND md.status = 'done'))`,
			m.ID, m.ChatJID, m.SenderJID, m.FromMe, unix(m.TS), m.Text, m.Kind, m.Protected); err != nil {
			return err
		}
		if m.Protected {
			// With the same author condition: the attachment of a protected
			// message cannot be downloaded.
			if _, err := tx.ExecContext(ctx, `
DELETE FROM media WHERE chat_jid = ? AND id = ?
  AND EXISTS (SELECT 1 FROM messages WHERE chat_jid = ? AND id = ? AND sender_jid = ? AND from_me = ? AND protected = 1)`,
				m.ChatJID, m.ID, m.ChatJID, m.ID, m.SenderJID, m.FromMe); err != nil {
				return err
			}
			continue
		}
		if r := m.Media; r != nil && r.DirectPath != "" && len(r.MediaKey) > 0 {
			// Only if the stored message is from this same sender: nobody can
			// hang an attachment on someone else's message by reusing its id.
			if _, err := tx.ExecContext(ctx, `
INSERT INTO media (chat_jid, id, kind, direct_path, media_key, file_sha256, file_enc_sha256, file_length, mimetype, seconds)
SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
WHERE EXISTS (SELECT 1 FROM messages WHERE chat_jid = ? AND id = ? AND sender_jid = ? AND from_me = ? AND protected = 0)
ON CONFLICT(chat_jid, id) DO NOTHING`,
				m.ChatJID, m.ID, r.Kind, r.DirectPath, r.MediaKey, r.FileSHA256, r.FileEncSHA256,
				int64(r.FileLength), r.Mimetype, int64(r.Seconds),
				m.ChatJID, m.ID, m.SenderJID, m.FromMe); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// UpdateMessageText applies an edit. Only the author of the message
// (senderJID) can edit it, and never a protected message.
func (s *Store) UpdateMessageText(ctx context.Context, chatJID, id, senderJID, text string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET text = ? WHERE chat_jid = ? AND id = ? AND sender_jid = ? AND protected = 0`,
		text, chatJID, id, senderJID)
	return err
}

// DeleteMessage deletes a message that its author (senderJID) removed.
func (s *Store) DeleteMessage(ctx context.Context, chatJID, id, senderJID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The pending attachment goes with the message, under the same author condition.
	if _, err := tx.ExecContext(ctx, `
DELETE FROM media WHERE chat_jid = ? AND id = ?
  AND EXISTS (SELECT 1 FROM messages WHERE chat_jid = ? AND id = ? AND sender_jid = ?)`,
		chatJID, id, chatJID, id, senderJID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM messages WHERE chat_jid = ? AND id = ? AND sender_jid = ?`,
		chatJID, id, senderJID); err != nil {
		return err
	}
	return tx.Commit()
}

// chatNameExpr is the display name of a chat: its own or the contact's.
const chatNameExpr = `COALESCE(NULLIF(c.name, ''), NULLIF(ct.full_name, ''), NULLIF(ct.push_name, ''), '')`

// chatNameSourceExpr goes with chatNameExpr: where the name comes from.
const chatNameSourceExpr = `CASE
  WHEN c.name <> '' THEN 'group_subject'
  WHEN COALESCE(ct.full_name, '') <> '' THEN 'address_book'
  WHEN COALESCE(ct.push_name, '') <> '' THEN 'self_chosen'
  ELSE '' END`

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

const chatSelect = `SELECT c.jid, ` + chatNameExpr + `, ` + chatNameSourceExpr + `, c.is_group, c.last_msg_at
FROM chats c LEFT JOIN contacts ct ON ct.jid = c.jid
WHERE c.jid NOT IN (SELECT jid FROM blocked)`

func scanChats(rows *sql.Rows) ([]Chat, error) {
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		var last int64
		if err := rows.Scan(&c.JID, &c.Name, &c.NameSource, &c.IsGroup, &last); err != nil {
			return nil, err
		}
		c.LastMsgAt = fromUnix(last)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) listChats(ctx context.Context, query string, since time.Time, limit int) ([]Chat, error) {
	q := chatSelect
	var args []any
	if query = strings.TrimSpace(query); query != "" {
		p := likePattern(query)
		q += ` AND (` + chatNameExpr + ` LIKE ? ESCAPE '\' OR c.jid LIKE ? ESCAPE '\')`
		args = append(args, p, p)
	}
	if !since.IsZero() {
		q += ` AND c.last_msg_at >= ?`
		args = append(args, since.Unix())
	}
	q += ` ORDER BY c.last_msg_at DESC, c.jid LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanChats(rows)
}

// ListChats lists chats by recent activity. query filters by name or
// JID; since (if not zero) keeps only chats with activity from then on.
func (s *Store) ListChats(ctx context.Context, query string, since time.Time, limit int) ([]Chat, error) {
	return s.listChats(ctx, query, since, ClampLimit(limit))
}

// MatchChats returns every chat whose name or JID contains ref, without
// trimming by activity. truncated=true means there are more than
// MaxLimit matches and the list is not complete.
func (s *Store) MatchChats(ctx context.Context, ref string, since time.Time) (chats []Chat, truncated bool, err error) {
	if strings.TrimSpace(ref) == "" {
		return nil, false, nil
	}
	chats, err = s.listChats(ctx, ref, since, MaxLimit+1)
	if err != nil {
		return nil, false, err
	}
	if len(chats) > MaxLimit {
		return chats[:MaxLimit], true, nil
	}
	return chats, false, nil
}

// GetChat looks up a chat by exact JID.
func (s *Store) GetChat(ctx context.Context, jid string) (Chat, bool, error) {
	rows, err := s.db.QueryContext(ctx, chatSelect+` AND c.jid = ?`, jid)
	if err != nil {
		return Chat{}, false, err
	}
	cs, err := scanChats(rows)
	if err != nil || len(cs) == 0 {
		return Chat{}, false, err
	}
	return cs[0], true, nil
}

// Pending is a chat where the last message came from someone else and
// the user has not replied yet.
type Pending struct {
	Chat Chat
	// Unanswered counts the messages received after the user's last
	// message in that chat.
	Unanswered int
	// WaitingSince is the time of the first of those messages.
	WaitingSince time.Time
	// LastAt is the time of the most recent one.
	LastAt time.Time
	// RepliedBefore tells whether the user ever wrote in that chat.
	// When false it is usually a stranger.
	RepliedBefore bool
}

// PendingReplies lists the chats waiting for a reply: those where
// others sent messages after the user's last message. Only chats that
// received something since `since` are included. Messages older than
// notBefore do not exist for the count: they neither add to it nor set
// how long the chat has been waiting. Most recent first.
func (s *Store) PendingReplies(ctx context.Context, since, notBefore time.Time, includeGroups bool, limit int) ([]Pending, error) {
	return s.pendingReplies(ctx, "", since, notBefore, includeGroups, limit)
}

// PendingReply is PendingReplies for a single chat, direct or group.
// It returns nil if that chat is not waiting for a reply.
func (s *Store) PendingReply(ctx context.Context, chatJID string, since, notBefore time.Time) (*Pending, error) {
	ps, err := s.pendingReplies(ctx, chatJID, since, notBefore, true, 1)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	return &ps[0], nil
}

func (s *Store) pendingReplies(ctx context.Context, chatJID string, since, notBefore time.Time, includeGroups bool, limit int) ([]Pending, error) {
	// Zero lets everything through: ts is never negative.
	args := []any{unix(notBefore)}
	q := `WITH last_mine AS (
  SELECT chat_jid, MAX(ts) AS ts FROM messages WHERE from_me = 1 GROUP BY chat_jid
), pend AS (
  SELECT m.chat_jid, COUNT(*) AS n, MIN(m.ts) AS first_ts, MAX(m.ts) AS last_ts
  FROM messages m LEFT JOIN last_mine lm ON lm.chat_jid = m.chat_jid
  WHERE m.from_me = 0 AND (lm.ts IS NULL OR m.ts > lm.ts) AND m.ts >= ?
  GROUP BY m.chat_jid
)
SELECT c.jid, ` + chatNameExpr + `, ` + chatNameSourceExpr + `, c.is_group, c.last_msg_at,
  p.n, p.first_ts, p.last_ts, lm.ts IS NOT NULL
FROM pend p
JOIN chats c ON c.jid = p.chat_jid
LEFT JOIN contacts ct ON ct.jid = c.jid
LEFT JOIN last_mine lm ON lm.chat_jid = c.jid
WHERE c.jid NOT IN (SELECT jid FROM blocked)
  AND p.last_ts > COALESCE((SELECT d.until_ts FROM dismissed d WHERE d.chat_jid = c.jid), 0)`
	if !since.IsZero() {
		q += ` AND p.last_ts >= ?`
		args = append(args, since.Unix())
	}
	if chatJID != "" {
		q += ` AND c.jid = ?`
		args = append(args, chatJID)
	}
	if !includeGroups {
		q += ` AND c.is_group = 0`
	}
	q += ` ORDER BY p.last_ts DESC, c.jid LIMIT ?`
	args = append(args, ClampLimit(limit))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pending
	for rows.Next() {
		var p Pending
		var last, first, lastPending int64
		if err := rows.Scan(&p.Chat.JID, &p.Chat.Name, &p.Chat.NameSource, &p.Chat.IsGroup, &last,
			&p.Unanswered, &first, &lastPending, &p.RepliedBefore); err != nil {
			return nil, err
		}
		p.Chat.LastMsgAt, p.WaitingSince, p.LastAt = fromUnix(last), fromUnix(first), fromUnix(lastPending)
		out = append(out, p)
	}
	return out, rows.Err()
}

// States of an attachment in the media table.
const (
	MediaPending = "pending"
	MediaDone    = "done"
	MediaFailed  = "failed"
	MediaSkipped = "skipped"
)

// NextMedia returns the next pending attachment of the requested kinds,
// or nil if there is none. Fewest attempts first and, among those, the
// most recent. It ignores messages older than notBefore.
func (s *Store) NextMedia(ctx context.Context, kinds []string, notBefore time.Time) (*MediaJob, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	q := `SELECT md.chat_jid, md.id, md.attempts, md.kind, md.direct_path, md.media_key, md.file_sha256,
  md.file_enc_sha256, md.file_length, md.mimetype, md.seconds
FROM media md JOIN messages m ON m.chat_jid = md.chat_jid AND m.id = md.id
WHERE md.status = 'pending' AND md.chat_jid NOT IN (SELECT jid FROM blocked) AND md.kind IN (?` +
		strings.Repeat(", ?", len(kinds)-1) + `)`
	args := make([]any, 0, len(kinds)+1)
	for _, k := range kinds {
		args = append(args, k)
	}
	if !notBefore.IsZero() {
		q += ` AND m.ts >= ?`
		args = append(args, notBefore.Unix())
	}
	q += ` ORDER BY md.attempts ASC, m.ts DESC LIMIT 1`
	var j MediaJob
	var length, seconds int64
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&j.ChatJID, &j.ID, &j.Attempts, &j.Kind, &j.DirectPath,
		&j.MediaKey, &j.FileSHA256, &j.FileEncSHA256, &length, &j.Mimetype, &seconds)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.FileLength, j.Seconds = uint64(length), uint32(seconds)
	return &j, nil
}

// PendingMedia returns the pending attachments of a chat, newest to
// oldest. With a non-empty id, only the one for that message.
func (s *Store) PendingMedia(ctx context.Context, chatJID, id string, kinds []string, notBefore time.Time, limit int) ([]MediaJob, error) {
	if len(kinds) == 0 || s.Blocked(chatJID) {
		return nil, nil
	}
	q := `SELECT md.chat_jid, md.id, md.attempts, md.kind, md.direct_path, md.media_key, md.file_sha256,
  md.file_enc_sha256, md.file_length, md.mimetype, md.seconds
FROM media md JOIN messages m ON m.chat_jid = md.chat_jid AND m.id = md.id
WHERE md.status = 'pending' AND md.chat_jid = ? AND md.kind IN (?` + strings.Repeat(", ?", len(kinds)-1) + `)`
	args := []any{chatJID}
	for _, k := range kinds {
		args = append(args, k)
	}
	if id != "" {
		q += ` AND md.id = ?`
		args = append(args, id)
	}
	if !notBefore.IsZero() {
		q += ` AND m.ts >= ?`
		args = append(args, notBefore.Unix())
	}
	q += ` ORDER BY m.ts DESC, m.rowid DESC LIMIT ?`
	args = append(args, ClampLimit(limit))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaJob
	for rows.Next() {
		var j MediaJob
		var length, seconds int64
		if err := rows.Scan(&j.ChatJID, &j.ID, &j.Attempts, &j.Kind, &j.DirectPath, &j.MediaKey, &j.FileSHA256,
			&j.FileEncSHA256, &length, &j.Mimetype, &seconds); err != nil {
			return nil, err
		}
		j.FileLength, j.Seconds = uint64(length), uint32(seconds)
		out = append(out, j)
	}
	return out, rows.Err()
}

// GetMessage returns a message by chat and id.
func (s *Store) GetMessage(ctx context.Context, chatJID, id string) (Message, bool, error) {
	rows, err := s.db.QueryContext(ctx,
		messageSelect+` WHERE m.chat_jid = ? AND m.id = ? AND m.chat_jid NOT IN (SELECT jid FROM blocked)`, chatJID, id)
	if err != nil {
		return Message{}, false, err
	}
	ms, err := scanMessages(rows)
	if err != nil || len(ms) == 0 {
		return Message{}, false, err
	}
	return ms[0], true, nil
}

// clearMediaKeys deletes the download data: once the attachment is used
// or discarded, nothing in the database allows downloading it again.
const clearMediaKeys = `direct_path = '', media_key = NULL, file_sha256 = NULL, file_enc_sha256 = NULL`

// FinishMedia appends to the message the text obtained from the attachment
// (on its own line, with its marker) and marks the attachment as done.
func (s *Store) FinishMedia(ctx context.Context, chatJID, id, marker, result string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE media SET status = 'done', error = '', `+clearMediaKeys+` WHERE chat_jid = ? AND id = ? AND status = 'pending'`,
		chatJID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // it was no longer pending (for example, the message was deleted)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE messages SET text = text || char(10) || ? || ' ' || ? WHERE chat_jid = ? AND id = ?`,
		marker, result, chatJID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// FailMedia records a failed attempt. On reaching maxAttempts the
// attachment is marked as failed and its download data is deleted.
// final=true if that happened.
func (s *Store) FailMedia(ctx context.Context, chatJID, id, reason string, maxAttempts int) (final bool, err error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media SET attempts = attempts + 1, error = ? WHERE chat_jid = ? AND id = ? AND status = 'pending'`,
		reason, chatJID, id); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE media SET status = 'failed', `+clearMediaKeys+` WHERE chat_jid = ? AND id = ? AND status = 'pending' AND attempts >= ?`,
		chatJID, id, maxAttempts)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SkipMedia discards an attachment that will not be converted (too
// large, no longer on the servers) and deletes its download data.
func (s *Store) SkipMedia(ctx context.Context, chatJID, id, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE media SET status = 'skipped', error = ?, `+clearMediaKeys+` WHERE chat_jid = ? AND id = ? AND status = 'pending'`,
		reason, chatJID, id)
	return err
}

// DropMediaKeys discards the pending attachments of the kinds this
// instance does not convert and deletes their download data, but only for
// messages older than olderThan: another session, with other settings,
// may want to convert the recent ones. This way the download data of a
// turned-off kind is not kept forever.
func (s *Store) DropMediaKeys(ctx context.Context, keepKinds []string, olderThan time.Time) error {
	q := `UPDATE media SET status = 'skipped', error = 'conversion is off', ` + clearMediaKeys + ` WHERE status = 'pending'
  AND COALESCE((SELECT m.ts FROM messages m WHERE m.chat_jid = media.chat_jid AND m.id = media.id), 0) < ?`
	args := []any{unix(olderThan)}
	if len(keepKinds) > 0 {
		q += ` AND kind NOT IN (?` + strings.Repeat(", ?", len(keepKinds)-1) + `)`
		for _, k := range keepKinds {
			args = append(args, k)
		}
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// MediaCounts counts attachments by state, for diagnostics.
func (s *Store) MediaCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM media GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// unansweredWhere selects the messages received in a chat after the
// user's last message. It takes two parameters: the chat, twice.
const unansweredWhere = `chat_jid = ? AND from_me = 0
  AND ts > COALESCE((SELECT MAX(ts) FROM messages WHERE chat_jid = ? AND from_me = 1), 0)`

// DismissPending removes a chat from the pending list without replying.
// It holds until a new message arrives: then the chat shows up again. It
// is local data and changes nothing in WhatsApp. It returns how many
// unanswered messages were dismissed (0: nothing was pending).
func (s *Store) DismissPending(ctx context.Context, chatJID string) (int, error) {
	if s.Blocked(chatJID) {
		return 0, nil
	}
	var n int
	var last sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), MAX(ts) FROM messages WHERE `+unansweredWhere, chatJID, chatJID).Scan(&n, &last)
	if err != nil || n == 0 {
		return 0, err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO dismissed (chat_jid, until_ts) VALUES (?, ?)
ON CONFLICT(chat_jid) DO UPDATE SET until_ts = MAX(dismissed.until_ts, excluded.until_ts)`,
		chatJID, last.Int64)
	return n, err
}

// UnansweredRef identifies a received message that is still unanswered.
type UnansweredRef struct {
	ID        string
	SenderJID string
	TS        time.Time
}

// UnansweredMessages returns the messages received in a chat after the
// user's last message, newest to oldest.
func (s *Store) UnansweredMessages(ctx context.Context, chatJID string, limit int) ([]UnansweredRef, error) {
	if s.Blocked(chatJID) {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sender_jid, ts FROM messages WHERE `+unansweredWhere+` ORDER BY ts DESC, rowid DESC LIMIT ?`,
		chatJID, chatJID, ClampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnansweredRef
	for rows.Next() {
		var r UnansweredRef
		var ts int64
		if err := rows.Scan(&r.ID, &r.SenderJID, &ts); err != nil {
			return nil, err
		}
		r.TS = fromUnix(ts)
		out = append(out, r)
	}
	return out, rows.Err()
}

const messageSelect = `SELECT m.id, m.chat_jid, ` + chatNameExpr + `, m.sender_jid,
  COALESCE(sc.full_name, ''), COALESCE(sc.push_name, ''), m.from_me, m.ts, m.text, m.kind
FROM messages m
JOIN chats c ON c.jid = m.chat_jid
LEFT JOIN contacts ct ON ct.jid = m.chat_jid
LEFT JOIN contacts sc ON sc.jid = m.sender_jid`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var ts int64
		if err := rows.Scan(&m.ID, &m.ChatJID, &m.ChatName, &m.SenderJID, &m.SenderName, &m.SenderPush, &m.FromMe, &ts, &m.Text, &m.Kind); err != nil {
			return nil, err
		}
		m.TS = fromUnix(ts)
		out = append(out, m)
	}
	return out, rows.Err()
}

func reverse(ms []Message) {
	for i, j := 0, len(ms)-1; i < j; i, j = i+1, j-1 {
		ms[i], ms[j] = ms[j], ms[i]
	}
}

// GetMessages returns the last `limit` messages of the chat within the
// range [since, until], in chronological order. Zero times do not filter.
func (s *Store) GetMessages(ctx context.Context, chatJID string, since, until time.Time, limit int) ([]Message, error) {
	q := messageSelect + ` WHERE m.chat_jid = ? AND m.chat_jid NOT IN (SELECT jid FROM blocked)`
	args := []any{chatJID}
	if !since.IsZero() {
		q += ` AND m.ts >= ?`
		args = append(args, since.Unix())
	}
	if !until.IsZero() {
		q += ` AND m.ts <= ?`
		args = append(args, until.Unix())
	}
	q += ` ORDER BY m.ts DESC, m.rowid DESC LIMIT ?`
	args = append(args, ClampLimit(limit))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	reverse(out)
	return out, nil
}

// ftsQuery turns free text into a safe FTS5 query: each word is quoted
// (no operators) and matched as a prefix. It returns "" if there is
// nothing to search for.
func ftsQuery(q string) string {
	var parts []string
	for _, w := range strings.Fields(q) {
		w = strings.ReplaceAll(w, `"`, `""`)
		parts = append(parts, `"`+w+`"*`)
	}
	return strings.Join(parts, " ")
}

// SearchMessages runs a full-text search, most recent first.
// An empty chatJID searches all chats.
func (s *Store) SearchMessages(ctx context.Context, query, chatJID string, since time.Time, limit int) ([]Message, error) {
	fq := ftsQuery(query)
	if fq == "" {
		return nil, fmt.Errorf("the search query is empty")
	}
	q := messageSelect + ` WHERE m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)
  AND m.chat_jid NOT IN (SELECT jid FROM blocked)`
	args := []any{fq}
	if chatJID != "" {
		q += ` AND m.chat_jid = ?`
		args = append(args, chatJID)
	}
	if !since.IsZero() {
		q += ` AND m.ts >= ?`
		args = append(args, since.Unix())
	}
	q += ` ORDER BY m.ts DESC, m.rowid DESC LIMIT ?`
	args = append(args, ClampLimit(limit))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows)
}

// SearchContacts searches contacts by name, phone or JID.
func (s *Store) SearchContacts(ctx context.Context, query string, limit int) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("the search query is empty")
	}
	p := likePattern(query)
	rows, err := s.db.QueryContext(ctx, `
SELECT jid, push_name, full_name, phone FROM contacts
WHERE jid NOT IN (SELECT jid FROM blocked)
  AND (full_name LIKE ? ESCAPE '\' OR push_name LIKE ? ESCAPE '\'
   OR phone LIKE ? ESCAPE '\' OR jid LIKE ? ESCAPE '\')
ORDER BY CASE WHEN full_name <> '' THEN full_name ELSE push_name END COLLATE NOCASE, jid
LIMIT ?`, p, p, p, p, ClampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contact
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.JID, &c.PushName, &c.FullName, &c.Phone); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetContact looks up a contact by exact JID.
func (s *Store) GetContact(ctx context.Context, jid string) (Contact, bool, error) {
	var c Contact
	err := s.db.QueryRowContext(ctx,
		`SELECT jid, push_name, full_name, phone FROM contacts
WHERE jid = ? AND jid NOT IN (SELECT jid FROM blocked)`, jid).
		Scan(&c.JID, &c.PushName, &c.FullName, &c.Phone)
	if err == sql.ErrNoRows {
		return Contact{}, false, nil
	}
	return c, err == nil, err
}

// SetChatAddr remembers which identifier WhatsApp uses to address a
// direct chat when it is not the one the chat is stored under (the LID
// instead of the phone). It is needed for read receipts to arrive. With
// an empty addr or one equal to the chat, it is forgotten.
func (s *Store) SetChatAddr(ctx context.Context, chatJID, addrJID string) error {
	if s.Blocked(chatJID) || s.Blocked(addrJID) {
		return nil
	}
	if addrJID == "" || addrJID == chatJID {
		_, err := s.db.ExecContext(ctx, `DELETE FROM chat_addr WHERE chat_jid = ?`, chatJID)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_addr (chat_jid, addr_jid) VALUES (?, ?)
		 ON CONFLICT(chat_jid) DO UPDATE SET addr_jid = excluded.addr_jid WHERE chat_addr.addr_jid <> excluded.addr_jid`,
		chatJID, addrJID)
	return err
}

// ChatAddr returns the identifier stored with SetChatAddr, or "".
func (s *Store) ChatAddr(ctx context.Context, chatJID string) (string, error) {
	var addr string
	err := s.db.QueryRowContext(ctx, `SELECT addr_jid FROM chat_addr WHERE chat_jid = ?`, chatJID).Scan(&addr)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return addr, err
}
