// Package store is the single source of truth for WhatsApp history.
//
// One process owns the database file and every caller goes through this
// package. Splitting reads and writes across two processes lets them disagree,
// which is a class of bug that simply cannot occur with a single owner.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure Go driver, so the binary cross-compiles
)

// Store owns the message database.
type Store struct {
	db      *sql.DB
	allowed []string
}

// Message is a single row joined with the names we can resolve for it.
type Message struct {
	ID         string    `json:"id"`
	ChatJID    string    `json:"chat_jid"`
	ChatName   string    `json:"chat_name,omitempty"`
	SenderJID  string    `json:"sender_jid,omitempty"`
	SenderName string    `json:"sender_name,omitempty"`
	Content    string    `json:"content"`
	Timestamp  time.Time `json:"timestamp"`
	IsFromMe   bool      `json:"is_from_me"`
	MsgType    string    `json:"type"`
	MediaType  string    `json:"media_type,omitempty"`
	Filename   string    `json:"filename,omitempty"`

	// Edited is true when the text shown is the sender's correction rather
	// than what they first wrote.
	Edited bool `json:"edited,omitempty"`

	// QuotedID is the message this one replies to, and QuotedText the start
	// of it, when that message is stored. Without them a reply like "yes,
	// that one" says nothing about what it answers.
	QuotedID   string `json:"quoted_id,omitempty"`
	QuotedText string `json:"quoted_text,omitempty"`

	// Reactions is filled only when the caller asked for them.
	Reactions []Reaction `json:"reactions,omitempty"`

	// ViewOnce marks a photo, video or voice note sent to be seen once. Its
	// attachment is not kept, so it cannot be downloaded.
	ViewOnce bool `json:"view_once,omitempty"`

	// Mentions are the people the message @-mentions. WhatsApp writes a
	// mention as a bare number, which in a group is usually an anonymous
	// LID rather than a phone number; reads replace it in the text with the
	// person's name where one is known.
	Mentions []Mention `json:"mentions,omitempty"`

	// Poll is set on a poll: its options and who chose each.
	Poll *Poll `json:"poll,omitempty"`

	// Snippet is populated by Search only. It shows the matched terms in
	// context, so the model does not have to pull whole messages to see why
	// something matched.
	Snippet string `json:"snippet,omitempty"`

	// The stored forms of Mentions and Poll, read by decorate.
	arrival     int64
	mentionJIDs string
	pollOptions string
}

// Chat is a conversation, direct or group.
type Chat struct {
	LinkedJID string    `json:"linked_jid,omitempty"`
	JID       string    `json:"jid"`
	Name      string    `json:"name"`
	IsGroup   bool      `json:"is_group"`
	LastSeen  time.Time `json:"last_message_time"`
}

// Contact is a person, resolved from push names and the address book.
type Contact struct {
	JID          string `json:"jid"`
	PushName     string `json:"push_name,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
	FullName     string `json:"full_name,omitempty"`
}

// Open opens the database at path, creating it and its parent directory if
// needed, and applies the schema.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// SQLite takes a write lock per connection. More than one writer produces
	// SQLITE_BUSY under concurrent history sync, so serialize writes here.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade schema: %w", err)
	}

	return &Store{db: db}, nil
}

// migrate brings a database made by an older version up to the current
// schema. CREATE TABLE IF NOT EXISTS leaves an existing table as it was, so a
// column added since has to be added here.
func migrate(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('messages')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, col := range []struct{ name, def string }{
		{"edited_at", "INTEGER NOT NULL DEFAULT 0"},
		{"pending_edit", "INTEGER NOT NULL DEFAULT 0"},
		{"mentions", "TEXT NOT NULL DEFAULT ''"},
		{"view_once", "INTEGER NOT NULL DEFAULT 0"},
		{"poll_options", "TEXT NOT NULL DEFAULT ''"},
	} {
		if have[col.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
			return err
		}
	}
	_, err = db.Exec(reconcileSchema)
	return err
}

// Close releases the database.
func (s *Store) Close() error { return s.db.Close() }

// UpsertChat records a chat, keeping the newest last-message time.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chats (jid, name, is_group, last_message_time)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name              = CASE WHEN excluded.name <> '' THEN excluded.name ELSE chats.name END,
			is_group          = excluded.is_group,
			last_message_time = MAX(chats.last_message_time, excluded.last_message_time)`,
		c.JID, c.Name, c.IsGroup, c.LastSeen.Unix())
	return err
}

