package store

import (
	"context"
	"errors"
	"time"
)

// ListChats groups only unambiguous pairs visible on both sides of the
// allowlist. Filtering and pagination operate on whole conversations.
func (s *Store) ListChats(ctx context.Context, query string, limit, offset int) ([]Chat, bool, error) {
	return s.Chats(ctx, query, "", limit, offset)
}

func (s *Store) Chats(ctx context.Context, query, jid string, limit, offset int) ([]Chat, bool, error) {
	if jid != "" && !s.Allows(jid) {
		return nil, false, ErrDenied
	}
	var args []any
	allowedPN := s.scopeSQL("pn", &args)
	allowedLID := s.scopeSQL("lid", &args)
	allowed := s.scopeSQL("c.jid", &args)
	q := `WITH pairs AS MATERIALIZED (
    SELECT pn,lid FROM verified_links WHERE ` + allowedPN + " AND " + allowedLID + `
 ), names AS (
 SELECT coalesce(p.lid,l.lid,c.jid) AS canonical, coalesce(p.pn,l.pn,'') AS linked,
    c.jid, c.is_group, c.last_message_time, c.name,
    ct.full_name, ct.business_name, ct.push_name,
    p_ct.full_name AS p_full_name, p_ct.business_name AS p_business_name, p_ct.push_name AS p_push_name
 FROM chats c
 LEFT JOIN pairs p ON c.jid=p.pn
 LEFT JOIN pairs l ON c.jid=l.lid
 LEFT JOIN contacts ct ON ct.jid=c.jid
 LEFT JOIN contacts p_ct ON p_ct.jid=coalesce(p.lid,l.pn)
 WHERE ` + allowed + `
 )
 SELECT canonical, linked,
   coalesce(CASE WHEN max(is_group) = 1 THEN nullif(max(name),'') END,
            nullif(max(full_name),''), nullif(max(p_full_name),''),
            nullif(max(business_name),''), nullif(max(p_business_name),''),
            nullif(max(name),''),
            nullif(max(push_name),''), nullif(max(p_push_name),''),
    CASE WHEN canonical LIKE '%@s.whatsapp.net' THEN '+'||substr(canonical,1,instr(canonical,'@')-1)
    ELSE 'Unknown ('||substr(canonical,1,instr(canonical,'@')-1)||')' END),
    max(is_group), max(last_message_time)
 FROM names`
	if jid != "" {
		q += " WHERE canonical=? OR linked=?"
		args = append(args, jid, jid)
	}
	q += " GROUP BY canonical,linked"
	if query != "" {
		like := likePattern(query)
		q += ` HAVING max(fold(name) LIKE fold(?) ESCAPE '\' OR fold(full_name) LIKE fold(?) ESCAPE '\' OR fold(p_full_name) LIKE fold(?) ESCAPE '\' OR fold(push_name) LIKE fold(?) ESCAPE '\' OR fold(p_push_name) LIKE fold(?) ESCAPE '\' OR fold(business_name) LIKE fold(?) ESCAPE '\' OR fold(p_business_name) LIKE fold(?) ESCAPE '\' OR fold(canonical) LIKE fold(?) ESCAPE '\' OR fold(linked) LIKE fold(?) ESCAPE '\')`
		args = append(args, like, like, like, like, like, like, like, like, like)
	}
	limit = clampLimit(limit)
	q += " ORDER BY max(last_message_time) DESC, canonical LIMIT ? OFFSET ?"
	rows, err := s.r.QueryContext(ctx, q, append(args, limit+1, max(offset, 0))...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		var ts int64
		if err := rows.Scan(&c.JID, &c.LinkedJID, &c.Name, &c.IsGroup, &ts); err != nil {
			return nil, false, err
		}
		c.LastSeen = time.Unix(ts, 0).UTC()
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if jid != "" && len(out) == 0 {
		return nil, false, errors.New("chat not found")
	}
	return out[:min(limit, len(out))], len(out) > limit, nil
}
