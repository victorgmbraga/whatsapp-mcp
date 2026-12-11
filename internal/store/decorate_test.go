package store

import (
	"context"
	"crypto/sha256"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNameMentions(t *testing.T) {
	cases := []struct {
		text     string
		byNumber map[string]string
		want     string
	}{
		{"@123 and @1234", map[string]string{"123": "Ana", "1234": "Bo"}, "@Ana and @Bo"},
		// A longer number that starts with a mentioned one is someone else.
		{"@1235 is not @123", map[string]string{"123": "Ana"}, "@1235 is not @Ana"},
		// A name that looks like a mention is not rewritten again.
		{"@123 @1234", map[string]string{"123": "@1234", "1234": "Bo"}, "@@1234 @Bo"},
		{"olá @123!", map[string]string{"123": "Zoë"}, "olá @Zoë!"},
		{"no mentions", map[string]string{"123": "Ana"}, "no mentions"},
		{"@123", nil, "@123"},
	}
	for _, tc := range cases {
		if got := nameMentions(tc.text, tc.byNumber); got != tc.want {
			t.Errorf("nameMentions(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func hashes(names ...string) [][]byte {
	var out [][]byte
	for _, n := range names {
		sum := sha256.Sum256([]byte(n))
		out = append(out, sum[:])
	}
	return out
}

func seedPoll(t *testing.T, s *Store, options ...string) {
	t.Helper()
	m := msg("P1", chat, "[poll] Lunch?", time.Unix(1_700_000_000, 0))
	m.MsgType, m.PollOptions = "poll", options
	seed(t, s, m)
}

func votesFor(t *testing.T, s *Store) map[string]int {
	t.Helper()
	got := list(t, s, MessageFilter{ChatJID: chat}).Messages
	if len(got) != 1 || got[0].Poll == nil {
		t.Fatalf("want one poll, got %+v", got)
	}
	out := map[string]int{}
	for _, o := range got[0].Poll.Options {
		out[o.Name] = o.Votes
	}
	return out
}

// A withdrawn vote stays withdrawn when history redelivers the vote.
func TestWithdrawnVoteStaysWithdrawn(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedPoll(t, s, "Pizza", "Sushi")
	at := time.Unix(1_700_000_100, 0)

	vote := PollVote{ChatJID: chat, PollID: "P1", VoterJID: "ana@s.whatsapp.net", Options: hashes("Pizza"), At: at}
	if err := s.SetPollVote(ctx, vote); err != nil {
		t.Fatal(err)
	}
	withdrawn := vote
	withdrawn.Options, withdrawn.At = nil, at.Add(time.Minute)
	if err := s.SetPollVote(ctx, withdrawn); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPollVote(ctx, vote); err != nil {
		t.Fatal(err)
	}
	if got := votesFor(t, s); !reflect.DeepEqual(got, map[string]int{"Pizza": 0, "Sushi": 0}) {
		t.Errorf("an older vote came back after it was withdrawn: %v", got)
	}
}

// A vote for an option this server never saw is still counted, apart.
func TestVoteForAnUnknownOptionIsCountedApart(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedPoll(t, s, "Pizza")
	for _, voter := range []string{"ana@s.whatsapp.net", "bo@s.whatsapp.net"} {
		if err := s.SetPollVote(ctx, PollVote{ChatJID: chat, PollID: "P1", VoterJID: voter, Options: hashes("Tacos"), At: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if got := votesFor(t, s); !reflect.DeepEqual(got, map[string]int{"Pizza": 0, unknownOption: 2}) {
		t.Errorf("want both votes under one unknown option, got %v", got)
	}
}

func TestAddedOptionIsNotDuplicated(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedPoll(t, s, "Pizza")
	for _, name := range []string{"Tacos", "Tacos", "Pizza", " "} {
		if err := s.AddPollOption(ctx, chat, "P1", name); err != nil {
			t.Fatal(err)
		}
	}
	if got := list(t, s, MessageFilter{ChatJID: chat}).Messages[0].Poll; len(got.Options) != 2 || got.Options[1].Name != "Tacos" {
		t.Errorf("want Pizza and Tacos once each, got %+v", got)
	}
	// History redelivers the poll as first sent. The added option stays.
	seedPoll(t, s, "Pizza")
	if got := votesFor(t, s); len(got) != 2 {
		t.Errorf("a redelivered poll dropped an added option: %v", got)
	}
}

// Whichever copy arrives first, a view-once message is never downloadable.
func TestViewOnceNeverBecomesDownloadable(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	withMedia := msg("A1", chat, "[image]", at)
	withMedia.MediaType, withMedia.MediaURL, withMedia.MediaKey = "image", "/v/t62/x.enc?oh=1", []byte{1}
	once := msg("A1", chat, "[view-once photo]", at)
	once.ViewOnce = true

	for name, order := range map[string][]StoredMessage{
		"view-once first": {once, withMedia},
		"view-once last":  {withMedia, once},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			seed(t, s, order...)
			if _, err := s.GetMedia(context.Background(), chat, "A1"); err == nil || !strings.Contains(err.Error(), "viewed once") {
				t.Errorf("want the attachment refused, got %v", err)
			}
			if got := list(t, s, MessageFilter{ChatJID: chat}).Messages; !got[0].ViewOnce || got[0].MediaType != "" {
				t.Errorf("want the message marked view-once with no attachment, got %+v", got[0])
			}
		})
	}
}

// Deleting a mention or a poll removes who was mentioned and the options.
func TestDeletionErasesMentionsAndOptions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	m := msg("A1", chat, "[poll] Lunch? @123", time.Unix(1_700_000_000, 0))
	m.PollOptions, m.MentionJIDs = []string{"Pizza"}, []string{"123@lid"}
	seed(t, s, m)
	if _, err := s.MarkDeleted(ctx, chat, "A1", time.Now()); err != nil {
		t.Fatal(err)
	}
	var mentions, options string
	if err := s.db.QueryRow(`SELECT mentions, poll_options FROM messages WHERE id = 'A1'`).Scan(&mentions, &options); err != nil {
		t.Fatal(err)
	}
	if mentions != "" || options != "" {
		t.Errorf("a deleted message kept %q and %q", mentions, options)
	}
}
