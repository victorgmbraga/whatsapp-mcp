package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type MessageFilter struct {
	ChatJID          string
	SenderJID        string
	MediaType        string
	AroundMessageID  string
	Since, Until     *time.Time
	Limit, Offset    int
	Sort             string
	After            *Cursor // older history, ordered by message time
	Newer            string  // incremental reads, ordered by local arrival
	IncludeReactions bool
	FromMe           *bool
	Reaction         string
}

type MessagePage struct {
	History
	Messages     []Message
	HasMore      bool
	Next         *Cursor
	Checkpoint   string
	Total, Pages int
}

func (s *Store) predicate(f MessageFilter, h History) (string, []any) {
	var args []any
	where := []string{visible, s.chatFilter("m.chat_jid", f.ChatJID, h.LinkedJID, &args)}
	if f.Since != nil {
		ts := f.Since.Unix()
		if f.Since.Nanosecond() > 0 {
			ts++
		}
		where = append(where, "m.timestamp >= ?")
		args = append(args, ts)
	}
	if f.Until != nil {
		where = append(where, "m.timestamp <= ?")
		args = append(args, f.Until.Unix())
	}
	if f.FromMe != nil {
		where = append(where, "m.is_from_me = ?")
		args = append(args, *f.FromMe)
	}
	if f.Reaction != "" {
		where = append(where, `EXISTS (SELECT 1 FROM reactions r WHERE r.chat_jid=m.chat_jid AND r.target_id=m.id AND r.emoji=?)`)
		args = append(args, f.Reaction)
	}
	if f.SenderJID != "" {
		where = append(where, `(m.sender_jid = ? OR m.sender_jid IN (SELECT peer FROM chat_peers WHERE jid = ?))`)
		args = append(args, f.SenderJID, f.SenderJID)
	}
	if f.MediaType != "" {
		where = append(where, `m.media_type = ?`)
		args = append(args, f.MediaType)
	}
	return strings.Join(where, " AND "), args
}

// Messages keep their SQLite rowid for the lifetime of the archive: edits
// update in place and deletions leave tombstones. A time-based checkpoint
// would miss late deliveries and same-second messages with smaller IDs.
type checkpoint struct {
	Scope   string `json:"scope,omitempty"`
	Arrival int64  `json:"arrival"`
	JID     string `json:"jid"`
	Linked  string `json:"linked"`
}

func (c checkpoint) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ListMessages counts and reads the same snapshot. Historical pagination
// uses a strict descending tuple, with chat and id breaking timestamp ties.
func (s *Store) ListMessages(ctx context.Context, f MessageFilter) (MessagePage, error) {
	if f.AroundMessageID != "" {
		return s.listMessagesAround(ctx, f)
	}
	if f.Newer != "" && (f.SenderJID != "" || f.MediaType != "" || f.FromMe != nil) {
		return MessagePage{}, fmt.Errorf("after checkpoint cannot be combined with sender, media_type or from_me filters")
	}
	h, err := s.History(ctx, f.ChatJID)
	if err != nil {
		return MessagePage{}, err
	}
	page := MessagePage{History: h}
	where, args := s.predicate(f, h)
	order := "m.timestamp DESC,m.chat_jid DESC,m.id DESC"
	cp := checkpoint{JID: f.ChatJID, Linked: h.LinkedJID}
	if f.ChatJID == "" && s.allowed != nil {
		cp.Scope = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(s.allowed, "\x00"))))
	}
	if f.Newer != "" {
		b, err := base64.RawURLEncoding.DecodeString(f.Newer)
		var prev checkpoint
		if err != nil || json.Unmarshal(b, &prev) != nil || prev.encode() != f.Newer || prev.Arrival < 0 || prev.Scope != cp.Scope || prev.JID != cp.JID || prev.Linked != cp.Linked || f.After != nil || f.Since != nil || f.Until != nil {
			return MessagePage{}, fmt.Errorf("invalid after checkpoint or chat changed; start again without after")
		}
		cp = prev
		where += " AND m.rowid > ?"
		args = append(args, cp.Arrival)
		order = "m.rowid"
	}

	qer := s.r
	var tx *sql.Tx
	if s.r == s.rdb {
		tx, err = s.rdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return MessagePage{}, err
		}
		defer tx.Rollback()
		qer = tx
	}

	var newest int64
	err = qer.QueryRowContext(ctx, "SELECT count(*),coalesce(max(m.rowid),0) FROM messages m WHERE "+where, args...).Scan(&page.Total, &newest)
	if err != nil {
		return MessagePage{}, err
	}
	if a := f.After; a != nil {
		where += " AND (m.timestamp,m.chat_jid,m.id) < (?,?,?)"
		args = append(args, a.Timestamp, a.ChatJID, a.ID)
	}
	limit := clampLimit(f.Limit)
	page.Pages = (page.Total + limit - 1) / limit
	var joinArgs []any
	joins := s.messageJoins(&joinArgs)
	q := "SELECT " + messageColumns + " FROM messages m" + joins + " WHERE " + where + " ORDER BY " + order + " LIMIT ?"
	queryArgs := append(joinArgs, args...)
	queryArgs = append(queryArgs, limit+1)
	rows, err := qer.QueryContext(ctx, q, queryArgs...)
	if err != nil {
		return MessagePage{}, err
	}
	msgs, err := scanMessages(rows, false)
	if err != nil {
		return MessagePage{}, err
	}
	if tx != nil {
		if err = tx.Commit(); err != nil {
			return MessagePage{}, err
		}
	}
	page.HasMore = len(msgs) > limit
	page.Messages = msgs[:min(limit, len(msgs))]
	if f.Newer != "" {
		if n := len(page.Messages); n > 0 {
			cp.Arrival = page.Messages[n-1].arrival
		}
		page.Checkpoint = cp.encode()
	} else {
		if f.After == nil && f.Since == nil && f.Until == nil && f.SenderJID == "" && f.MediaType == "" && f.FromMe == nil {
			cp.Arrival = newest
			page.Checkpoint = cp.encode()
		}
		if page.HasMore {
			last := page.Messages[limit-1]
			page.Next = &Cursor{Timestamp: last.Timestamp.Unix(), ChatJID: last.ChatJID, ID: last.ID}
		}
	}
	return page, s.enrich(ctx, page.Messages, f.IncludeReactions)
}