// UpsertContact records a contact. Empty fields never overwrite known ones,
// because push names arrive piecemeal and a later blank must not erase a name.
func (s *Store) UpsertContact(ctx context.Context, c Contact) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contacts (jid, push_name, business_name, full_name)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			push_name     = CASE WHEN excluded.push_name     <> '' THEN excluded.push_name     ELSE contacts.push_name     END,
			business_name = CASE WHEN excluded.business_name <> '' THEN excluded.business_name ELSE contacts.business_name END,
			full_name     = CASE WHEN excluded.full_name     <> '' THEN excluded.full_name     ELSE contacts.full_name     END`,
		c.JID, c.PushName, c.BusinessName, c.FullName)
	return err
}

// StoredMessage is what the WhatsApp layer hands in for persistence.
type StoredMessage struct {
	Message
	// MediaURL holds WhatsApp's direct path for the attachment, the part of
	// the address whatsmeow needs to fetch it. Older rows hold the full URL.
	MediaURL   string
	MediaKey   []byte
	FileSHA256 []byte
	FileEncSHA []byte
	FileLength uint64
	MediaPath  string
	Transcript string
	// MentionJIDs are the JIDs the message @-mentions.
	MentionJIDs []string
	// PollOptions are a poll's option names, in order.
	PollOptions []string
}

// UpsertMessage records a message. Re-delivery of the same ID updates rather
// than duplicating, which matters because history sync and live events overlap.
//
// Edits and deletions are stored against the original id, and history sync
// does not promise they arrive after it. So a redelivered original must not
// undo either one:
//
//   - On an edited row the text stays the correction.
//   - On a deleted row nothing comes back, so the text and the attachment stay
//     gone.
//   - A row that an edit or a deletion created before the original arrived
//     takes the original's details, and its earlier timestamp, from it.
//   - A view-once message has no attachment, whichever copy arrives first.
//   - A poll keeps the options it was first stored with, which may have had
//     options added since.
func (s *Store) UpsertMessage(ctx context.Context, m StoredMessage) error {
	// The attachment is filled in once, by the first copy that has one. A
	// copy marked view-once carries none, and takes away what an unmarked
	// copy left.
	fill := func(col string) string {
		return col + ` = CASE
				WHEN excluded.view_once = 1 THEN excluded.` + col + `
				WHEN messages.deleted = 0 AND messages.view_once = 0 AND messages.media_type = '' THEN excluded.` + col + `
				ELSE messages.` + col + ` END`
	}
	pollOptions := ""
	if len(m.PollOptions) > 0 {
		b, err := json.Marshal(m.PollOptions)
		if err != nil {
			return err
		}
		pollOptions = string(b)
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (
			id, chat_jid, sender_jid, content, timestamp, is_from_me, msg_type,
			quoted_id, media_type, filename, media_url, media_key, file_sha256,
			file_enc_sha256, file_length, media_path, transcript, mentions,
			view_once, poll_options
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(chat_jid, id) DO UPDATE SET
			pending_edit = 0,
			content = CASE
				WHEN messages.deleted = 1 OR messages.edited_at > 0 THEN messages.content
				WHEN excluded.content <> '' THEN excluded.content
				ELSE messages.content END,
			mentions = CASE
				WHEN messages.deleted = 1 OR messages.edited_at > 0 THEN messages.mentions
				WHEN excluded.mentions <> '' THEN excluded.mentions
				ELSE messages.mentions END,
			timestamp = CASE
				WHEN excluded.timestamp > 0 AND excluded.timestamp < messages.timestamp THEN excluded.timestamp
				ELSE messages.timestamp END,
			sender_jid = CASE WHEN messages.sender_jid = '' THEN excluded.sender_jid ELSE messages.sender_jid END,
			msg_type   = CASE WHEN messages.deleted = 0 AND excluded.msg_type  <> '' THEN excluded.msg_type  ELSE messages.msg_type  END,
			quoted_id  = CASE WHEN messages.deleted = 0 AND excluded.quoted_id <> '' THEN excluded.quoted_id ELSE messages.quoted_id END,
			view_once  = MAX(messages.view_once, excluded.view_once),
			poll_options = CASE WHEN messages.deleted = 0 AND messages.poll_options = '' THEN excluded.poll_options ELSE messages.poll_options END,
			`+strings.Join([]string{fill("media_type"), fill("filename"), fill("media_url"), fill("media_key"),
		fill("file_sha256"), fill("file_enc_sha256"), fill("file_length")}, ",\n\t\t\t")+`,
			media_path = CASE WHEN messages.deleted = 0 AND excluded.media_path <> '' THEN excluded.media_path ELSE messages.media_path END,
			transcript = CASE WHEN messages.deleted = 0 AND excluded.transcript <> '' THEN excluded.transcript ELSE messages.transcript END`,
		m.ID, m.ChatJID, m.SenderJID, m.Content, m.Timestamp.Unix(), m.IsFromMe,
		m.MsgType, m.QuotedID, m.MediaType, m.Filename, m.MediaURL, m.MediaKey,
		m.FileSHA256, m.FileEncSHA, m.FileLength, m.MediaPath, m.Transcript,
		strings.Join(m.MentionJIDs, " "), m.ViewOnce, pollOptions)
	return err
}

