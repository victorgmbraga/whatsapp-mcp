package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const chat = "46701234567@s.whatsapp.net"

func list(t *testing.T, s *Store, f MessageFilter) MessagePage {
	t.Helper()
	page, err := s.ListMessages(context.Background(), f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return page
}

func search(t *testing.T, s *Store, q string) []Message {
	t.Helper()
	got, _, err := s.Search(context.Background(), q, "", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	return got
}

// An edit used to arrive as a blank message of its own while the original
// kept the old text. The correction has to land on the original.
func TestEditReplacesTheText(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)

	seed(t, s, msg("A1", chat, "meet at the old office", sent))
	if err := s.ApplyEdit(ctx, Edit{ChatJID: chat, ID: "A1", Content: "meet at the new office", MsgType: "text", At: sent.Add(time.Minute)}); err != nil {
		t.Fatalf("edit: %v", err)
	}

	got := list(t, s, MessageFilter{ChatJID: chat}).Messages
	if len(got) != 1 {
		t.Fatalf("an edit must not add a message, got %d", len(got))
	}
	if got[0].Content != "meet at the new office" || !got[0].Edited {
		t.Errorf("want the corrected text marked edited, got %+v", got[0])
	}
	if !got[0].Timestamp.Equal(sent) {
		t.Errorf("an edit must keep the message where it was sent, got %v", got[0].Timestamp)
	}
	if len(search(t, s, "new")) != 1 || len(search(t, s, "old")) != 0 {
		t.Error("search must find the correction and not the replaced text")
	}

	// History sync redelivers the original. The correction must survive it.
	seed(t, s, msg("A1", chat, "meet at the old office", sent))
	if got := list(t, s, MessageFilter{ChatJID: chat}).Messages; got[0].Content != "meet at the new office" {
		t.Errorf("a redelivered original undid the edit: %q", got[0].Content)
	}
}

// History sync does not promise order. An edit that arrives before its
// original creates the row, and the original fills in the rest.
func TestEditBeforeTheOriginal(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)

	if err := s.ApplyEdit(ctx, Edit{ChatJID: chat, ID: "A1", Content: "fixed caption", MsgType: "image", At: sent.Add(time.Hour)}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	orig := msg("A1", chat, "first caption", sent)
	orig.MsgType, orig.MediaType, orig.MediaURL = "image", "image", "/v/t62/abc.enc?oh=1"
	seed(t, s, orig)

	got := list(t, s, MessageFilter{ChatJID: chat}).Messages
	if len(got) != 1 {
		t.Fatalf("want one message, got %d", len(got))
	}
	m := got[0]
	if m.Content != "fixed caption" || !m.Edited {
		t.Errorf("the correction must win over the original, got %q", m.Content)
	}
	if !m.Timestamp.Equal(sent) || m.MediaType != "image" {
		t.Errorf("the original must supply its time and attachment, got %v %q", m.Timestamp, m.MediaType)
	}
	if media, err := s.GetMedia(ctx, chat, "A1"); err != nil || media.MediaURL == "" {
		t.Errorf("the attachment must be downloadable, got %+v %v", media, err)
	}
}

func TestTheNewestEditWins(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)

	seed(t, s, msg("A1", chat, "v1", sent))
	_ = s.ApplyEdit(ctx, Edit{ChatJID: chat, ID: "A1", Content: "v3", At: sent.Add(3 * time.Minute)})
	_ = s.ApplyEdit(ctx, Edit{ChatJID: chat, ID: "A1", Content: "v2", At: sent.Add(2 * time.Minute)})

	if got := list(t, s, MessageFilter{ChatJID: chat}).Messages[0].Content; got != "v3" {
		t.Errorf("an older edit arriving late replaced a newer one: %q", got)
	}
}

