package wa

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

// These feed record the shapes whatsmeow hands over, live and from history,
// and check what a reader then sees.

var (
	group = types.NewJID("120363000000000001", types.GroupServer)
	ana   = types.NewJID("46700000001", types.DefaultUserServer)
	bo    = types.NewJID("46700000002", types.DefaultUserServer)
	t0    = time.Unix(1_700_000_000, 0)
)

func testClient(t *testing.T) *Client {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return &Client{st: st, dataDir: dir, out: io.Discard}
}

func info(id string, from types.JID, at time.Time) types.MessageInfo {
	return types.MessageInfo{
		MessageSource: types.MessageSource{Chat: group, Sender: from, IsGroup: true},
		ID:            id,
		Timestamp:     at,
	}
}

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func key(id string) *waCommon.MessageKey {
	return &waCommon.MessageKey{RemoteJID: proto.String(group.String()), ID: proto.String(id)}
}

func read(t *testing.T, c *Client, reactions bool) []store.Message {
	t.Helper()
	page, err := c.st.ListMessages(context.Background(), store.MessageFilter{ChatJID: group.String(), IncludeReactions: reactions})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return page.Messages
}

func edit(id, newText string, at time.Time) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           key(id),
		EditedMessage: text(newText),
		TimestampMS:   proto.Int64(at.UnixMilli()),
	}}
}

// whatsmeow hands an edit over as a protocol message, often still inside its
// editedMessage envelope. Both must correct the original, not add a blank.
func TestEditCorrectsTheOriginal(t *testing.T) {
	for name, wrap := range map[string]func(*waE2E.Message) *waE2E.Message{
		"bare": func(m *waE2E.Message) *waE2E.Message { return m },
		"wrapped": func(m *waE2E.Message) *waE2E.Message {
			return &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: m}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := testClient(t)
			ctx := context.Background()
			c.record(ctx, info("A1", ana, t0), unwrap(text("see you at 7")), false)
			if got := c.record(ctx, info("E1", ana, t0.Add(time.Minute)), unwrap(wrap(edit("A1", "see you at 8", t0.Add(time.Minute)))), false); got != changed {
				t.Fatalf("an edit must change the original, got outcome %d", got)
			}

			got := read(t, c, false)
			if len(got) != 1 || got[0].ID != "A1" || got[0].Content != "see you at 8" || !got[0].Edited {
				t.Fatalf("want A1 corrected and marked edited, got %+v", got)
			}
		})
	}
}

// Someone else in the group can send an edit naming your message. The phone
// ignores it, and so must the archive.
func TestOnlyTheAuthorCanEdit(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), text("I will pay on Friday"), false)
	c.record(ctx, info("E1", bo, t0.Add(time.Minute)), edit("A1", "I will never pay", t0.Add(time.Minute)), false)

	if got := read(t, c, false); got[0].Content != "I will pay on Friday" || got[0].Edited {
		t.Fatalf("an edit by someone else was applied: %+v", got[0])
	}

	// Her other address, the LID, is still her.
	lid := types.NewJID("99887766", types.HiddenUserServer)
	in := info("E2", lid, t0.Add(2*time.Minute))
	in.SenderAlt = ana
	c.record(ctx, in, edit("A1", "I will pay on Monday", t0.Add(2*time.Minute)), false)
	if got := read(t, c, false); got[0].Content != "I will pay on Monday" {
		t.Fatalf("an edit from the author's other address was refused: %+v", got[0])
	}
}

func TestDeletionRemovesTheMessageAndItsFile(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("the plan"), DirectPath: proto.String("/v/t62/x.enc?oh=1"), MediaKey: []byte{1},
	}}, false)

	file := filepath.Join(c.dataDir, "media", "chat", "A1.jpg")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("jpeg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.st.SetMediaPath(ctx, group.String(), "A1", file); err != nil {
		t.Fatal(err)
	}

	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: key("A1"),
	}}
	c.record(ctx, info("D1", ana, t0.Add(time.Minute)), revoke, false)

	if got := read(t, c, false); len(got) != 0 {
		t.Fatalf("want the deleted message gone and no stray line, got %+v", got)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the downloaded file of a deleted message is still on disk: %v", err)
	}
}

