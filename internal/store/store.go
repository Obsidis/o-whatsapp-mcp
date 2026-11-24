// Package store es la capa de datos de mensajes, chats y contactos.
// Todas las consultas usan parámetros; nunca se concatena entrada externa.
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
	// DefaultLimit se usa cuando el llamador no pasa limit.
	DefaultLimit = 50
	// MaxLimit es el tope duro de filas por consulta.
	MaxLimit = 200
)

// ClampLimit normaliza un limit pedido por el llamador.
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
	JID       string
	Name      string
	IsGroup   bool
	LastMsgAt time.Time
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
	ChatName   string // solo lectura
	SenderJID  string
	SenderName string // solo lectura
	FromMe     bool
	TS         time.Time
	Text       string
	Kind       string
}

type Store struct {
	db *sql.DB

	mu      sync.RWMutex
	blocked map[string]bool
}

// DSN arma el DSN de SQLite para un archivo en disco.
func DSN(path string) string {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "busy_timeout(10000)")
	return "file:" + path + "?" + q.Encode()
}

// Open abre (y migra) la base de mensajes. Para tests: Open(ctx, ":memory:").
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Una sola conexión: serializa escrituras y hace que :memory: sea
	// una única base compartida.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migración: %w", err)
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
  PRIMARY KEY (chat_jid, id)
);
CREATE TABLE IF NOT EXISTS blocked (
  jid  TEXT PRIMARY KEY
);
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

// SetBlocklist reemplaza la lista de chats excluidos y borra de la base
// todo lo ya guardado de esos chats. A partir de acá esos chats no se
// guardan ni se devuelven.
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE chat_jid IN (SELECT jid FROM blocked)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chats WHERE jid IN (SELECT jid FROM blocked)`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.blocked = set
	s.mu.Unlock()
	return nil
}

// Blocked informa si un chat está excluido.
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

// UpsertChat crea o actualiza un chat. Un nombre vacío no pisa el existente
// y last_msg_at solo avanza.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	if s.Blocked(c.JID) {
		return nil
	}
	return upsertChat(ctx, s.db, c)
}

// UpsertContact crea o actualiza un contacto. Los campos vacíos no pisan.
func (s *Store) UpsertContact(ctx context.Context, c Contact) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO contacts (jid, push_name, full_name, phone) VALUES (?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
  push_name = CASE WHEN excluded.push_name <> '' THEN excluded.push_name ELSE contacts.push_name END,
  full_name = CASE WHEN excluded.full_name <> '' THEN excluded.full_name ELSE contacts.full_name END,
  phone     = CASE WHEN excluded.phone     <> '' THEN excluded.phone     ELSE contacts.phone     END`,
		c.JID, c.PushName, c.FullName, c.Phone)
	return err
}

// UpsertMessages guarda mensajes en una transacción. Crea el chat si falta
// y avanza su last_msg_at. Si el mensaje ya existe, actualiza el texto.
// Los mensajes de chats excluidos se descartan en silencio.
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
			return fmt.Errorf("mensaje sin id o sin chat")
		}
		isGroup := strings.HasSuffix(m.ChatJID, "@g.us")
		if err := upsertChat(ctx, tx, Chat{JID: m.ChatJID, IsGroup: isGroup, LastMsgAt: m.TS}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO messages (id, chat_jid, sender_jid, from_me, ts, text, kind) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chat_jid, id) DO UPDATE SET text = excluded.text, kind = excluded.kind`,
			m.ID, m.ChatJID, m.SenderJID, m.FromMe, unix(m.TS), m.Text, m.Kind); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateMessageText aplica una edición a un mensaje existente.
func (s *Store) UpdateMessageText(ctx context.Context, chatJID, id, text string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET text = ? WHERE chat_jid = ? AND id = ?`, text, chatJID, id)
	return err
}