// A deleted message used to stay readable, with a stray "[message deleted]"
// line beside it. It has to go, as it does on the phone.
func TestDeletedMessageIsGone(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)

	voice := msg("A1", chat, "[voice note]", sent)
	voice.MsgType, voice.MediaType, voice.MediaPath, voice.Transcript = "audio", "audio", "/data/media/x/A1.ogg", "the door code is 4471"
	seed(t, s, voice, msg("A2", chat, "still here", sent.Add(time.Second)))

	path, err := s.MarkDeleted(ctx, chat, "A1", sent.Add(time.Minute))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if path != "/data/media/x/A1.ogg" {
		t.Errorf("want the downloaded file handed back for removal, got %q", path)
	}

	got := list(t, s, MessageFilter{ChatJID: chat}).Messages
	if len(got) != 1 || got[0].ID != "A2" {
		t.Fatalf("want only the surviving message, got %+v", got)
	}
	if len(search(t, s, "door code")) != 0 {
		t.Error("the transcript of a deleted voice note is still searchable")
	}
	if _, err := s.GetMedia(ctx, chat, "A1"); err == nil {
		t.Error("the attachment of a deleted message can still be fetched")
	}
	if _, n, _ := s.Counts(ctx); n != 1 {
		t.Errorf("a deleted message is still counted: %d", n)
	}

	var content, transcript string
	_ = s.db.QueryRow(`SELECT content, transcript FROM messages WHERE id = 'A1'`).Scan(&content, &transcript)
	if content != "" || transcript != "" {
		t.Errorf("deleted text must be erased, not hidden: %q %q", content, transcript)
	}
}

// A deletion seen before its original must still win when the original
// arrives, and an edit after it must not bring the message back.
func TestDeletionCannotBeUndone(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)

	if _, err := s.MarkDeleted(ctx, chat, "A1", sent.Add(time.Minute)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	seed(t, s, msg("A1", chat, "regret this", sent))
	_ = s.ApplyEdit(ctx, Edit{ChatJID: chat, ID: "A1", Content: "regret this too", At: sent.Add(2 * time.Minute)})

	if got := list(t, s, MessageFilter{ChatJID: chat}).Messages; len(got) != 0 {
		t.Errorf("a deleted message came back: %+v", got)
	}
	if len(search(t, s, "regret")) != 0 {
		t.Error("a deleted message is searchable")
	}
}

// Reactions are not messages. They are left out unless asked for, attached to
// the message they react to, and one person has one reaction per message.
func TestReactionsAttachToTheirMessage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	sent := time.Unix(1_700_000_000, 0)
	ana, bo := "111@s.whatsapp.net", "222@s.whatsapp.net"
	_ = s.UpsertContact(ctx, Contact{JID: bo, FullName: "Bo"})

	seed(t, s, msg("A1", chat, "we got the contract", sent))
	react := func(sender, emoji string, at time.Duration) {
		t.Helper()
		err := s.SetReaction(ctx, StoredReaction{
			Reaction: Reaction{SenderJID: sender, Emoji: emoji},
			ChatJID:  chat, TargetID: "A1", At: sent.Add(at),
		})
		if err != nil {
			t.Fatalf("react: %v", err)
		}
	}
	react(ana, "👍", 1*time.Minute)
	react(bo, "😂", 2*time.Minute)
	react(ana, "❤️", 3*time.Minute)     // replaces her 👍
	react(ana, "", 30*time.Second)      // an older removal, arriving late
	react("333@s.whatsapp.net", "🎉", 0) // reacted, then took it back
	react("333@s.whatsapp.net", "", time.Minute)

	page := list(t, s, MessageFilter{ChatJID: chat})
	if len(page.Messages) != 1 || page.Messages[0].Reactions != nil {
		t.Fatalf("reactions must be neither rows nor attached unless asked: %+v", page.Messages)
	}
	if len(search(t, s, "😂")) != 0 {
		t.Error("a reaction matched a search")
	}

	got := list(t, s, MessageFilter{ChatJID: chat, IncludeReactions: true}).Messages[0].Reactions
	if len(got) != 2 {
		t.Fatalf("want one reaction each from Ana and Bo, got %+v", got)
	}
	if got[0].Emoji != "😂" || got[0].SenderName != "Bo" || got[1].Emoji != "❤️" || got[1].SenderJID != ana {
		t.Errorf("want Bo's 😂 then Ana's ❤️, got %+v", got)
	}
}

