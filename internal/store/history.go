package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Scope returns a read view for MCP. The ingest client keeps the original
// store. nil means unrestricted, an empty but non-nil slice allows nothing.
func (s *Store) Scope(jids []string) *Store {
	return &Store{db: s.db, rdb: s.rdb, w: s.w, r: s.r, allowed: slices.Clone(jids)}
}

func (s *Store) Allows(jid string) bool {
	return s.allowed == nil || slices.Contains(s.allowed, jid)
}

var ErrDenied = errors.New("chat is outside the allowed conversations")

// scopeSQL takes only column names from this package. Bind the entire list
// as one value so even a long list costs one SQL parameter.
func (s *Store) scopeSQL(column string, args *[]any) string {
	if s.allowed == nil {
		return "1"
	}
	data, _ := json.Marshal(s.allowed)
	*args = append(*args, string(data))
	return column + " IN (SELECT value FROM json_each(?))"
}

var phoneID = regexp.MustCompile(`^[0-9]+@s\.whatsapp\.net$`)
var lidID = regexp.MustCompile(`^[0-9]+@lid$`)

// ObserveLink records a pair supplied by WhatsApp, never a guess from
// display names, shared digits or membership of a group.
func (s *Store) ObserveLink(ctx context.Context, a, b string) error {
	if lidID.MatchString(a) {
		a, b = b, a
	}
	if phone, ok := strings.CutSuffix(a, "@c.us"); ok {
		a = phone + "@s.whatsapp.net"
	}
	if !phoneID.MatchString(a) || !lidID.MatchString(b) {
		return nil
	}
	_, err := s.w.ExecContext(ctx, "INSERT OR IGNORE INTO chat_links(pn,lid) VALUES (?,?)", a, b)
	return err
}

func (s *Store) RecordBoundary(ctx context.Context, jid string, more bool) error {
	_, err := s.w.ExecContext(ctx, "INSERT OR REPLACE INTO history_bounds VALUES (?,?)", jid, more)
	return err
}

func (s *Store) RecordGap(ctx context.Context, jid, id string) error {
	_, err := s.w.ExecContext(ctx, "INSERT OR IGNORE INTO missing_messages VALUES (?,?)", jid, id)
	return err
}

// History describes evidence about the import, independent of pagination.
// Even when the phone reported the beginning, lost batches are possible.
type History struct {
	LinkedJID     string `json:"linked_jid,omitempty"`
	LinkUncertain bool   `json:"link_uncertain,omitempty"`
	Import        string `json:"history_import"`
	Missing       int    `json:"missing_messages"`
}

func (s *Store) History(ctx context.Context, jid string) (History, error) {
	h := History{Import: "unknown"}
	if jid != "" {
		if !s.Allows(jid) {
			return h, ErrDenied
		}
		if strings.HasSuffix(jid, "@lid") || strings.HasSuffix(jid, "@s.whatsapp.net") {
			other, err := s.LinkedChat(ctx, jid)
			if err != nil {
				return h, err
			}
			if other != "" {
				h.LinkedJID = other
			} else {
				h.LinkUncertain = true
			}
		}
	}
	var args []any
	gaps := s.chatFilter("g.chat_jid", jid, h.LinkedJID, &args)
	bounds := s.chatFilter("jid", jid, h.LinkedJID, &args)
	var n, more int
	err := s.r.QueryRowContext(ctx, `SELECT count(*),coalesce(max(more_on_phone),0),
  (SELECT count(*) FROM missing_messages g WHERE `+gaps+`
   AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.chat_jid=g.chat_jid AND m.id=g.id))
  FROM history_bounds WHERE `+bounds, args...).Scan(&n, &more, &h.Missing)
	if more > 0 {
		h.Import = "partial"
	} else if jid != "" && (n == 2 || (n == 1 && h.LinkedJID == "")) {
		h.Import = "start_reported"
	}
	return h, err
}

func (s *Store) chatFilter(column, jid, other string, args *[]any) string {
	if jid == "" {
		return s.scopeSQL(column, args)
	}
	*args = append(*args, jid)
	if other == "" {
		return column + " = ?"
	}
	*args = append(*args, other)
	return column + " IN (?,?)"
}

// LinkedChat returns the verified counterpart of a direct chat, if readable.
func (s *Store) LinkedChat(ctx context.Context, jid string) (string, error) {
	if !s.Allows(jid) {
		return "", ErrDenied
	}
	if !phoneID.MatchString(jid) && !lidID.MatchString(jid) {
		return "", nil
	}
	var other string
	err := s.r.QueryRowContext(ctx, `SELECT peer FROM chat_peers WHERE jid=?`, jid).Scan(&other)
	if err == sql.ErrNoRows || !s.Allows(other) {
		return "", nil
	}
	return other, err
}

// TargetChat finds an existing original across a verified address change.
// When neither copy exists, the ordinary out-of-order rules still apply.
func (s *Store) TargetChat(ctx context.Context, jid, id string) string {
	other, err := s.LinkedChat(ctx, jid)
	if err != nil || other == "" {
		return jid
	}
	var target string
	if err := s.r.QueryRowContext(ctx, `SELECT chat_jid FROM messages
    WHERE chat_jid IN (?,?) AND id=? ORDER BY chat_jid=? DESC LIMIT 1`, jid, other, id, jid).Scan(&target); err == nil {
		return target
	}
	return jid
}

// ResolveGap is also needed for decrypted control events: these never
// create a messages row under their own ID.
func (s *Store) ResolveGap(ctx context.Context, jid, id string) error {
	_, err := s.w.ExecContext(ctx, `DELETE FROM missing_messages WHERE id=? AND
  (chat_jid=? OR chat_jid IN (SELECT peer FROM chat_peers WHERE jid=?))`, id, jid, jid)
	return err
}
