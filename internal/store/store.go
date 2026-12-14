// Package store is the single source of truth for WhatsApp history.
//
// One process owns the database file and every caller goes through this
// package. Splitting reads and writes across two processes lets them disagree,
// which is a class of bug that simply cannot occur with a single owner.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite" // pure Go driver, so the binary cross-compiles
)

func init() {
	if err := sqlite.RegisterDeterministicScalarFunction("fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if len(args) == 0 || args[0] == nil {
			return nil, nil
		}
		var s string
		switch v := args[0].(type) {
		case string:
			s = v
		case []byte:
			s = string(v)
		default:
			s = fmt.Sprint(v)
		}
		return foldText(s), nil
	}); err != nil {
		panic(fmt.Errorf("register fold function: %w", err))
	}
}

func foldText(s string) string {
	decomposed := norm.NFD.String(s)
	var b strings.Builder
	b.Grow(len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func likePattern(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(raw) + "%"
}

type queryExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Store owns the message database.
type Store struct {
	db      *sql.DB
	rdb     *sql.DB
	w       queryExecer
	r       queryExecer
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
	Transcript string    `json:"transcript,omitempty"`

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
	arrival           int64
	mentionJIDs       string
	quotedMentionJIDs string
	pollOptions       string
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
	LinkedJID    string `json:"linked_jid,omitempty"`
	JID          string `json:"jid"`
	PushName     string `json:"push_name,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
	FullName     string `json:"full_name,omitempty"`
}

// Open opens the database at path, creating it and its parent directory if
// needed, and applies the schema.
func Open(path string) (*Store, error) {
	isMem := path == ":memory:" || strings.HasPrefix(path, ":memory:")
	if !isMem {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create data directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)")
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

	var rdb *sql.DB
	if isMem {
		rdb = db
	} else {
		rdb, err = sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)")
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("open read database: %w", err)
		}
		rdb.SetMaxOpenConns(4)
		if err := rdb.Ping(); err != nil {
			rdb.Close()
			db.Close()
			return nil, fmt.Errorf("ping read database: %w", err)
		}
	}

	return &Store{db: db, rdb: rdb, w: db, r: rdb}, nil
}

func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// migrate brings a database made by an older version up to the current
// schema. CREATE TABLE IF NOT EXISTS leaves an existing table as it was, so a
// column added since has to be added here.
func migrate(db *sql.DB) error {
	have, err := tableColumns(db, "messages")
	if err != nil {
		return err
	}

	for _, col := range []struct{ name, def string }{
		{"edited_at", "INTEGER NOT NULL DEFAULT 0"},
		{"pending_edit", "INTEGER NOT NULL DEFAULT 0"},
		{"mentions", "TEXT NOT NULL DEFAULT ''"},
		{"view_once", "INTEGER NOT NULL DEFAULT 0"},
		{"poll_options", "TEXT NOT NULL DEFAULT ''"},
		{"quoted_text", "TEXT NOT NULL DEFAULT ''"},
		{"stt_pending", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if have[col.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
			return err
		}
	}

	var userVersion int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
		return err
	}
	ftsCols, err := tableColumns(db, "messages_fts")
	if err != nil {
		return err
	}
	if !ftsCols["filename"] || userVersion < 2 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`
			DROP TRIGGER IF EXISTS messages_fts_insert;
			DROP TRIGGER IF EXISTS messages_fts_delete;
			DROP TRIGGER IF EXISTS messages_fts_update;
			DROP TABLE IF EXISTS messages_fts;
		` + ftsSchema + `
			INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
			PRAGMA user_version = 2;
		`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	_, err = db.Exec(reconcileSchema)
	return err
}

// Close releases the database.
func (s *Store) Close() error {
	var err error
	if s.rdb != nil && s.rdb != s.db {
		err = s.rdb.Close()
	}
	if s.db != nil {
		_, _ = s.db.Exec(`PRAGMA optimize`)
		err = errors.Join(err, s.db.Close())
	}
	return err
}

// Batch runs fn inside a single write transaction. Nested calls reuse the
// enclosing transaction.
func (s *Store) Batch(ctx context.Context, fn func(tx *Store) error) error {
	if s.w != s.db {
		return fn(s)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txStore := &Store{
		db:      s.db,
		rdb:     s.rdb,
		w:       tx,
		r:       tx,
		allowed: s.allowed,
	}
	if err := fn(txStore); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// UpsertChat records a chat, keeping the newest last-message time.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	_, err := s.w.ExecContext(ctx, `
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
	_, err := s.w.ExecContext(ctx, `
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
	MediaURL       string
	MediaKey       []byte
	FileSHA256     []byte
	FileEncSHA     []byte
	FileLength     uint64
	MediaPath      string
	QuotedFallback string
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
	if m.ViewOnce {
		m.MediaPath = ""
		m.Transcript = ""
		m.MediaType = ""
		m.Filename = ""
		m.MediaURL = ""
		m.MediaKey = nil
		m.FileSHA256 = nil
		m.FileEncSHA = nil
		m.FileLength = 0
	}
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

	_, err := s.w.ExecContext(ctx, `
		INSERT INTO messages (
			id, chat_jid, sender_jid, content, timestamp, is_from_me, msg_type,
			quoted_id, quoted_text, media_type, filename, media_url, media_key, file_sha256,
			file_enc_sha256, file_length, media_path, transcript, mentions,
			view_once, poll_options
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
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
			quoted_text = CASE WHEN messages.deleted = 0 AND messages.quoted_text = '' THEN excluded.quoted_text ELSE messages.quoted_text END,
			view_once  = MAX(messages.view_once, excluded.view_once),
			poll_options = CASE WHEN messages.deleted = 0 AND messages.poll_options = '' THEN excluded.poll_options ELSE messages.poll_options END,
			`+strings.Join([]string{fill("media_type"), fill("filename"), fill("media_url"), fill("media_key"),
		fill("file_sha256"), fill("file_enc_sha256"), fill("file_length")}, ",\n\t\t\t")+`,
			media_path = CASE
				WHEN excluded.view_once = 1 THEN ''
				WHEN messages.deleted = 0 AND messages.view_once = 0 AND excluded.media_path <> '' THEN excluded.media_path
				ELSE messages.media_path END,
			transcript = CASE
				WHEN excluded.view_once = 1 THEN ''
				WHEN messages.deleted = 0 AND messages.view_once = 0 AND excluded.transcript <> '' THEN excluded.transcript
				ELSE messages.transcript END,
			stt_pending = CASE
				WHEN excluded.view_once = 1 OR messages.deleted = 1 OR messages.view_once = 1 THEN 0
				ELSE messages.stt_pending END`,
		m.ID, m.ChatJID, m.SenderJID, m.Content, m.Timestamp.Unix(), m.IsFromMe,
		m.MsgType, m.QuotedID, m.QuotedFallback, m.MediaType, m.Filename, m.MediaURL, m.MediaKey,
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
	COALESCE(CASE WHEN COALESCE(c.is_group, cp_c.is_group, 0) = 1 THEN NULLIF(c.name, '') END,
	         NULLIF(cc.full_name, ''), NULLIF(cp_cc.full_name, ''),
	         NULLIF(cc.business_name, ''), NULLIF(cp_cc.business_name, ''),
	         NULLIF(c.name, ''), NULLIF(cp_c.name, ''),
	         NULLIF(cc.push_name, ''), NULLIF(cp_cc.push_name, ''), ''),
	m.sender_jid,
	COALESCE(NULLIF(ct.full_name, ''), NULLIF(cp_ct.full_name, ''),
	         NULLIF(ct.business_name, ''), NULLIF(cp_ct.business_name, ''),
	         NULLIF(ct.push_name, ''), NULLIF(cp_ct.push_name, ''), ''),
	m.content, m.timestamp, m.is_from_me, m.msg_type, m.media_type, m.filename, m.transcript,
	m.edited_at > 0, m.quoted_id,
	CASE
		WHEN q.id IS NOT NULL THEN CASE
			WHEN q.deleted = 1 THEN '[deleted]'
			WHEN length(COALESCE(NULLIF(q.transcript, ''), q.content)) > 200 THEN substr(COALESCE(NULLIF(q.transcript, ''), q.content), 1, 200) || '…'
			ELSE COALESCE(NULLIF(q.transcript, ''), q.content) END
		WHEN qp.id IS NOT NULL THEN CASE
			WHEN qp.deleted = 1 THEN '[deleted]'
			WHEN length(COALESCE(NULLIF(qp.transcript, ''), qp.content)) > 200 THEN substr(COALESCE(NULLIF(qp.transcript, ''), qp.content), 1, 200) || '…'
			ELSE COALESCE(NULLIF(qp.transcript, ''), qp.content) END
		WHEN length(m.quoted_text) > 200 THEN substr(m.quoted_text, 1, 200) || '…'
		ELSE m.quoted_text END,
	m.view_once = 1, m.mentions,
	CASE
		WHEN q.id IS NOT NULL THEN q.mentions
		WHEN qp.id IS NOT NULL THEN qp.mentions
		ELSE '' END,
	m.poll_options, m.rowid`

func (s *Store) messageJoins(args *[]any) string {
	return `
	LEFT JOIN chat_peers cp_chat ON cp_chat.jid = m.chat_jid AND ` + s.scopeSQL("cp_chat.peer", args) + `
	LEFT JOIN chats c ON c.jid = m.chat_jid
	LEFT JOIN chats cp_c ON cp_c.jid = cp_chat.peer
	LEFT JOIN contacts cc ON cc.jid = m.chat_jid
	LEFT JOIN contacts cp_cc ON cp_cc.jid = cp_chat.peer
	LEFT JOIN chat_peers cp_sender ON cp_sender.jid = m.sender_jid
	LEFT JOIN contacts ct ON ct.jid = m.sender_jid
	LEFT JOIN contacts cp_ct ON cp_ct.jid = cp_sender.peer
	LEFT JOIN messages q ON m.quoted_id <> '' AND q.chat_jid = m.chat_jid AND q.id = m.quoted_id
	LEFT JOIN messages qp ON m.quoted_id <> '' AND q.id IS NULL AND cp_chat.peer IS NOT NULL AND qp.chat_jid = cp_chat.peer AND qp.id = m.quoted_id`
}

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
			&m.MediaType, &m.Filename, &m.Transcript, &m.Edited, &m.QuotedID, &m.QuotedText,
			&m.ViewOnce, &m.mentionJIDs, &m.quotedMentionJIDs, &m.pollOptions, &m.arrival}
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

// SearchContacts looks in the contact table, merging verified PN/LID pairs.
func (s *Store) SearchContacts(ctx context.Context, query string, limit int) ([]Contact, bool, error) {
	return s.SearchContactsPage(ctx, query, limit, 0)
}

// SearchContactsPage looks in the contact table with offset paging, merging
// verified PN/LID pairs.
func (s *Store) SearchContactsPage(ctx context.Context, query string, limit, offset int) ([]Contact, bool, error) {
	var args []any
	allowedPN := s.scopeSQL("pn", &args)
	allowedLID := s.scopeSQL("lid", &args)
	allowed := s.scopeSQL("ct.jid", &args)
	q := `WITH pairs AS MATERIALIZED (
		SELECT pn, lid FROM verified_links WHERE ` + allowedPN + ` AND ` + allowedLID + `
	), merged AS (
		SELECT coalesce(p.lid, l.lid, ct.jid) AS canonical,
		       coalesce(p.pn, l.pn, '') AS linked,
		       ct.push_name, ct.business_name, ct.full_name
		FROM contacts ct
		LEFT JOIN pairs p ON ct.jid = p.pn
		LEFT JOIN pairs l ON ct.jid = l.lid
		WHERE ct.jid NOT LIKE '%@g.us' AND ` + allowed + `
	)
	SELECT canonical, linked,
	       coalesce(nullif(max(push_name), ''), ''),
	       coalesce(nullif(max(business_name), ''), ''),
	       coalesce(nullif(max(full_name), ''), '')
	FROM merged
	GROUP BY canonical, linked`
	if query != "" {
		like := likePattern(foldText(query))
		q += ` HAVING max(fold(push_name) LIKE ? ESCAPE '\' OR fold(business_name) LIKE ? ESCAPE '\' OR fold(full_name) LIKE ? ESCAPE '\' OR fold(canonical) LIKE ? ESCAPE '\' OR fold(linked) LIKE ? ESCAPE '\')`
		args = append(args, like, like, like, like, like)
	}
	limit = clampLimit(limit)
	q += ` ORDER BY (coalesce(nullif(max(full_name), ''), '') = '') ASC,
	                fold(coalesce(nullif(max(full_name), ''), '')),
	                fold(coalesce(nullif(max(business_name), ''), '')),
	                fold(coalesce(nullif(max(push_name), ''), '')),
	                canonical
	       LIMIT ? OFFSET ?`
	rows, err := s.r.QueryContext(ctx, q, append(args, limit+1, max(offset, 0))...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []Contact
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.JID, &c.LinkedJID, &c.PushName, &c.BusinessName, &c.FullName); err != nil {
			return nil, false, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out[:min(limit, len(out))], len(out) > limit, nil
}

// Counts reports how much history is stored, for the session health tool.
// Verified PN/LID conversation pairs are counted once, matching ListChats.
func (s *Store) Counts(ctx context.Context) (chats, messages int64, err error) {
	var args []any
	allowedPN := s.scopeSQL("pn", &args)
	allowedLID := s.scopeSQL("lid", &args)
	chatsAllowed := s.scopeSQL("c.jid", &args)
	messagesAllowed := s.scopeSQL("m.chat_jid", &args)
	err = s.r.QueryRowContext(ctx, `WITH pairs AS MATERIALIZED (
		SELECT pn, lid FROM verified_links WHERE `+allowedPN+` AND `+allowedLID+`
	)
	SELECT (SELECT COUNT(DISTINCT coalesce(p.lid, l.lid, c.jid))
	        FROM chats c
	        LEFT JOIN pairs p ON c.jid = p.pn
	        LEFT JOIN pairs l ON c.jid = l.lid
	        WHERE `+chatsAllowed+`),
	       (SELECT COUNT(*) FROM messages m WHERE `+visible+` AND `+messagesAllowed+`)`, args...).Scan(&chats, &messages)
	return
}

// ftsQuery turns free text into a safe FTS5 MATCH expression.
//
// FTS5 treats characters like ", *, ^, (, ) and NEAR as syntax, so raw user
// text is a syntax error waiting to happen. Double-quoted spans become exact
// FTS5 phrases; remaining words are quoted as literals, and all terms are
// ANDed. A trailing * outside quotes is kept as an FTS5 prefix wildcard when
// the stem is non-empty.
func ftsQuery(raw string) string {
	var terms []string
	i := 0
	for i < len(raw) {
		for i < len(raw) && isASCIISpace(raw[i]) {
			i++
		}
		if i >= len(raw) {
			break
		}
		if raw[i] == '"' {
			if end := strings.IndexByte(raw[i+1:], '"'); end >= 0 {
				phrase := strings.TrimSpace(raw[i+1 : i+1+end])
				i += end + 2
				prefix := false
				for i < len(raw) && raw[i] == '*' {
					prefix = true
					i++
				}
				if phrase != "" {
					if prefix {
						terms = append(terms, `"`+phrase+`"*`)
					} else {
						terms = append(terms, `"`+phrase+`"`)
					}
				}
				continue
			}
		}
		start := i
		for i < len(raw) && !isASCIISpace(raw[i]) {
			if raw[i] == '"' && i > start && strings.IndexByte(raw[i+1:], '"') >= 0 {
				break
			}
			i++
		}
		f := raw[start:i]
		stem := strings.TrimRight(f, "*")
		if len(stem) < len(f) && stem != "" {
			escaped := strings.ReplaceAll(stem, `"`, `""`)
			terms = append(terms, `"`+escaped+`"*`)
		} else {
			escaped := strings.ReplaceAll(f, `"`, `""`)
			terms = append(terms, `"`+escaped+`"`)
		}
	}
	return strings.Join(terms, " AND ")
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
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
	ChatJID    string
	MediaType  string
	MediaURL   string
	MediaKey   []byte
	FileSHA256 []byte
	FileEncSHA []byte
	FileLength uint64
	Filename   string
	MediaPath  string
}

// GetMedia returns the attachment metadata stored with a message. For direct
// chats with a verified PN/LID link (both within the allowlist), it falls back
// to the linked address if the message was recorded there.
func (s *Store) GetMedia(ctx context.Context, chatJID, messageID string) (Media, error) {
	if !s.Allows(chatJID) {
		return Media{}, ErrDenied
	}
	m, err := s.getMediaExact(ctx, chatJID, messageID)
	if !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	if other, lerr := s.LinkedChat(ctx, chatJID); lerr == nil && other != "" {
		m, err = s.getMediaExact(ctx, other, messageID)
		if !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
	}
	return Media{}, fmt.Errorf("no message %s in chat %s", messageID, chatJID)
}

func (s *Store) getMediaExact(ctx context.Context, chatJID, messageID string) (Media, error) {
	var m Media
	var viewOnce bool
	err := s.r.QueryRowContext(ctx, `
		SELECT media_type, media_url, media_key, file_sha256, file_enc_sha256,
		       file_length, filename, media_path, view_once
		FROM messages WHERE chat_jid = ? AND id = ? AND deleted = 0`, chatJID, messageID).
		Scan(&m.MediaType, &m.MediaURL, &m.MediaKey, &m.FileSHA256, &m.FileEncSHA,
			&m.FileLength, &m.Filename, &m.MediaPath, &viewOnce)
	if err != nil {
		return Media{}, err
	}
	if viewOnce {
		return Media{}, fmt.Errorf("message %s was sent to be viewed once; its attachment is not kept", messageID)
	}
	m.ChatJID = chatJID
	return m, nil
}

// SetTranscript records a voice note's transcription on an existing non-deleted,
// non-view-once message and clears any pending transcription flag.
func (s *Store) SetTranscript(ctx context.Context, chatJID, messageID, text string) error {
	_, err := s.w.ExecContext(ctx,
		`UPDATE messages SET transcript=?, stt_pending=0 WHERE chat_jid=? AND id=? AND deleted=0 AND view_once=0`,
		text, chatJID, messageID)
	return err
}

// MarkTranscriptionPending marks a stored voice note for background
// transcription so restarts or queue saturation do not permanently drop it.
func (s *Store) MarkTranscriptionPending(ctx context.Context, chatJID, messageID string) error {
	_, err := s.w.ExecContext(ctx,
		`UPDATE messages SET stt_pending=1
		 WHERE chat_jid=? AND id=? AND deleted=0 AND view_once=0 AND transcript=''`,
		chatJID, messageID)
	return err
}

// ClearTranscriptionPending clears the pending transcription flag (e.g. after a
// permanent failure or oversized audio).
func (s *Store) ClearTranscriptionPending(ctx context.Context, chatJID, messageID string) error {
	_, err := s.w.ExecContext(ctx,
		`UPDATE messages SET stt_pending=0 WHERE chat_jid=? AND id=?`,
		chatJID, messageID)
	return err
}

// PendingAudio is a stored voice note waiting for background transcription.
type PendingAudio struct {
	ChatJID   string
	MessageID string
	Media
}

// PendingTranscriptions returns stored voice notes still marked stt_pending,
// newest first.
func (s *Store) PendingTranscriptions(ctx context.Context, limit int) ([]PendingAudio, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := s.r.QueryContext(ctx, `
		SELECT chat_jid, id, media_type, media_url, media_key, file_sha256, file_enc_sha256,
		       file_length, filename, media_path
		FROM messages
		WHERE stt_pending = 1 AND deleted = 0 AND view_once = 0 AND transcript = ''
		ORDER BY timestamp DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingAudio
	for rows.Next() {
		var p PendingAudio
		if err := rows.Scan(&p.ChatJID, &p.MessageID, &p.MediaType, &p.MediaURL, &p.MediaKey,
			&p.FileSHA256, &p.FileEncSHA, &p.FileLength, &p.Filename, &p.MediaPath); err != nil {
			return nil, err
		}
		p.Media.ChatJID = p.ChatJID
		out = append(out, p)
	}
	return out, rows.Err()
}

// ClearMediaPath clears cached media_path references to path.
func (s *Store) ClearMediaPath(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	_, err := s.w.ExecContext(ctx, `UPDATE messages SET media_path='' WHERE media_path=?`, path)
	return err
}

// SetMediaPath records where a downloaded attachment landed, so a second
// request returns the existing file instead of downloading it again.
func (s *Store) SetMediaPath(ctx context.Context, chatJID, messageID, path string) error {
	res, err := s.w.ExecContext(ctx,
		`UPDATE messages SET media_path=? WHERE chat_jid=? AND id=? AND deleted=0 AND view_once=0`, path, chatJID, messageID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("attachment is no longer available")
	}
	return nil
}
