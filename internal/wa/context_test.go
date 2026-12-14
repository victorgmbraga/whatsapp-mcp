package wa

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

func TestHistoryAndLiveAddresses(t *testing.T) {
	ctx := t.Context()
	lid := types.NewJID("888", types.HiddenUserServer)
	for _, source := range []string{"history_mapping", "history_conversation", "incoming", "outgoing"} {
		t.Run(source, func(t *testing.T) {
			c := testClient(t)
			conv := &waHistorySync.Conversation{ID: proto.String(ana.String()), EndOfHistoryTransferType: waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY.Enum(),
				Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: key("old"), Message: text("history"), MessageTimestamp: proto.Uint64(uint64(t0.Unix()))}}}}
			batch := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{conv}}
			live := types.MessageInfo{MessageSource: types.MessageSource{Sender: lid, Chat: lid}, ID: "new", Timestamp: t0}
			switch source {
			case "history_mapping":
				batch.PhoneNumberToLidMappings = []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: conv.ID, LidJID: proto.String(lid.String())}}
			case "history_conversation":
				conv.LidJID = proto.String(lid.String())
			case "incoming":
				live.SenderAlt = ana
			case "outgoing":
				live.IsFromMe = true
				live.Sender = bo
				live.SenderAlt = bo
				live.RecipientAlt = ana
			}
			c.onHistorySync(ctx, &events.HistorySync{Data: batch})
			c.onUnavailable(ctx, &events.UndecryptableMessage{Info: live})
			if h, err := c.st.History(ctx, lid.String()); err != nil || h.Missing != 1 {
				t.Fatalf("missing %+v %v", h, err)
			}
			c.onMessage(ctx, &events.Message{Info: live, Message: text("live")})
			p, err := c.st.ListMessages(ctx, store.MessageFilter{ChatJID: ana.String()})
			if err != nil || p.Total != 2 || p.LinkedJID != lid.String() || p.Import != "partial" || p.Missing != 0 {
				t.Fatalf("combined history %+v %v", p, err)
			}
		})
	}
}

func TestGroupDetails(t *testing.T) {
	c := testClient(t)
	if err := c.st.UpsertContact(t.Context(), store.Contact{JID: ana.String(), FullName: "Ana"}); err != nil {
		t.Fatal(err)
	}
	g, err := c.groupDetails(t.Context(), &types.GroupInfo{OwnerJID: ana, GroupName: types.GroupName{Name: "Class"}, GroupTopic: types.GroupTopic{Topic: "Schedule"}, GroupAnnounce: types.GroupAnnounce{IsAnnounce: true}, Participants: []types.GroupParticipant{{JID: ana, IsSuperAdmin: true}, {JID: bo, DisplayName: "Bo"}}})
	if err != nil || g.Subject != "Class" || g.Description != "Schedule" || !g.AdminsOnlyPosting || g.Owner != ana.String() || len(g.Members) != 2 || !g.Members[0].Admin || g.Members[0].Name != "Ana" || g.Members[1].Name != "Bo" {
		t.Fatalf("%+v %v", g, err)
	}
}

type pictureTransport func(*http.Request) (*http.Response, error)

func (fn pictureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestPictureOnlyFromWhatsApp(t *testing.T) {
	const cdn = "https://pps.whatsapp.net/profile"
	for _, test := range []struct {
		url    string
		status int
		body   string
		ok     bool
	}{
		{cdn, 200, "\xff\xd8\xffjpeg", true},
		{cdn, 302, "", false},
		{cdn, 200, "html", false},
		{cdn, 200, "\xff\xd8\xff" + strings.Repeat("x", 2<<20), false},
		{"https://badwhatsapp.net/profile", 200, "", false},
		{"http://pps.whatsapp.net/profile", 200, "", false},
	} {
		_, err := fetchPicture(context.Background(), test.url, pictureTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != cdn {
				t.Fatal("unexpected request")
			}
			return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
		}))
		if (err == nil) != test.ok {
			t.Errorf("%s %d: %v", test.url, test.status, err)
		}
	}
}

func TestDownloadTypeRecognizedByWhatsmeow(t *testing.T) {
	for _, kind := range []whatsmeow.MediaType{whatsmeow.MediaAudio, whatsmeow.MediaVideo, whatsmeow.MediaDocument, whatsmeow.MediaImage} {
		if got := whatsmeow.GetMediaType(&mediaDownloadable{mediaType: kind}); got != kind {
			t.Fatalf("%q returned %q", kind, got)
		}
	}
}