// DeleteMessage borra un mensaje (por ejemplo, cuando el remitente lo eliminó).
func (s *Store) DeleteMessage(ctx context.Context, chatJID, id string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM messages WHERE chat_jid = ? AND id = ?`, chatJID, id)
	return err
}

// chatNameExpr es el nombre visible de un chat: el propio o el del contacto.
const chatNameExpr = `COALESCE(NULLIF(c.name, ''), NULLIF(ct.full_name, ''), NULLIF(ct.push_name, ''), '')`

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

// ListChats lista chats por actividad reciente. query filtra por nombre o JID.
func (s *Store) ListChats(ctx context.Context, query string, limit int) ([]Chat, error) {
	q := `SELECT c.jid, ` + chatNameExpr + `, c.is_group, c.last_msg_at
FROM chats c LEFT JOIN contacts ct ON ct.jid = c.jid
WHERE c.jid NOT IN (SELECT jid FROM blocked)`
	var args []any
	if query = strings.TrimSpace(query); query != "" {
		p := likePattern(query)
		q += ` AND (` + chatNameExpr + ` LIKE ? ESCAPE '\' OR c.jid LIKE ? ESCAPE '\')`
		args = append(args, p, p)
	}
	q += ` ORDER BY c.last_msg_at DESC, c.jid LIMIT ?`
	args = append(args, ClampLimit(limit))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		var last int64
		if err := rows.Scan(&c.JID, &c.Name, &c.IsGroup, &last); err != nil {
			return nil, err
		}
		c.LastMsgAt = fromUnix(last)
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetChat busca un chat por JID exacto.
func (s *Store) GetChat(ctx context.Context, jid string) (Chat, bool, error) {
	var c Chat
	var last int64
	err := s.db.QueryRowContext(ctx, `SELECT c.jid, `+chatNameExpr+`, c.is_group, c.last_msg_at
FROM chats c LEFT JOIN contacts ct ON ct.jid = c.jid
WHERE c.jid = ? AND c.jid NOT IN (SELECT jid FROM blocked)`, jid).
		Scan(&c.JID, &c.Name, &c.IsGroup, &last)
	if err == sql.ErrNoRows {
		return Chat{}, false, nil
	}
	if err != nil {
		return Chat{}, false, err
	}
	c.LastMsgAt = fromUnix(last)
	return c, true, nil
}

const messageSelect = `SELECT m.id, m.chat_jid, ` + chatNameExpr + `, m.sender_jid,
  COALESCE(NULLIF(sc.full_name, ''), NULLIF(sc.push_name, ''), ''), m.from_me, m.ts, m.text, m.kind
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
		if err := rows.Scan(&m.ID, &m.ChatJID, &m.ChatName, &m.SenderJID, &m.SenderName, &m.FromMe, &ts, &m.Text, &m.Kind); err != nil {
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

// GetMessages devuelve los últimos `limit` mensajes del chat dentro del
// rango [since, until], en orden cronológico. Los tiempos cero no filtran.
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

// ftsQuery convierte texto libre en una consulta FTS5 segura: cada palabra
// va entre comillas (sin operadores) y con prefijo. Devuelve "" si no hay
// nada buscable.
func ftsQuery(q string) string {
	var parts []string
	for _, w := range strings.Fields(q) {
		w = strings.ReplaceAll(w, `"`, `""`)
		parts = append(parts, `"`+w+`"*`)
	}
	return strings.Join(parts, " ")
}

// SearchMessages busca por texto completo, más recientes primero.
// chatJID vacío busca en todos los chats.
func (s *Store) SearchMessages(ctx context.Context, query, chatJID string, since time.Time, limit int) ([]Message, error) {
	fq := ftsQuery(query)
	if fq == "" {
		return nil, fmt.Errorf("la búsqueda está vacía")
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

// SearchContacts busca contactos por nombre, teléfono o JID.
func (s *Store) SearchContacts(ctx context.Context, query string, limit int) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("la búsqueda está vacía")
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

// GetContact busca un contacto por JID exacto.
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