// Bookkeeping arrives as messages too. None of it was written by anyone.
func TestBookkeepingIsNotStored(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()

	for name, m := range map[string]*waE2E.Message{
		"disappearing timer": {ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}},
		"history notice":     {ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum()}},
		"key exchange only": {
			SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{GroupID: proto.String(group.String())},
			MessageContextInfo:           &waE2E.MessageContextInfo{},
		},
		"answer to an event": {EncEventResponseMessage: &waE2E.EncEventResponseMessage{
			EventCreationMessageKey: key("EV1"), EncPayload: []byte{1}, EncIV: []byte{2},
		}},
	} {
		if got := c.record(ctx, info(name, ana, t0), m, false); got != ignored {
			t.Errorf("%s: want ignored, got outcome %d", name, got)
		}
	}
	if got := read(t, c, false); len(got) != 0 {
		t.Fatalf("bookkeeping was stored as messages: %+v", got)
	}

	// A key exchange riding along with real text is a real message.
	m := text("hello all")
	m.SenderKeyDistributionMessage = &waE2E.SenderKeyDistributionMessage{GroupID: proto.String(group.String())}
	c.record(ctx, info("A1", ana, t0), m, false)
	if got := read(t, c, false); len(got) != 1 || got[0].Content != "hello all" {
		t.Fatalf("a message with a key exchange attached was lost: %+v", got)
	}
}

func TestReactionsAttachToTheMessage(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), text("we got it"), false)
	c.record(ctx, info("R1", bo, t0.Add(time.Minute)), &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: key("A1"), Text: proto.String("🎉"), SenderTimestampMS: proto.Int64(t0.Add(time.Minute).UnixMilli()),
	}}, false)

	got := read(t, c, false)
	if len(got) != 1 || got[0].Reactions != nil {
		t.Fatalf("a reaction must not be a message: %+v", got)
	}
	got = read(t, c, true)
	if r := got[0].Reactions; len(r) != 1 || r[0].Emoji != "🎉" || r[0].SenderJID != bo.String() {
		t.Fatalf("want Bo's 🎉 on the message, got %+v", r)
	}
}

func TestReplyKeepsWhatItAnswers(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), text("Thursday or Friday?"), false)
	c.record(ctx, info("A2", bo, t0.Add(time.Minute)), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("Friday"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("A1")},
	}}, false)

	for _, m := range read(t, c, false) {
		if m.ID == "A2" && (m.QuotedID != "A1" || m.QuotedText != "Thursday or Friday?") {
			t.Fatalf("want the reply to point at A1, got %+v", m)
		}
	}
}

// The history path: senders from the participant field, envelopes removed,
// names kept, and the group never named as the author.
func TestHistoryIsReadLikeLiveMessages(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()

	web := func(id string, m *waE2E.Message, participant, push string) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key:              key(id),
			Message:          m,
			MessageTimestamp: proto.Uint64(uint64(t0.Unix())),
			Participant:      proto.String(participant),
			PushName:         proto.String(push),
		}}
	}
	// A document with a caption, in a chat with disappearing messages on.
	doc := &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
		DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				Caption: proto.String("signed copy"), FileName: proto.String("contract.pdf"),
				DirectPath: proto.String("/v/t62/doc.enc?oh=1"), MediaKey: []byte{1},
			},
		}},
	}}}

	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{
			ID:   proto.String(group.String()),
			Name: proto.String("Lease"),
			Messages: []*waHistorySync.HistorySyncMsg{
				web("H1", doc, ana.String(), "Ana"),
				web("H2", text("no sender recorded"), "", "46700000003"),
			},
		}},
	}})

	byID := map[string]store.Message{}
	for _, m := range read(t, c, false) {
		byID[m.ID] = m
	}
	h1 := byID["H1"]
	if h1.SenderJID != ana.String() || h1.SenderName != "Ana" {
		t.Errorf("want Ana as sender from the participant field, got %q %q", h1.SenderJID, h1.SenderName)
	}
	if h1.MsgType != "document" || h1.Content != "signed copy" || h1.MediaType != "document" || h1.Filename != "contract.pdf" {
		t.Errorf("want the document unwrapped, got %+v", h1)
	}
	if media, err := c.st.GetMedia(ctx, group.String(), "H1"); err != nil || directPath(media.MediaURL) != "/v/t62/doc.enc?oh=1" {
		t.Errorf("want the direct path stored for download, got %+v %v", media, err)
	}

	if h2 := byID["H2"]; h2.SenderJID != "" {
		t.Errorf("a group must never be named as the sender, got %q", h2.SenderJID)
	}
	if got, _, _ := c.st.SearchContacts(ctx, "46700000003", 10); len(got) != 0 {
		t.Errorf("a number in the push name field was stored as a name: %+v", got)
	}
}