func TestClosedQRChannelCannotClaimSuccess(t *testing.T) {
	c := testClient(t)
	for _, event := range []string{"", "err-client-outdated", "err-unexpected-state"} {
		ch := make(chan whatsmeow.QRChannelItem, 1)
		if event != "" {
			ch <- whatsmeow.QRChannelItem{Event: event}
		}
		close(ch)
		if err := c.waitForPairing(t.Context(), ch); err == nil {
			t.Fatalf("%q reported a link", event)
		}
	}
}

func TestChangesAcrossDirectAddresses(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	lid := types.NewJID("8877", types.HiddenUserServer)
	send := func(chat types.JID, id string, m *waE2E.Message) {
		c.onMessage(ctx, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: t0}, Message: m})
	}
	send(ana, "a", text("old"))
	if err := c.st.ObserveLink(ctx, lid.String(), ana.String()); err != nil {
		t.Fatal(err)
	}
	send(lid, "e", edit("a", "corrected", t0))
	if p, err := c.st.ListMessages(ctx, store.MessageFilter{ChatJID: lid.String()}); err != nil || p.Total != 1 || p.Messages[0].Content != "corrected" {
		t.Fatalf("edit %+v %v", p, err)
	}
	for _, id := range []string{"r", "control", "b"} {
		if err := c.st.RecordGap(ctx, ana.String(), id); err != nil {
			t.Fatal(err)
		}
	}
	send(lid, "r", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("a"), Text: proto.String("👍")}})
	send(lid, "control", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}})
	send(lid, "b", text("second"))
	p, err := c.st.SearchFiltered(ctx, "", store.MessageFilter{ChatJID: ana.String(), Reaction: "👍"})
	if err != nil || len(p.Messages) != 1 || p.Messages[0].Content != "corrected" || p.Missing != 0 {
		t.Fatalf("reaction and gaps %+v %v", p, err)
	}
	send(ana, "remove", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("a"), Text: proto.String("")}})
	if p, err := c.st.SearchFiltered(ctx, "", store.MessageFilter{Reaction: "👍"}); err != nil || len(p.Messages) != 0 {
		t.Fatalf("withdrawn %+v %v", p, err)
	}
	for _, id := range []string{"a", "future"} {
		send(lid, "d"+id, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: key(id)}})
		for _, chat := range []types.JID{ana, lid} {
			send(chat, id, text("old"))
			if _, err := c.st.GetMedia(ctx, chat.String(), id); err == nil {
				t.Fatalf("deleted %s still accessible in %s", id, chat)
			}
		}
	}
	if p, err := c.st.ListMessages(ctx, store.MessageFilter{}); err != nil || p.Total != 1 || p.Messages[0].ID != "b" {
		t.Fatalf("deletion %+v %v", p, err)
	}
}

func TestHistoryAttachedReactionsAndLegacyPhone(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	legacy := ana.User + "@c.us"
	lid := "888@lid"
	k := key("reaction")
	k.Participant = proto.String(bo.String())
	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: &legacy, LidJID: &lid}},
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(group.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
			Key: key("original"), Message: text("news"), Reactions: []*waWeb.Reaction{{Key: k, Text: proto.String("🎉"), SenderTimestampMS: proto.Int64(t0.UnixMilli())}},
		}}}}},
	}})
	if h, err := c.st.History(ctx, lid); err != nil || h.LinkedJID != ana.String() {
		t.Errorf("legacy link %+v %v", h, err)
	}
	p, err := c.st.SearchFiltered(ctx, "", store.MessageFilter{Reaction: "🎉"})
	if err != nil || len(p.Messages) != 1 || len(p.Messages[0].Reactions) != 1 || p.Messages[0].Reactions[0].SenderJID != bo.String() {
		t.Fatalf("attached reaction %+v %v", p, err)
	}
}