func (s *Store) listMessagesAround(ctx context.Context, f MessageFilter) (MessagePage, error) {
	if f.ChatJID == "" {
		return MessagePage{}, fmt.Errorf("around_message_id requires chat_jid")
	}
	if f.Newer != "" || f.After != nil || f.Since != nil || f.Until != nil || f.SenderJID != "" || f.MediaType != "" || f.FromMe != nil {
		return MessagePage{}, fmt.Errorf("around_message_id cannot be combined with cursor, after, since, until, sender_jid, media_type or from_me")
	}
	h, err := s.History(ctx, f.ChatJID)
	if err != nil {
		return MessagePage{}, err
	}
	page := MessagePage{History: h}
	where, args := s.predicate(MessageFilter{ChatJID: f.ChatJID}, h)

	qer := s.r
	var tx *sql.Tx
	if s.r == s.rdb {
		tx, err = s.rdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return MessagePage{}, err
		}
		defer tx.Rollback()
		qer = tx
	}

	if err := qer.QueryRowContext(ctx, "SELECT count(*) FROM messages m WHERE "+where, args...).Scan(&page.Total); err != nil {
		return MessagePage{}, err
	}
	limit := clampLimit(f.Limit)
	page.Pages = (page.Total + limit - 1) / limit

	var joinArgs []any
	joins := s.messageJoins(&joinArgs)
	anchorQuery := "SELECT " + messageColumns + " FROM messages m" + joins + " WHERE " + where + " AND m.id = ? ORDER BY m.chat_jid = ? DESC LIMIT 1"
	anchorArgs := append(append([]any{}, joinArgs...), args...)
	anchorArgs = append(anchorArgs, f.AroundMessageID, f.ChatJID)
	rows, err := qer.QueryContext(ctx, anchorQuery, anchorArgs...)
	if err != nil {
		return MessagePage{}, err
	}
	anchors, err := scanMessages(rows, false)
	if err != nil {
		return MessagePage{}, err
	}
	if len(anchors) == 0 {
		return MessagePage{}, fmt.Errorf("message %s not found in chat %s", f.AroundMessageID, f.ChatJID)
	}
	anchor := anchors[0]
	anchorTS := anchor.Timestamp.Unix()

	var newer, older []Message
	if limit > 1 {
		newerQ := "SELECT " + messageColumns + " FROM messages m" + joins + " WHERE " + where +
			" AND (m.timestamp,m.chat_jid,m.id) > (?,?,?) ORDER BY m.timestamp ASC,m.chat_jid ASC,m.id ASC LIMIT ?"
		newerArgs := append(append([]any{}, joinArgs...), args...)
		newerArgs = append(newerArgs, anchorTS, anchor.ChatJID, anchor.ID, limit-1)
		nRows, err := qer.QueryContext(ctx, newerQ, newerArgs...)
		if err != nil {
			return MessagePage{}, err
		}
		newer, err = scanMessages(nRows, false)
		if err != nil {
			return MessagePage{}, err
		}
	}

	olderQ := "SELECT " + messageColumns + " FROM messages m" + joins + " WHERE " + where +
		" AND (m.timestamp,m.chat_jid,m.id) < (?,?,?) ORDER BY m.timestamp DESC,m.chat_jid DESC,m.id DESC LIMIT ?"
	olderArgs := append(append([]any{}, joinArgs...), args...)
	olderArgs = append(olderArgs, anchorTS, anchor.ChatJID, anchor.ID, limit)
	oRows, err := qer.QueryContext(ctx, olderQ, olderArgs...)
	if err != nil {
		return MessagePage{}, err
	}
	older, err = scanMessages(oRows, false)
	if err != nil {
		return MessagePage{}, err
	}

	if tx != nil {
		if err = tx.Commit(); err != nil {
			return MessagePage{}, err
		}
	}

	afterBudget := (limit - 1) / 2
	beforeBudget := limit - 1 - afterBudget
	takeNewer := min(len(newer), afterBudget)
	takeOlder := min(len(older), beforeBudget)
	if takeOlder < beforeBudget {
		takeNewer = min(len(newer), takeNewer+(beforeBudget-takeOlder))
	}
	if takeNewer < afterBudget {
		takeOlder = min(len(older), takeOlder+(afterBudget-takeNewer))
	}

	selectedNewer := newer[:takeNewer]
	slices.Reverse(selectedNewer)
	selectedOlder := older[:takeOlder]

	msgs := make([]Message, 0, len(selectedNewer)+1+len(selectedOlder))
	msgs = append(msgs, selectedNewer...)
	msgs = append(msgs, anchor)
	msgs = append(msgs, selectedOlder...)

	page.Messages = msgs
	page.HasMore = len(older) > takeOlder
	if page.HasMore {
		last := msgs[len(msgs)-1]
		page.Next = &Cursor{Timestamp: last.Timestamp.Unix(), ChatJID: last.ChatJID, ID: last.ID}
	}
	return page, s.enrich(ctx, page.Messages, f.IncludeReactions)
}