func TestHistorySender(t *testing.T) {
	own := types.NewJID("46700000009", types.DefaultUserServer)
	dm := types.NewJID("46700000005", types.DefaultUserServer)
	wm := func(fromMe bool, participant, keyParticipant string) *waWeb.WebMessageInfo {
		return &waWeb.WebMessageInfo{
			Key:         &waCommon.MessageKey{ID: proto.String("X"), FromMe: proto.Bool(fromMe), Participant: proto.String(keyParticipant)},
			Participant: proto.String(participant),
		}
	}
	cases := []struct {
		name string
		chat types.JID
		msg  *waWeb.WebMessageInfo
		want string
	}{
		{"mine", group, wm(true, "", ""), own.String()},
		{"direct chat", dm, wm(false, "", ""), dm.String()},
		{"group participant field", group, wm(false, ana.String(), ""), ana.String()},
		{"group key participant", group, wm(false, "", bo.String()), bo.String()},
		{"group, nobody recorded", group, wm(false, "", ""), ""},
	}
	for _, tc := range cases {
		got := historyInfo(tc.chat, tc.msg, own).Sender
		s := ""
		if !got.IsEmpty() {
			s = got.String()
		}
		if s != tc.want {
			t.Errorf("%s: want sender %q, got %q", tc.name, tc.want, s)
		}
	}
}