// Older versions stored each reaction as a message of its own, with no link to
// what it reacted to. Those rows must not show up as stray emoji.
func TestOldReactionRowsAreHidden(t *testing.T) {
	s := newTestStore(t)
	old := msg("R1", chat, "👍", time.Now())
	old.MsgType = "reaction"
	seed(t, s, old, msg("A1", chat, "hello", time.Now()))

	if got := list(t, s, MessageFilter{}).Messages; len(got) != 1 || got[0].ID != "A1" {
		t.Errorf("an old reaction row was listed: %+v", got)
	}
	if _, n, _ := s.Counts(context.Background()); n != 1 {
		t.Errorf("an old reaction row was counted: %d", n)
	}
}

// Paging by offset repeats or skips messages whenever one arrives between
// two calls. A cursor must walk the same messages exactly once, including
// several sent in the same second.
func TestPagingIsStableWhileMessagesArrive(t *testing.T) {
	s := newTestStore(t)
	base := time.Unix(1_700_000_000, 0)
	seed(t, s,
		msg("m1", chat, "one", base),
		msg("m2", chat, "two", base.Add(time.Second)),
		msg("m3", chat, "three", base.Add(time.Second)),
		msg("m4", chat, "four", base.Add(time.Second)),
		msg("m5", chat, "five", base.Add(2*time.Second)),
	)

	var seen []string
	f := MessageFilter{ChatJID: chat, Limit: 2}
	for i := 0; ; i++ {
		page := list(t, s, f)
		for _, m := range page.Messages {
			seen = append(seen, m.ID)
		}
		if i == 0 {
			// A new message lands after the first page.
			seed(t, s, msg("m6", chat, "six", base.Add(time.Hour)))
		}
		if !page.HasMore {
			if page.Next != nil {
				t.Error("a last page must not offer a next cursor")
			}
			break
		}
		next, err := ParseCursor(page.Next.String())
		if err != nil {
			t.Fatalf("cursor round trip: %v", err)
		}
		f.After = &next
		if i > 5 {
			t.Fatal("paging did not end")
		}
	}

	if want := "m5 m4 m3 m2 m1"; strings.Join(seen, " ") != want {
		t.Errorf("want each message once, newest first: %s, got %s", want, strings.Join(seen, " "))
	}
}

func TestAFullLastPageStillEnds(t *testing.T) {
	s := newTestStore(t)
	seed(t, s, msg("m1", chat, "one", time.Unix(1, 0)), msg("m2", chat, "two", time.Unix(2, 0)))

	if page := list(t, s, MessageFilter{Limit: 2}); page.HasMore {
		t.Error("exactly limit messages must not report more")
	}
	if page := list(t, s, MessageFilter{Limit: 1}); !page.HasMore || page.Next == nil {
		t.Error("want more, and a cursor, when the page is cut short")
	}
}

func TestBadCursorIsRefused(t *testing.T) {
	for _, c := range []string{"", "not base64!", "e30" /* {} */} {
		if _, err := ParseCursor(c); err == nil {
			t.Errorf("cursor %q was accepted", c)
		}
	}
}

