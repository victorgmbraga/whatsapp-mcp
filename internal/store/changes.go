package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Edits, deletions, reactions and poll votes are not messages. Each one names an earlier
// message by its id and changes how that message reads. Storing them as rows
// of their own is what made an edit show up as a blank message beside the old
// text, and a deletion as a stray line while the deleted text stayed readable.

// Edit is a sender's correction of a message they sent earlier.
type Edit struct {
	ChatJID string
	// ID is the edited message's id, not the id of the edit itself.
	ID        string
	SenderJID string
	// AltSenderJID is the sender's other address, when known. WhatsApp
	// addresses one person by phone number or by LID, and the original may
	// carry the other form.
	AltSenderJID string
	IsFromMe     bool
	Content      string
	MsgType      string
	// Mentions are the JIDs the corrected text @-mentions.
	Mentions []string
	At       time.Time
}

// ApplyEdit replaces a message's text with its correction.
//
// When several edits arrive, the newest by WhatsApp's own time wins, whatever
// order they come in. An edit of a deleted message changes nothing.
//
// Only the author may edit, as on the phone. Nothing in the protocol stops
// someone else in a group from sending an edit that names another person's
// message, and applying it would put words in that person's mouth. A message
// whose sender is unknown cannot be checked and accepts the edit.
//
// When the original is not stored yet, the edit creates its row, so the
// correction is not lost. The original then fills in the rest when it
// arrives, without replacing the corrected text (see UpsertMessage).
func (s *Store) ApplyEdit(ctx context.Context, e Edit) error {
	at := e.At.UnixMilli()
	if at <= 0 {
		at = 1 // edited_at > 0 is what marks a row edited
	}
	_, err := s.w.ExecContext(ctx, `
		INSERT INTO messages (id, chat_jid, sender_jid, content, timestamp, is_from_me, msg_type, edited_at, mentions, pending_edit)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(chat_jid, id) DO UPDATE SET
			content   = excluded.content,
			mentions  = excluded.mentions,
			edited_at = excluded.edited_at
		WHERE messages.deleted = 0
		  AND excluded.edited_at >= messages.edited_at
		  AND (messages.sender_jid = ''
		       OR messages.sender_jid = excluded.sender_jid
		       OR messages.sender_jid = ?
		       OR messages.sender_jid IN (SELECT peer FROM chat_peers WHERE jid = excluded.sender_jid)
		       OR (messages.is_from_me = 1 AND excluded.is_from_me = 1))`,
		e.ID, e.ChatJID, e.SenderJID, e.Content, e.At.Unix(), e.IsFromMe, e.MsgType, at,
		strings.Join(e.Mentions, " "), e.AltSenderJID)
	return err
}

// MarkDeleted records that a message was deleted for everyone, and returns
// the path of its downloaded attachment, if there was one, for the caller to
// remove.
//
// The message disappears from every read, as it does on the phone, and its
// text, transcript and attachment details are erased rather than hidden. The
// row stays behind as a marker, so a copy of the original arriving later
// through history sync cannot bring it back.
func (s *Store) MarkDeleted(ctx context.Context, chatJID, id string, at time.Time) (string, error) {
	var mediaPath string
	err := s.w.QueryRowContext(ctx,
		`SELECT media_path FROM messages WHERE chat_jid = ? AND id = ?`, chatJID, id).Scan(&mediaPath)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	_, err = s.w.ExecContext(ctx, `
		INSERT INTO messages (id, chat_jid, timestamp, deleted)
		VALUES (?, ?, ?, 1)
		ON CONFLICT(chat_jid, id) DO UPDATE SET
			deleted = 1, pending_edit = 0, stt_pending = 0, content = '', transcript = '', quoted_id = '', quoted_text = '', mentions = '', poll_options = '',
			media_type = '', filename = '', media_url = '', media_key = NULL,
			file_sha256 = NULL, file_enc_sha256 = NULL, file_length = 0, media_path = ''`,
		id, chatJID, at.Unix())
	if err != nil {
		return "", err
	}
	return mediaPath, nil
}