func TestUsableName(t *testing.T) {
	for in, want := range map[string]bool{
		"Ana": true, "🌸": true, "Ana 2": true,
		"": false, "  ": false, "46700000003": false, "+46 70-000 00 03": false, "123@lid": false,
	} {
		if got := usableName(in); got != want {
			t.Errorf("usableName(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDirectPathKeepsTheSignature(t *testing.T) {
	for in, want := range map[string]string{
		"/v/t62.7118-24/x.enc?ccb=11-4&oh=01&oe=68":                             "/v/t62.7118-24/x.enc?ccb=11-4&oh=01&oe=68",
		"https://mmg.whatsapp.net/v/t62.7118-24/x.enc?ccb=11-4&oh=01&mms3=true": "/v/t62.7118-24/x.enc?ccb=11-4&oh=01&mms3=true",
	} {
		if got := directPath(in); got != want {
			t.Errorf("directPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func hashOf(name string) []byte {
	sum := sha256.Sum256([]byte(name))
	return sum[:]
}

func lunchPoll() *waE2E.Message {
	return &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
		Name: proto.String("Lunch on Friday?"),
		Options: []*waE2E.PollCreationMessage_Option{
			{OptionName: proto.String("Pizza")}, {OptionName: proto.String("Sushi")},
		},
		SelectableOptionsCount: proto.Uint32(1),
	}}
}

// votes is a stand-in for whatsmeow's decryption, which needs the poll's key
// from a real session: each vote message id maps to what it chose.
func votes(c *Client, chosen map[string][]string) {
	c.decryptVote = func(_ context.Context, evt *events.Message) (*waE2E.PollVoteMessage, error) {
		names, ok := chosen[evt.Info.ID]
		if !ok {
			return nil, errors.New("no key for this poll")
		}
		v := &waE2E.PollVoteMessage{}
		for _, n := range names {
			v.SelectedOptions = append(v.SelectedOptions, hashOf(n))
		}
		return v, nil
	}
}

func vote(pollID string, at time.Time) *waE2E.Message {
	return &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
		PollCreationMessageKey: key(pollID),
		Vote:                   &waE2E.PollEncValue{EncPayload: []byte{1}, EncIV: []byte{2}},
		SenderTimestampMS:      proto.Int64(at.UnixMilli()),
	}}
}

func tally(m store.Message) map[string][]string {
	out := map[string][]string{}
	if m.Poll == nil {
		return nil
	}
	for _, o := range m.Poll.Options {
		out[o.Name] = []string{}
		for _, v := range o.Voters {
			out[o.Name] = append(out[o.Name], v.SenderJID)
		}
	}
	return out
}

// A poll reads as its question and options, and a vote changes the poll's
// count instead of becoming a message.
func TestVotesCountOnThePoll(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	votes(c, map[string][]string{"V1": {"Pizza"}, "V2": {"Sushi"}, "V3": {"Pizza"}})

	c.record(ctx, info("P1", ana, t0), lunchPoll(), false)
	c.record(ctx, info("V1", bo, t0.Add(time.Minute)), vote("P1", t0.Add(time.Minute)), false)
	c.record(ctx, info("V2", ana, t0.Add(2*time.Minute)), vote("P1", t0.Add(2*time.Minute)), false)
	// Ana changes her mind.
	c.record(ctx, info("V3", ana, t0.Add(3*time.Minute)), vote("P1", t0.Add(3*time.Minute)), false)
	// A vote that cannot be read is dropped, not stored as a blank message.
	if got := c.record(ctx, info("V4", bo, t0.Add(4*time.Minute)), vote("P1", t0.Add(4*time.Minute)), false); got != ignored {
		t.Errorf("an unreadable vote must be ignored, got outcome %d", got)
	}

	got := read(t, c, false)
	if len(got) != 1 {
		t.Fatalf("votes must not be messages, got %+v", got)
	}
	p := got[0]
	if p.MsgType != "poll" || p.Content != "[poll] Lunch on Friday?\n- Pizza\n- Sushi" {
		t.Errorf("want the poll as text, got %q %q", p.MsgType, p.Content)
	}
	want := map[string][]string{"Pizza": {bo.String(), ana.String()}, "Sushi": {}}
	if diff := tally(p); !reflect.DeepEqual(diff, want) {
		t.Errorf("want %v, got %v", want, diff)
	}
}

// History delivers votes already decrypted, on the poll itself.
func TestHistoryVotesCountOnThePoll(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	update := func(voter types.JID, at time.Time, chosen ...string) *waWeb.PollUpdate {
		v := &waE2E.PollVoteMessage{}
		for _, n := range chosen {
			v.SelectedOptions = append(v.SelectedOptions, hashOf(n))
		}
		return &waWeb.PollUpdate{
			PollUpdateMessageKey: &waCommon.MessageKey{ID: proto.String("U" + voter.User), Participant: proto.String(voter.String())},
			Vote:                 v,
			SenderTimestampMS:    proto.Int64(at.UnixMilli()),
		}
	}
	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(group.String()),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
				Key:              key("P1"),
				Message:          lunchPoll(),
				MessageTimestamp: proto.Uint64(uint64(t0.Unix())),
				Participant:      proto.String(ana.String()),
				PollUpdates: []*waWeb.PollUpdate{
					update(ana, t0.Add(time.Minute), "Sushi"),
					update(bo, t0.Add(time.Minute), "Pizza", "Sushi"),
				},
			}}},
		}},
	}})

	got := read(t, c, false)
	want := map[string][]string{"Pizza": {bo.String()}, "Sushi": {ana.String(), bo.String()}}
	if len(got) != 1 || !reflect.DeepEqual(tally(got[0]), want) {
		t.Fatalf("want %v from history, got %+v", want, got)
	}
}

// Someone can add an option to a poll after it is sent, and vote for it.
func TestAddedOptionCanBeVotedFor(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	votes(c, map[string][]string{"V1": {"Tacos"}})

	c.record(ctx, info("P1", ana, t0), lunchPoll(), false)
	add := &waE2E.Message{PollAddOptionMessage: &waE2E.PollAddOptionMessage{
		PollCreationMessageKey: key("P1"),
		AddOption:              &waE2E.PollCreationMessage_Option{OptionName: proto.String("Tacos")},
	}}
	if got := c.record(ctx, info("A1", bo, t0.Add(time.Minute)), add, false); got != changed {
		t.Fatalf("adding an option must change the poll, got outcome %d", got)
	}
	c.record(ctx, info("V1", bo, t0.Add(2*time.Minute)), vote("P1", t0.Add(2*time.Minute)), false)

	got := read(t, c, false)
	want := map[string][]string{"Pizza": {}, "Sushi": {}, "Tacos": {bo.String()}}
	if len(got) != 1 || !reflect.DeepEqual(tally(got[0]), want) {
		t.Fatalf("want %v, got %+v", want, got)
	}
}

