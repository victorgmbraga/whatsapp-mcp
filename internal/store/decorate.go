package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Mention is someone a message @-mentions.
type Mention struct {
	JID  string `json:"jid"`
	Name string `json:"name,omitempty"`
}

// Poll is a poll's options and the votes for each.
type Poll struct {
	Options []PollOption `json:"options"`
}

// PollOption is one answer to a poll and who chose it.
type PollOption struct {
	Name   string  `json:"name"`
	Votes  int     `json:"votes"`
	Voters []Voter `json:"voters,omitempty"`
}

// Voter is one person's vote for an option.
type Voter struct {
	SenderJID  string `json:"sender_jid,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	IsFromMe   bool   `json:"is_from_me,omitempty"`
}

// unknownOption stands for a vote whose option this server never saw, such
// as one added to the poll before the device was linked.
const unknownOption = "[an option not recorded here]"

// PollVote is one person's vote as the WhatsApp layer hands it in.
type PollVote struct {
	ChatJID  string
	PollID   string
	VoterJID string
	IsFromMe bool
	// Options are the SHA-256 hashes of the chosen options' names, which is
	// how WhatsApp sends a vote. None means the vote was withdrawn.
	Options [][]byte
	At      time.Time
}

// SetPollVote records a vote. A vote replaces the voter's earlier one, as on
// the phone, and the newest by WhatsApp's own time wins whatever order they
// arrive in. A withdrawn vote is kept as an empty row, so an older vote
// redelivered by history sync cannot come back.
func (s *Store) SetPollVote(ctx context.Context, v PollVote) error {
	hashes := make([]string, 0, len(v.Options))
	for _, h := range v.Options {
		hashes = append(hashes, hex.EncodeToString(h))
	}
	_, err := s.w.ExecContext(ctx, `
		INSERT INTO poll_votes (chat_jid, poll_id, voter_jid, is_from_me, options, sent_at_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_jid, poll_id, voter_jid) DO UPDATE SET
			options    = excluded.options,
			is_from_me = excluded.is_from_me,
			sent_at_ms = excluded.sent_at_ms
		WHERE excluded.sent_at_ms >= poll_votes.sent_at_ms`,
		v.ChatJID, v.PollID, v.VoterJID, v.IsFromMe, strings.Join(hashes, " "), v.At.UnixMilli())
	return err
}

// AddPollOption records an option someone added to a poll after it was sent.
// The poll's text keeps the options it was sent with; the option shows in
// its results.
func (s *Store) AddPollOption(ctx context.Context, chatJID, pollID, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := s.w.ExecContext(ctx, `
		UPDATE messages SET poll_options = json_insert(poll_options, '$[#]', ?)
		WHERE chat_jid = ? AND id = ? AND deleted = 0 AND json_valid(poll_options)
		  AND NOT EXISTS (SELECT 1 FROM json_each(messages.poll_options) WHERE value = ?)`,
		name, chatJID, pollID, name)
	return err
}

// decorate fills in what a page of messages needs from outside its own rows:
// the names behind mentions, and the votes on polls.
func (s *Store) decorate(ctx context.Context, msgs []Message) error {
	if err := s.attachMentions(ctx, msgs); err != nil {
		return err
	}
	return s.attachPolls(ctx, msgs)
}

// attachMentions lists who each message mentions and writes their names into
// the text in place of the numbers WhatsApp puts there.
//
// Only what WhatsApp marked as a mention is replaced. Scanning the text for
// "@" and digits would also rewrite an order number or a phone number someone
// typed.
func (s *Store) attachMentions(ctx context.Context, msgs []Message) error {
	var jids []string
	seen := map[string]bool{}
	for _, m := range msgs {
		for _, j := range strings.Fields(m.mentionJIDs) {
			if !seen[j] {
				seen[j] = true
				jids = append(jids, j)
			}
		}
		for _, j := range strings.Fields(m.quotedMentionJIDs) {
			if !seen[j] {
				seen[j] = true
				jids = append(jids, j)
			}
		}
	}
	if len(jids) == 0 {
		return nil
	}
	names, err := s.ContactNames(ctx, jids)
	if err != nil {
		return err
	}

	for i := range msgs {
		byNumber := map[string]string{}
		for _, j := range strings.Fields(msgs[i].mentionJIDs) {
			name := names[j]
			msgs[i].Mentions = append(msgs[i].Mentions, Mention{JID: j, Name: name})
			if user, _, ok := strings.Cut(j, "@"); ok && user != "" && name != "" {
				byNumber[user] = name
			}
		}
		msgs[i].Content = nameMentions(msgs[i].Content, byNumber)
		msgs[i].Snippet = nameMentions(msgs[i].Snippet, byNumber)

		if msgs[i].quotedMentionJIDs != "" && msgs[i].QuotedText != "" {
			qByNumber := map[string]string{}
			for _, j := range strings.Fields(msgs[i].quotedMentionJIDs) {
				if name := names[j]; name != "" {
					if user, _, ok := strings.Cut(j, "@"); ok && user != "" {
						qByNumber[user] = name
					}
				}
			}
			msgs[i].QuotedText = nameMentions(msgs[i].QuotedText, qByNumber)
		}
	}
	return nil
}

// ContactNames looks up the best known name for each JID.
func (s *Store) ContactNames(ctx context.Context, jids []string) (map[string]string, error) {
	names := make(map[string]string, len(jids))
	if len(jids) == 0 {
		return names, nil
	}
	data, err := json.Marshal(jids)
	if err != nil {
		return nil, err
	}
	rows, err := s.r.QueryContext(ctx, `
		SELECT j.value,
		       COALESCE(NULLIF(ct.full_name, ''), NULLIF(cp_ct.full_name, ''),
		                NULLIF(ct.business_name, ''), NULLIF(cp_ct.business_name, ''),
		                NULLIF(ct.push_name, ''), NULLIF(cp_ct.push_name, ''), '')
		FROM json_each(?) j
		LEFT JOIN contacts ct ON ct.jid = j.value
		LEFT JOIN chat_peers cp ON cp.jid = j.value
		LEFT JOIN contacts cp_ct ON cp_ct.jid = cp.peer`, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err != nil {
			return nil, err
		}
		if name != "" {
			names[jid] = name
		}
	}
	return names, rows.Err()
}

// nameMentions replaces "@<number>" with "@<name>" for the numbers given, in
// one pass, so a name put in is never rewritten again. A number followed by
// another digit is a longer number, not this mention.
func nameMentions(text string, byNumber map[string]string) string {
	if len(byNumber) == 0 || !strings.Contains(text, "@") {
		return text
	}
	numbers := make([]string, 0, len(byNumber))
	for n := range byNumber {
		numbers = append(numbers, n)
	}
	sort.Slice(numbers, func(a, b int) bool { return len(numbers[a]) > len(numbers[b]) })

	var b strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '@' {
			rest := text[i+1:]
			matched := false
			for _, n := range numbers {
				if strings.HasPrefix(rest, n) && (len(rest) == len(n) || rest[len(n)] < '0' || rest[len(n)] > '9') {
					b.WriteByte('@')
					b.WriteString(byNumber[n])
					i += 1 + len(n)
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

// attachPolls fills in the options and votes of each poll on the page.
func (s *Store) attachPolls(ctx context.Context, msgs []Message) error {
	type poll struct {
		msg    int
		byHash map[string]int
	}
	polls := map[string]*poll{}
	var pairs []string
	var args []any
	for i := range msgs {
		if msgs[i].pollOptions == "" {
			continue
		}
		var names []string
		if err := json.Unmarshal([]byte(msgs[i].pollOptions), &names); err != nil || len(names) == 0 {
			continue
		}
		p := &poll{msg: i, byHash: make(map[string]int, len(names))}
		msgs[i].Poll = &Poll{Options: make([]PollOption, 0, len(names))}
		for _, name := range names {
			sum := sha256.Sum256([]byte(name))
			p.byHash[hex.EncodeToString(sum[:])] = len(msgs[i].Poll.Options)
			msgs[i].Poll.Options = append(msgs[i].Poll.Options, PollOption{Name: name})
		}
		polls[msgs[i].ChatJID+"\x00"+msgs[i].ID] = p
		pairs = append(pairs, "(?, ?)")
		args = append(args, msgs[i].ChatJID, msgs[i].ID)
	}
	if len(pairs) == 0 {
		return nil
	}

	rows, err := s.r.QueryContext(ctx, `
		SELECT v.chat_jid, v.poll_id, v.options, v.voter_jid, v.is_from_me,
		       COALESCE(NULLIF(ct.full_name, ''), NULLIF(cp_ct.full_name, ''),
		                NULLIF(ct.business_name, ''), NULLIF(cp_ct.business_name, ''),
		                NULLIF(ct.push_name, ''), NULLIF(cp_ct.push_name, ''), '')
		FROM poll_votes v
		LEFT JOIN contacts ct ON ct.jid = v.voter_jid
		LEFT JOIN chat_peers cp ON cp.jid = v.voter_jid
		LEFT JOIN contacts cp_ct ON cp_ct.jid = cp.peer
		WHERE v.options <> '' AND (v.chat_jid, v.poll_id) IN (VALUES `+strings.Join(pairs, ", ")+`)
		ORDER BY v.sent_at_ms`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var chat, id, hashes string
		var v Voter
		if err := rows.Scan(&chat, &id, &hashes, &v.SenderJID, &v.IsFromMe, &v.SenderName); err != nil {
			return err
		}
		p, ok := polls[chat+"\x00"+id]
		if !ok {
			continue
		}
		options := &msgs[p.msg].Poll.Options
		for _, h := range strings.Fields(hashes) {
			at, ok := p.byHash[h]
			if !ok {
				// Every unknown hash counts under one entry, added once.
				at, ok = p.byHash[unknownOption]
				if !ok {
					at = len(*options)
					p.byHash[unknownOption] = at
					*options = append(*options, PollOption{Name: unknownOption})
				}
			}
			(*options)[at].Votes++
			(*options)[at].Voters = append((*options)[at].Voters, v)
		}
	}
	return rows.Err()
}