// messageColumns and messageJoins are the shared projection. Names prefer the
// address book, then the business name, then the push name.
//
// quoted_text is cut to 200 characters, enough to recognise the message a
// reply answers without pulling it whole. A deleted original says so rather
// than showing nothing, which would read as a reply to an empty message.
const messageColumns = `
	m.id, m.chat_jid,
	COALESCE(NULLIF(c.name, ''), NULLIF(cc.full_name, ''), NULLIF(cc.business_name, ''), NULLIF(cc.push_name, ''), ''),
	m.sender_jid,
	COALESCE(NULLIF(ct.full_name, ''), NULLIF(ct.business_name, ''), NULLIF(ct.push_name, ''), ''),
	m.content, m.timestamp, m.is_from_me, m.msg_type, m.media_type, m.filename,
	m.edited_at > 0, m.quoted_id,
	COALESCE(CASE
		WHEN q.deleted = 1 THEN '[deleted]'
		WHEN length(q.content) > 200 THEN substr(q.content, 1, 200) || '…'
		ELSE q.content END, ''),
	m.view_once = 1, m.mentions, m.poll_options, m.rowid`

const messageJoins = `
	LEFT JOIN chats    c  ON c.jid  = m.chat_jid
	LEFT JOIN contacts cc ON cc.jid = m.chat_jid
	LEFT JOIN contacts ct ON ct.jid = m.sender_jid
	LEFT JOIN messages q  ON m.quoted_id <> '' AND q.chat_jid = m.chat_jid AND q.id = m.quoted_id`

// visible is what every read filters on. Deleted messages are gone, as they
// are on the phone. Reactions now live in their own table; rows typed
// reaction were written by older versions, carry no link to the message they
// reacted to, and would read as a stray emoji.
const visible = `m.deleted = 0 AND m.msg_type <> 'reaction'`