// Every version of the poll message is a poll.
func TestEveryPollVersionIsAPoll(t *testing.T) {
	p := lunchPoll().GetPollCreationMessageV3()
	for name, m := range map[string]*waE2E.Message{
		"v1": {PollCreationMessage: p},
		"v2": {PollCreationMessageV2: p},
		"v3": {PollCreationMessageV3: p},
		"v4": {PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessage: p}}},
		"v5": {PollCreationMessageV5: p},
		"v6": {PollCreationMessageV6: p},
	} {
		if messageType(m) != "poll" || !strings.HasPrefix(ExtractText(m), "[poll] Lunch on Friday?") || len(pollOptions(m)) != 2 {
			t.Errorf("%s: want a poll, got %q %q %v", name, messageType(m), ExtractText(m), pollOptions(m))
		}
	}
}

// A view-once photo is recorded as one, without anything that would let it
// be opened again.
func TestViewOnceIsMarkedAndNeverKept(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	photo := &waE2E.ImageMessage{
		Caption: proto.String("guess where"), DirectPath: proto.String("/v/t62/x.enc?oh=1"), MediaKey: []byte{1},
	}

	// From history, still in its envelope.
	in, once := peel(&waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: photo}}})
	c.record(ctx, info("A1", ana, t0), in, once)
	// Live, where whatsmeow has taken the envelope off and says so.
	c.onMessage(ctx, &events.Message{Info: info("A2", ana, t0.Add(time.Minute)), Message: &waE2E.Message{ImageMessage: photo}, IsViewOnce: true})
	// Sent to this account: a linked device gets nothing but the mark.
	c.onUnavailable(ctx, &events.UndecryptableMessage{Info: info("A3", bo, t0.Add(2*time.Minute)), IsUnavailable: true, UnavailableType: events.UnavailableTypeViewOnce})
	// A message that merely failed to decrypt is retried by whatsmeow, not recorded.
	c.onUnavailable(ctx, &events.UndecryptableMessage{Info: info("A4", bo, t0.Add(3*time.Minute))})

	got := map[string]store.Message{}
	for _, m := range read(t, c, false) {
		got[m.ID] = m
	}
	if len(got) != 3 {
		t.Fatalf("want three view-once messages, got %+v", got)
	}
	for _, id := range []string{"A1", "A2"} {
		if m := got[id]; !m.ViewOnce || m.Content != "[view-once photo] guess where" || m.MediaType != "" {
			t.Errorf("%s: want a view-once photo with no attachment, got %+v", id, m)
		}
		if _, err := c.st.GetMedia(ctx, group.String(), id); err == nil || !strings.Contains(err.Error(), "viewed once") {
			t.Errorf("%s: a view-once attachment must not be downloadable, got %v", id, err)
		}
	}
	if m := got["A3"]; !m.ViewOnce || m.MsgType != "view_once" || !strings.Contains(m.Content, "only be opened on the phone") {
		t.Errorf("want the view-once mark for a message the phone kept, got %+v", m)
	}

	// The same photo redelivered without its envelope does not gain one.
	c.record(ctx, info("A1", ana, t0), &waE2E.Message{ImageMessage: photo}, false)
	if _, err := c.st.GetMedia(ctx, group.String(), "A1"); err == nil {
		t.Errorf("a redelivered copy made a view-once photo downloadable")
	}
}

// Bots carry buttons in the view-once envelope. Those are not view-once.
func TestButtonsInAViewOnceEnvelopeAreNotViewOnce(t *testing.T) {
	c := testClient(t)
	in, once := peel(&waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
		InteractiveMessage: &waE2E.InteractiveMessage{Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Your order shipped")}},
	}}})
	c.record(context.Background(), info("A1", ana, t0), in, once)
	if got := read(t, c, false); len(got) != 1 || got[0].ViewOnce || got[0].Content != "Your order shipped" {
		t.Fatalf("want the message as text, not view-once: %+v", got)
	}
}