func TestAuthenticationRequiresConnectedEvent(t *testing.T) {
	c := testClient(t)
	c.authenticated = make(chan struct{}, 1)
	ch := make(chan whatsmeow.QRChannelItem, 1)
	ch <- whatsmeow.QRChannelSuccess
	close(ch)
	if err := c.waitForPairing(t.Context(), ch); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.WaitForAuthentication(ctx); err == nil {
		t.Fatal("QR acceptance alone confirmed authentication")
	}
	c.setConnected(true)
	c.setConnected(false)
	if err := c.WaitForAuthentication(ctx); err == nil {
		t.Fatal("a stale connection confirmed authentication")
	}
	c.setConnected(true)
	if err := c.WaitForAuthentication(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCachePublication(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	c.record(ctx, info("A", ana, t0), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/media")}}, false)
	dir := t.TempDir()
	paths := []string{dir + "/first", dir + "/second"}
	for _, p := range paths {
		if err := os.WriteFile(p, []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	results := make(chan Attachment, 2)
	for _, p := range paths {
		go func() {
			att, err := c.publishAttachment(ctx, group.String(), "A", p, Attachment{MediaType: "image"})
			if err != nil {
				t.Error(err)
			}
			results <- att
		}()
	}
	a, b := <-results, <-results
	if a.Path == "" || a.Path != b.Path {
		t.Fatalf("%v %v", a, b)
	}
	if _, err := os.Stat(a.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		if _, err := os.Stat(paths[1]); err != nil {
			t.Fatal("both downloads replaced the shared path")
		}
	}
}

func TestChangesBeforeOriginalAcrossAddresses(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	lid := types.NewJID("111", types.HiddenUserServer)
	if err := c.st.ObserveLink(ctx, lid.String(), ana.String()); err != nil {
		t.Fatal(err)
	}
	incoming := func(chat types.JID, id string, m *waE2E.Message) {
		c.onMessage(ctx, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: t0}, Message: m})
	}
	incoming(lid, "edit", edit("a", "corrected", t0))
	for _, id := range []string{"a", "b"} {
		incoming(lid, "r"+id, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key(id), Text: proto.String("👍")}})
		incoming(ana, id, text("original"))
	}
	p, err := c.st.ListMessages(ctx, store.MessageFilter{ChatJID: lid.String(), IncludeReactions: true})
	if err != nil || p.Total != 2 {
		t.Fatalf("unexpected total %d %v", p.Total, err)
	}
	for _, m := range p.Messages {
		if m.ChatJID != ana.String() || len(m.Reactions) != 1 || m.Reactions[0].SenderJID != ana.String() || (m.ID == "a" && m.Content != "corrected") {
			t.Fatalf("missed pending change %+v", m)
		}
	}
	incoming(lid, "unreact", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("a"), Text: proto.String("")}})
	hits, err := c.st.SearchFiltered(ctx, "", store.MessageFilter{Reaction: "👍"})
	if err != nil || len(hits.Messages) != 1 || hits.Messages[0].ID != "b" {
		t.Fatalf("reaction search %+v %v", hits, err)
	}
}

func TestOwnHistoryReactionWithdrawnByLID(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	c.wm = &whatsmeow.Client{Store: &waStore.Device{ID: &ana}}
	k := key("R")
	k.FromMe = proto.Bool(true)
	wm := &waWeb.WebMessageInfo{Key: key("A"), Message: text("ok"), Reactions: []*waWeb.Reaction{{Key: k, Text: proto.String("👍"), SenderTimestampMS: proto.Int64(t0.UnixMilli())}}}
	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
		ID: proto.String(group.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: wm}},
	}}}})
	if got := read(t, c, true); len(got) != 1 || len(got[0].Reactions) != 1 || !got[0].Reactions[0].IsFromMe {
		t.Fatalf("own reaction not imported: %+v", got)
	}
	in := info("remove", types.NewJID("5678", types.HiddenUserServer), t0)
	in.IsFromMe = true
	c.onMessage(ctx, &events.Message{Info: in, Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("A"), Text: proto.String("")}}})
	if got := read(t, c, true); len(got[0].Reactions) != 0 {
		t.Fatalf("withdrawn reaction still present: %+v", got)
	}
}

func TestPendingReactionAndEditAddressCombinations(t *testing.T) {
	lid := types.NewJID("111", types.HiddenUserServer)
	pair := []types.JID{ana, lid}
	for _, reactionChat := range pair {
		for _, editChat := range pair {
			for _, originalChat := range pair {
				ctx := t.Context()
				c := testClient(t)
				if err := c.st.ObserveLink(ctx, lid.String(), ana.String()); err != nil {
					t.Fatal(err)
				}
				incoming := func(chat types.JID, id string, m *waE2E.Message) {
					c.onMessage(ctx, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: t0}, Message: m})
				}
				incoming(reactionChat, "r", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("a"), Text: proto.String("👍")}})
				incoming(editChat, "e", edit("a", "corrected", t0))
				incoming(originalChat, "a", text("original"))
				p, err := c.st.SearchFiltered(ctx, "corrected", store.MessageFilter{ChatJID: originalChat.String(), Reaction: "👍"})
				if err != nil || len(p.Messages) != 1 || p.Messages[0].ChatJID != originalChat.String() || len(p.Messages[0].Reactions) != 1 {
					t.Errorf("reaction %s edit %s original %s: %+v %v", reactionChat, editChat, originalChat, p, err)
				}
			}
		}
	}
}