// Reaction is one person's reaction to a message.
type Reaction struct {
	Emoji      string `json:"emoji"`
	SenderJID  string `json:"sender_jid,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	IsFromMe   bool   `json:"is_from_me,omitempty"`
}

// StoredReaction is a reaction as the WhatsApp layer hands it in.
type StoredReaction struct {
	Reaction
	ChatJID string
	// TargetID is the message reacted to.
	TargetID string
	At       time.Time
}

// SetReaction records a reaction. A person has at most one reaction per
// message, so a new one replaces theirs, and an empty emoji removes it.
//
// Removals are kept as empty rows rather than deleted, so that an older
// reaction redelivered by history sync cannot come back. The newest by
// WhatsApp's own time wins, whatever order they arrive in.
func (s *Store) SetReaction(ctx context.Context, r StoredReaction) error {
	_, err := s.w.ExecContext(ctx, `
		INSERT INTO reactions (chat_jid, target_id, sender_jid, is_from_me, emoji, sent_at_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_jid, target_id, sender_jid) DO UPDATE SET
			emoji      = excluded.emoji,
			is_from_me = excluded.is_from_me,
			sent_at_ms = excluded.sent_at_ms
		WHERE excluded.sent_at_ms >= reactions.sent_at_ms`,
		r.ChatJID, r.TargetID, r.SenderJID, r.IsFromMe, r.Emoji, r.At.UnixMilli())
	return err
}

// attachReactions fills in the reactions on a page of messages, oldest
// reaction first.
func (s *Store) attachReactions(ctx context.Context, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}

	at := make(map[string]int, len(msgs))
	pairs := make([]string, 0, len(msgs))
	args := make([]any, 0, 2*len(msgs))
	for i, m := range msgs {
		at[m.ChatJID+"\x00"+m.ID] = i
		pairs = append(pairs, "(?, ?)")
		args = append(args, m.ChatJID, m.ID)
	}

	rows, err := s.r.QueryContext(ctx, `
		SELECT r.chat_jid, r.target_id, r.emoji, r.sender_jid, r.is_from_me,
		       COALESCE(NULLIF(ct.full_name, ''), NULLIF(cp_ct.full_name, ''),
		                NULLIF(ct.business_name, ''), NULLIF(cp_ct.business_name, ''),
		                NULLIF(ct.push_name, ''), NULLIF(cp_ct.push_name, ''), '')
		FROM reactions r
		LEFT JOIN contacts ct ON ct.jid = r.sender_jid
		LEFT JOIN chat_peers cp ON cp.jid = r.sender_jid
		LEFT JOIN contacts cp_ct ON cp_ct.jid = cp.peer
		WHERE r.emoji <> '' AND (r.chat_jid, r.target_id) IN (VALUES `+strings.Join(pairs, ", ")+`)
		ORDER BY r.sent_at_ms`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var chat, target string
		var r Reaction
		if err := rows.Scan(&chat, &target, &r.Emoji, &r.SenderJID, &r.IsFromMe, &r.SenderName); err != nil {
			return err
		}
		if i, ok := at[chat+"\x00"+target]; ok {
			msgs[i].Reactions = append(msgs[i].Reactions, r)
		}
	}
	return rows.Err()
}

// Cursor marks where a page of messages ended. It is handed to the caller as
// an opaque string and comes back to fetch the next page.
type Cursor struct {
	Timestamp int64  `json:"t"`
	ChatJID   string `json:"c"`
	ID        string `json:"i"`
}

// String encodes the cursor for the caller.
func (c Cursor) String() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ErrBadCursor is returned for a cursor this server did not issue.
var ErrBadCursor = errors.New("cursor is not one this server issued; start again without it")

// ParseCursor decodes a cursor from a previous page.
func ParseCursor(s string) (Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, ErrBadCursor
	}
	var c Cursor
	if err := json.Unmarshal(b, &c); err != nil || c.ChatJID == "" || c.ID == "" {
		return Cursor{}, ErrBadCursor
	}
	return c, nil
}