// scanMessages reads rows of messageColumns, plus the search snippet when
// withSnippet is set.
func scanMessages(rows *sql.Rows, withSnippet bool) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var ts int64
		dest := []any{&m.ID, &m.ChatJID, &m.ChatName, &m.SenderJID,
			&m.SenderName, &m.Content, &ts, &m.IsFromMe, &m.MsgType,
			&m.MediaType, &m.Filename, &m.Edited, &m.QuotedID, &m.QuotedText,
			&m.ViewOnce, &m.mentionJIDs, &m.pollOptions, &m.arrival}
		if withSnippet {
			dest = append(dest, &m.Snippet)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		m.Timestamp = time.Unix(ts, 0).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchContacts looks in the contact table, not in chat names.
func (s *Store) SearchContacts(ctx context.Context, query string, limit int) ([]Contact, error) {
	like := "%" + query + "%"
	args := []any{like, like, like, like}
	allowed := s.scopeSQL("jid", &args)
	rows, err := s.db.QueryContext(ctx, `
		SELECT jid, push_name, business_name, full_name
		FROM contacts
		WHERE (push_name LIKE ? COLLATE NOCASE
		    OR business_name LIKE ? COLLATE NOCASE
		    OR full_name LIKE ? COLLATE NOCASE
		    OR jid LIKE ?)
		  AND jid NOT LIKE '%@g.us' AND `+allowed+`
		ORDER BY full_name, push_name
		LIMIT ?`, append(args, clampLimit(limit))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Contact
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.JID, &c.PushName, &c.BusinessName, &c.FullName); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Counts reports how much history is stored, for the session health tool.
func (s *Store) Counts(ctx context.Context) (chats, messages int64, err error) {
	var args []any
	chatsAllowed := s.scopeSQL("jid", &args)
	messagesAllowed := s.scopeSQL("m.chat_jid", &args)
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM chats WHERE `+chatsAllowed+`),
 (SELECT COUNT(*) FROM messages m WHERE `+visible+` AND `+messagesAllowed+`)`, args...).Scan(&chats, &messages)
	return
}

// ftsQuery turns free text into a safe FTS5 MATCH expression.
//
// FTS5 treats characters like ", *, ^, (, ) and NEAR as syntax, so raw user
// text is a syntax error waiting to happen. Every term is quoted, which makes
// it a literal, and the terms are ANDed.
func ftsQuery(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ReplaceAll(f, `"`, `""`)
		quoted = append(quoted, `"`+f+`"`)
	}
	return strings.Join(quoted, " AND ")
}

func clampLimit(n int) int {
	if n <= 0 {
		return 50
	}
	if n > 500 {
		return 500
	}
	return n
}

// Media is everything needed to fetch and decrypt one attachment.
type Media struct {
	MediaType  string
	MediaURL   string
	MediaKey   []byte
	FileSHA256 []byte
	FileEncSHA []byte
	FileLength uint64
	Filename   string
	MediaPath  string
}

// GetMedia returns the attachment metadata stored with a message.
func (s *Store) GetMedia(ctx context.Context, chatJID, messageID string) (Media, error) {
	var m Media
	if !s.Allows(chatJID) {
		return m, ErrDenied
	}
	var viewOnce bool
	err := s.db.QueryRowContext(ctx, `
		SELECT media_type, media_url, media_key, file_sha256, file_enc_sha256,
		       file_length, filename, media_path, view_once
		FROM messages WHERE chat_jid = ? AND id = ? AND deleted = 0`, chatJID, messageID).
		Scan(&m.MediaType, &m.MediaURL, &m.MediaKey, &m.FileSHA256, &m.FileEncSHA,
			&m.FileLength, &m.Filename, &m.MediaPath, &viewOnce)
	if err == sql.ErrNoRows {
		return m, fmt.Errorf("no message %s in chat %s", messageID, chatJID)
	}
	if err == nil && viewOnce {
		return Media{}, fmt.Errorf("message %s was sent to be viewed once; its attachment is not kept", messageID)
	}
	return m, err
}

// SetMediaPath records where a downloaded attachment landed, so a second
// request returns the existing file instead of downloading it again.
func (s *Store) SetMediaPath(ctx context.Context, chatJID, messageID, path string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE messages SET media_path=? WHERE chat_jid=? AND id=? AND deleted=0 AND view_once=0`, path, chatJID, messageID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("attachment is no longer available")
	}
	return nil
}