type fakeSTT struct{}

func (fakeSTT) Transcribe(context.Context, []byte, string) (string, error) { return "", nil }
func (fakeSTT) Name() string                                               { return "fake" }

func TestViewOnceVoiceNoteIsNotTranscribed(t *testing.T) {
	c := testClient(t)
	c.stt = fakeSTT{}
	voice := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true)}}
	if !c.transcribes(voice, false) {
		t.Fatal("an ordinary voice note should be transcribed")
	}
	if c.transcribes(voice, true) {
		t.Error("a view-once voice note was sent for transcription")
	}
	if c.transcribes(&waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), ViewOnce: proto.Bool(true)}}, false) {
		t.Error("a voice note flagged view-once was sent for transcription")
	}
}

// A mention reads as the person's name, and only what WhatsApp marked as a
// mention is touched.
func TestMentionsReadAsNames(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	lid := types.NewJID("123456789012345", types.HiddenUserServer)
	stranger := types.NewJID("99999999", types.HiddenUserServer)
	_ = c.st.UpsertContact(ctx, store.Contact{JID: ana.String(), FullName: "Ana Lima"})
	_ = c.st.UpsertContact(ctx, store.Contact{JID: lid.String(), PushName: "Bo"})

	c.record(ctx, info("A1", ana, t0), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("@46700000001 and @123456789012345, ask @99999999. Order @4670000000123 is late"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{
			ana.String(), types.JID{User: lid.User, Server: types.HiddenUserServer, Device: 5}.String(), stranger.String(), ana.String(),
		}},
	}}, false)

	got := read(t, c, false)
	if len(got) != 1 {
		t.Fatalf("want one message, got %+v", got)
	}
	m := got[0]
	if want := "@Ana Lima and @Bo, ask @99999999. Order @4670000000123 is late"; m.Content != want {
		t.Errorf("want %q, got %q", want, m.Content)
	}
	want := []store.Mention{{JID: ana.String(), Name: "Ana Lima"}, {JID: lid.String(), Name: "Bo"}, {JID: stranger.String()}}
	if !reflect.DeepEqual(m.Mentions, want) {
		t.Errorf("want mentions %+v, got %+v", want, m.Mentions)
	}

	// Search reads the same way.
	found, _, err := c.st.Search(ctx, "late", "", 10)
	if err != nil || len(found) != 1 || !strings.HasPrefix(found[0].Content, "@Ana Lima and @Bo") || !strings.Contains(found[0].Snippet, "@Ana Lima and @Bo") {
		t.Errorf("want names in search results too, got %+v %v", found, err)
	}

	// An edit replaces who is mentioned along with the text.
	c.record(ctx, info("E1", ana, t0.Add(time.Minute)), &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: key("A1"),
		EditedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("only @123456789012345"),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{lid.String()}},
		}},
		TimestampMS: proto.Int64(t0.Add(time.Minute).UnixMilli()),
	}}, false)
	if m := read(t, c, false)[0]; m.Content != "only @Bo" || len(m.Mentions) != 1 {
		t.Errorf("want the edit's mentions, got %q %+v", m.Content, m.Mentions)
	}
	// History redelivers the original. The edit's mentions stay.
	c.record(ctx, info("A1", ana, t0), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("@46700000001"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{ana.String()}},
	}}, false)
	if m := read(t, c, false)[0]; m.Content != "only @Bo" || len(m.Mentions) != 1 || m.Mentions[0].Name != "Bo" {
		t.Errorf("a redelivered original undid the edit's mentions: %q %+v", m.Content, m.Mentions)
	}
}

// Bot replies and animated stickers come in envelopes of their own.
func TestEveryEnvelopeIsOpened(t *testing.T) {
	for name, m := range map[string]*waE2E.Message{
		"bot":     {BotInvokeMessage: &waE2E.FutureProofMessage{Message: text("from the bot")}},
		"sticker": {LottieStickerMessage: &waE2E.FutureProofMessage{Message: text("from the bot")}},
	} {
		if got := ExtractText(unwrap(m)); got != "from the bot" {
			t.Errorf("%s: want the inner message, got %q", name, got)
		}
	}
}