func (s *Store) enrich(ctx context.Context, msgs []Message, reactions bool) error {
	if err := s.decorate(ctx, msgs); err != nil {
		return err
	}
	if reactions {
		return s.attachReactions(ctx, msgs)
	}
	return nil
}

func (s *Store) Search(ctx context.Context, query, jid string, limit int) ([]Message, bool, error) {
	p, err := s.SearchFiltered(ctx, query, MessageFilter{ChatJID: jid, Limit: limit})
	return p.Messages, p.HasMore, err
}

// SearchFiltered matches text and transcripts by BM25. Reaction-only
// searches return the target messages, most recent first.
func (s *Store) SearchFiltered(ctx context.Context, query string, f MessageFilter) (MessagePage, error) {
	h, err := s.History(ctx, f.ChatJID)
	if err != nil {
		return MessagePage{}, err
	}
	page := MessagePage{History: h}
	where, args := s.predicate(f, h)
	match := ftsQuery(query)
	q := "SELECT " + messageColumns
	order := "m.timestamp DESC,m.chat_jid DESC,m.id DESC"
	if match != "" {
		q += `, snippet(messages_fts, -1, '[', ']', '...', 16)
    FROM messages_fts JOIN messages m ON m.rowid=messages_fts.rowid`
		where += " AND messages_fts MATCH ?"
		args = append(args, match)
		if f.Sort != "recent" {
			order = "bm25(messages_fts)," + order
		}
	} else if f.Reaction != "" || f.SenderJID != "" || f.MediaType != "" || f.FromMe != nil {
		q += " FROM messages m"
	} else {
		return page, nil
	}
	limit := clampLimit(f.Limit)
	var joinArgs []any
	joins := s.messageJoins(&joinArgs)
	queryArgs := append(joinArgs, args...)
	queryArgs = append(queryArgs, limit+1, max(f.Offset, 0))
	rows, err := s.r.QueryContext(ctx, q+joins+" WHERE "+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", queryArgs...)
	if err != nil {
		return MessagePage{}, err
	}
	msgs, err := scanMessages(rows, match != "")
	if err != nil {
		return MessagePage{}, err
	}
	page.HasMore = len(msgs) > limit
	page.Messages = msgs[:min(limit, len(msgs))]
	return page, s.enrich(ctx, page.Messages, f.Reaction != "" || f.IncludeReactions)
}