// A reply carries the start of the message it answers.
func TestQuotedTextShowsWhatAReplyAnswers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)

	long := strings.Repeat("x", 300)
	reply := func(id, quoted string, at int) StoredMessage {
		m := msg(id, chat, "yes, that one", base.Add(time.Duration(at)*time.Second))
		m.QuotedID = quoted
		return m
	}
	seed(t, s,
		msg("Q1", chat, "Thursday or Friday?", base),
		msg("Q2", chat, long, base.Add(time.Second)),
		msg("Q3", chat, "gone soon", base.Add(2*time.Second)),
		reply("R1", "Q1", 10), reply("R2", "Q2", 11), reply("R3", "Q3", 12), reply("R4", "NOT-STORED", 13),
	)
	if _, err := s.MarkDeleted(ctx, chat, "Q3", base.Add(time.Minute)); err != nil {
		t.Fatalf("delete: %v", err)
	}

	byID := map[string]Message{}
	for _, m := range list(t, s, MessageFilter{ChatJID: chat}).Messages {
		byID[m.ID] = m
	}
	if got := byID["R1"].QuotedText; got != "Thursday or Friday?" {
		t.Errorf("want the quoted text, got %q", got)
	}
	if got := byID["R2"].QuotedText; len([]rune(got)) != 201 || !strings.HasSuffix(got, "…") {
		t.Errorf("want long quotes cut to 200 characters and marked, got %d", len([]rune(got)))
	}
	if got := byID["R3"].QuotedText; got != "[deleted]" {
		t.Errorf("a reply to a deleted message must say so, got %q", got)
	}
	if got := byID["R4"]; got.QuotedID != "NOT-STORED" || got.QuotedText != "" {
		t.Errorf("an unknown quote keeps its id and no text, got %+v", got)
	}
}

func TestSearchAndChatsReportMore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for i, c := range []string{"a@s.whatsapp.net", "b@s.whatsapp.net", "c@s.whatsapp.net"} {
		seed(t, s, msg("m", c, "invoice attached", time.Unix(int64(i), 0)))
		_ = s.UpsertChat(ctx, Chat{JID: c, LastSeen: time.Unix(int64(i), 0)})
	}

	if got, more, _ := s.Search(ctx, "invoice", "", 2); len(got) != 2 || !more {
		t.Errorf("want 2 hits and more, got %d %v", len(got), more)
	}
	if got, more, _ := s.Search(ctx, "invoice", "", 3); len(got) != 3 || more {
		t.Errorf("want 3 hits and no more, got %d %v", len(got), more)
	}
	if got, more, _ := s.ListChats(ctx, "", 2, 0); len(got) != 2 || !more {
		t.Errorf("want 2 chats and more, got %d %v", len(got), more)
	}
	if got, more, _ := s.ListChats(ctx, "", 2, 2); len(got) != 1 || more {
		t.Errorf("want the last chat and no more, got %d %v", len(got), more)
	}
}

// A database written by an older version has no edited_at column. Opening it
// must add one rather than fail on the first edit.
func TestOldDatabaseIsUpgraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// The old database also predates the trigger that references these columns.
	if _, err := s.db.Exec("DROP TRIGGER reconcile_pending"); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"edited_at", "pending_edit", "mentions", "view_once", "poll_options", "quoted_text"} {
		if _, err := s.db.Exec(`ALTER TABLE messages DROP COLUMN ` + col); err != nil {
			t.Fatalf("make it old: %v", err)
		}
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if err := s.ApplyEdit(context.Background(), Edit{ChatJID: chat, ID: "A1", Content: "x", At: time.Now()}); err != nil {
		t.Fatalf("edit on an upgraded database: %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE edited_at > 0`).Scan(&n); err != nil || n != 1 {
		t.Errorf("want the column added and used, got %d %v", n, err)
	}
	m := msg("A2", chat, "@123", time.Now())
	m.MentionJIDs, m.ViewOnce, m.PollOptions = []string{"123@lid"}, true, []string{"Pizza"}
	if err := s.UpsertMessage(context.Background(), m); err != nil {
		t.Fatalf("write on an upgraded database: %v", err)
	}
	if _, err := s.ListMessages(context.Background(), MessageFilter{ChatJID: chat}); err != nil {
		t.Fatalf("read on an upgraded database: %v", err)
	}
}
