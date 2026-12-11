package wa

import (
	"context"
	"io"
	"os"
	"path/filepath"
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
			c.record(ctx, info("A1", ana, t0), unwrap(text("see you at 7")))
			if got := c.record(ctx, info("E1", ana, t0.Add(time.Minute)), unwrap(wrap(edit("A1", "see you at 8", t0.Add(time.Minute))))); got != changed {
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
	c.record(ctx, info("A1", ana, t0), text("I will pay on Friday"))
	c.record(ctx, info("E1", bo, t0.Add(time.Minute)), edit("A1", "I will never pay", t0.Add(time.Minute)))

	if got := read(t, c, false); got[0].Content != "I will pay on Friday" || got[0].Edited {
		t.Fatalf("an edit by someone else was applied: %+v", got[0])
	}

	// Her other address, the LID, is still her.
	lid := types.NewJID("99887766", types.HiddenUserServer)
	in := info("E2", lid, t0.Add(2*time.Minute))
	in.SenderAlt = ana
	c.record(ctx, in, edit("A1", "I will pay on Monday", t0.Add(2*time.Minute)))
	if got := read(t, c, false); got[0].Content != "I will pay on Monday" {
		t.Fatalf("an edit from the author's other address was refused: %+v", got[0])
	}
}

func TestDeletionRemovesTheMessageAndItsFile(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("the plan"), DirectPath: proto.String("/v/t62/x.enc?oh=1"), MediaKey: []byte{1},
	}})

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
	c.record(ctx, info("D1", ana, t0.Add(time.Minute)), revoke)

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
	} {
		if got := c.record(ctx, info(name, ana, t0), m); got != ignored {
			t.Errorf("%s: want ignored, got outcome %d", name, got)
		}
	}
	if got := read(t, c, false); len(got) != 0 {
		t.Fatalf("bookkeeping was stored as messages: %+v", got)
	}

	// A key exchange riding along with real text is a real message.
	m := text("hello all")
	m.SenderKeyDistributionMessage = &waE2E.SenderKeyDistributionMessage{GroupID: proto.String(group.String())}
	c.record(ctx, info("A1", ana, t0), m)
	if got := read(t, c, false); len(got) != 1 || got[0].Content != "hello all" {
		t.Fatalf("a message with a key exchange attached was lost: %+v", got)
	}
}

func TestReactionsAttachToTheMessage(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	c.record(ctx, info("A1", ana, t0), text("we got it"))
	c.record(ctx, info("R1", bo, t0.Add(time.Minute)), &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: key("A1"), Text: proto.String("🎉"), SenderTimestampMS: proto.Int64(t0.Add(time.Minute).UnixMilli()),
	}})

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
	c.record(ctx, info("A1", ana, t0), text("Thursday or Friday?"))
	c.record(ctx, info("A2", bo, t0.Add(time.Minute)), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("Friday"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("A1")},
	}})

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
	if got, _ := c.st.SearchContacts(ctx, "46700000003", 10); len(got) != 0 {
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
