package wa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/transcribe"
)

type stubSTT struct {
	name string
	fn   func(ctx context.Context, audio []byte, filename string) (string, error)
}

func (s *stubSTT) Name() string { return s.name }
func (s *stubSTT) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	return s.fn(ctx, audio, filename)
}

func TestNewRejectsNegativeMediaCacheMaxBytes(t *testing.T) {
	st := testClient(t).st
	_, err := New(t.Context(), Options{
		DataDir:            t.TempDir(),
		Store:              st,
		MediaCacheMaxBytes: -1,
	})
	if err == nil {
		t.Fatal("expected error for negative MediaCacheMaxBytes")
	}
}

func TestPlainLoggerNoANSIAndConcurrent(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	root := newPlainLogger(&buf, &mu, "whatsapp", "INFO")
	sub := root.Sub("DB")

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			root.Debugf("hidden %d", id)
			root.Infof("hello %d", id)
			sub.Warnf("warn %d", id)
			sub.Errorf("err %d", id)
		}(i)
	}
	wg.Wait()

	out := buf.String()
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\033") {
		t.Fatalf("unexpected ANSI escape sequence in logger output: %q", out)
	}
	if strings.Contains(out, "hidden") {
		t.Fatalf("debug line should be filtered at INFO level: %q", out)
	}
	if !strings.Contains(out, "[whatsapp INFO] hello") {
		t.Fatalf("missing root info log: %q", out)
	}
	if !strings.Contains(out, "[whatsapp/DB WARN] warn") || !strings.Contains(out, "[whatsapp/DB ERROR] err") {
		t.Fatalf("missing sublogger lines: %q", out)
	}
}

func TestPTTOnlyVoiceNotesAreTranscribed(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t)
	c.stt = &stubSTT{
		name: "groq/whisper-large-v3-turbo",
		fn: func(context.Context, []byte, string) (string, error) {
			calls.Add(1)
			return "spoken", nil
		},
	}
	c.downloadAudio = func(context.Context, *waE2E.AudioMessage) ([]byte, error) {
		return []byte("ogg-bytes"), nil
	}
	c.startTranscriptionWorkers()
	defer c.Disconnect()

	nonPTT := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(false), DirectPath: proto.String("/a")}}
	if c.transcribes(nonPTT, false) {
		t.Fatal("generic non-PTT audio must not be transcribed")
	}
	c.onMessage(t.Context(), &events.Message{Info: info("AUD1", ana, t0), Message: nonPTT})

	tooBigMeta := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), FileLength: proto.Uint64(maxTranscribeBytes + 1), DirectPath: proto.String("/b"),
	}}
	if c.transcribes(tooBigMeta, false) {
		t.Fatal("voice note larger than maxTranscribeBytes must not be transcribed")
	}

	viewOncePTT := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true), ViewOnce: proto.Bool(true)}}
	if c.transcribes(viewOncePTT, false) {
		t.Fatal("view-once PTT must not be transcribed")
	}
	c.onMessage(t.Context(), &events.Message{Info: info("AUD2", ana, t0.Add(time.Second)), Message: viewOncePTT, IsViewOnce: true})

	// FileLength == 0 in metadata, but downloaded payload > maxTranscribeBytes:
	// worker skips without calling Transcribe.
	oversizeInfo := info("AUD3", ana, t0.Add(2*time.Second))
	c.transcribeVoiceNote(t.Context(), oversizeInfo, &waE2E.AudioMessage{PTT: proto.Bool(true)})
	c.downloadAudio = func(context.Context, *waE2E.AudioMessage) ([]byte, error) {
		return make([]byte, maxTranscribeBytes+1), nil
	}
	c.transcribeVoiceNote(t.Context(), oversizeInfo, &waE2E.AudioMessage{PTT: proto.Bool(true)})

	if got := calls.Load(); got != 1 {
		// Only the first direct call (9 bytes) should have reached Transcribe;
		// non-PTT, view-once, and oversized payload must not.
		t.Fatalf("expected exactly 1 Transcribe call, got %d", got)
	}
}

func TestTranscriptionWorkerCountAndQueueFull(t *testing.T) {
	dir := t.TempDir()
	st := testClient(t).st

	localClient, err := New(t.Context(), Options{
		DataDir: filepath.Join(dir, "local"),
		Store:   st,
		Transcriber: &stubSTT{
			name: "local/whisper",
			fn:   func(context.Context, []byte, string) (string, error) { return "", nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer localClient.Disconnect()
	if localClient.sttQueue == nil || cap(localClient.sttQueue) != sttQueueSize {
		t.Fatalf("expected buffered queue of %d, got %v", sttQueueSize, localClient.sttQueue)
	}

	// Test queue-full behavior without blocking when workers are absent.
	var out bytes.Buffer
	qClient := &Client{
		st:       st,
		out:      &out,
		sttQueue: make(chan voiceJob, 1),
	}
	audio := &waE2E.AudioMessage{PTT: proto.Bool(true)}
	qClient.enqueueVoiceNote(info("V1", ana, t0), audio)
	qClient.enqueueVoiceNote(info("V2", ana, t0), audio)
	if !strings.Contains(out.String(), "queue full") {
		t.Fatalf("expected queue full log, got %q", out.String())
	}
}

func TestTranscriptionRetryBackoffAndDisconnectDrain(t *testing.T) {
	c := testClient(t)
	c.sttRetryBase = 5 * time.Millisecond

	var attempts atomic.Int32
	done := make(chan struct{})
	c.stt = &stubSTT{
		name: "groq/whisper-large-v3-turbo",
		fn: func(context.Context, []byte, string) (string, error) {
			n := attempts.Add(1)
			if n < 3 {
				return "", &transcribe.RetryableError{
					Err:        errors.New("rate limited"),
					RetryAfter: 10 * time.Millisecond,
				}
			}
			close(done)
			return "  meeting at four  ", nil
		},
	}
	c.downloadAudio = func(context.Context, *waE2E.AudioMessage) ([]byte, error) {
		return []byte("opus"), nil
	}
	c.startTranscriptionWorkers()

	ptt := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), DirectPath: proto.String("/v/ptt"), MediaKey: []byte{1},
	}}
	c.onMessage(t.Context(), &events.Message{Info: info("PTT1", ana, t0), Message: ptt})

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for transcription retries")
	}

	// Wait briefly for SetTranscript after Transcribe returns, or rely on Disconnect().
	c.Disconnect()

	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
	hits, _, err := c.st.Search(t.Context(), "meeting", group.String(), 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "PTT1" || hits[0].Transcript != "meeting at four" {
		t.Fatalf("expected persisted transcript in FTS, got %+v %v", hits, err)
	}

	// Permanent error stops after 1 attempt, and Disconnect aborts an in-flight backoff sleep immediately.
	c2 := testClient(t)
	c2.sttRetryBase = 10 * time.Second
	var permAttempts atomic.Int32
	c2.stt = &stubSTT{
		name: "groq/whisper-large-v3-turbo",
		fn: func(context.Context, []byte, string) (string, error) {
			permAttempts.Add(1)
			return "", errors.New("bad audio")
		},
	}
	c2.downloadAudio = func(context.Context, *waE2E.AudioMessage) ([]byte, error) {
		return []byte("opus"), nil
	}
	c2.transcribeVoiceNote(t.Context(), info("PTT2", ana, t0), ptt.GetAudioMessage())
	if permAttempts.Load() != 1 {
		t.Fatalf("non-retryable error must not retry, got %d attempts", permAttempts.Load())
	}

	// Cancel during long backoff via Disconnect.
	c2.stt = &stubSTT{
		name: "groq/whisper-large-v3-turbo",
		fn: func(context.Context, []byte, string) (string, error) {
			return "", &transcribe.RetryableError{Err: errors.New("503"), RetryAfter: 30 * time.Second}
		},
	}
	c2.startTranscriptionWorkers()
	c2.enqueueVoiceNote(info("PTT3", ana, t0), ptt.GetAudioMessage())
	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	c2.Disconnect()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Disconnect should cancel backoff quickly, took %v", elapsed)
	}
}

func TestGroupAndBusinessEventsAndGroupSenderAlt(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	lid := types.NewJID("777888", types.HiddenUserServer)

	c.handleEvent(&events.JoinedGroup{
		GroupInfo: types.GroupInfo{
			JID:       group,
			GroupName: types.GroupName{Name: "Weekend Crew"},
		},
		Sender:   &lid,
		SenderPN: &ana,
	})
	chats, _, err := c.st.Chats(ctx, "", group.String(), 10, 0)
	if err != nil || len(chats) != 1 || chats[0].Name != "Weekend Crew" || !chats[0].IsGroup {
		t.Fatalf("JoinedGroup upsert: %+v %v", chats, err)
	}
	if linked, err := c.st.LinkedChat(ctx, lid.String()); err != nil || linked != ana.String() {
		t.Fatalf("JoinedGroup PN/LID link: %q %v", linked, err)
	}

	// GroupInfo renames group and observes PN/LID link.
	lid2 := types.NewJID("555666", types.HiddenUserServer)
	c.handleEvent(&events.GroupInfo{
		JID:       group,
		Timestamp: t0,
		Name:      &types.GroupName{Name: "Renamed Crew"},
		Sender:    &lid2,
		SenderPN:  &bo,
	})
	chats, _, err = c.st.Chats(ctx, "", group.String(), 10, 0)
	if err != nil || len(chats) != 1 || chats[0].Name != "Renamed Crew" {
		t.Fatalf("GroupInfo rename: %+v %v", chats, err)
	}
	if linked, err := c.st.LinkedChat(ctx, lid2.String()); err != nil || linked != bo.String() {
		t.Fatalf("GroupInfo PN/LID link: %q %v", linked, err)
	}

	// BusinessName updates contact (and rejects unusable numeric-only names).
	c.handleEvent(&events.BusinessName{JID: ana, NewBusinessName: "Ana Bakery"})
	c.handleEvent(&events.BusinessName{JID: bo, NewBusinessName: "46700000002"})
	contacts, _, err := c.st.SearchContacts(ctx, "Bakery", 10)
	if err != nil || len(contacts) != 1 || contacts[0].BusinessName != "Ana Bakery" {
		t.Fatalf("BusinessName upsert: %+v %v", contacts, err)
	}
	if contacts, _, _ := c.st.SearchContacts(ctx, "46700000002", 10); len(contacts) != 0 {
		t.Fatalf("unusable BusinessName should be ignored: %+v", contacts)
	}

	// Group message links Sender and SenderAlt.
	lid3 := types.NewJID("112233", types.HiddenUserServer)
	carol := types.NewJID("46700000003", types.DefaultUserServer)
	msgInfo := info("G1", lid3, t0)
	msgInfo.SenderAlt = carol
	c.onMessage(ctx, &events.Message{Info: msgInfo, Message: text("hi group")})
	if linked, err := c.st.LinkedChat(ctx, lid3.String()); err != nil || linked != carol.String() {
		t.Fatalf("group SenderAlt link: %q %v", linked, err)
	}
}

func TestHistorySyncContactsProgressAndBatching(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	lid := types.NewJID("444555", types.HiddenUserServer)
	lidOnly := types.NewJID("666777", types.HiddenUserServer)

	const totalMsgs = 505
	msgs := make([]*waHistorySync.HistorySyncMsg, 0, totalMsgs)
	for i := range totalMsgs {
		msgs = append(msgs, &waHistorySync.HistorySyncMsg{
			Message: &waWeb.WebMessageInfo{
				Key:              key(fmt.Sprintf("M%04d", i)),
				Message:          text(fmt.Sprintf("message %d", i)),
				MessageTimestamp: proto.Uint64(uint64(t0.Add(time.Duration(i) * time.Second).Unix())),
				Participant:      proto.String(ana.String()),
			},
		})
	}

	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Progress: proto.Uint32(65),
		Pushnames: []*waHistorySync.Pushname{
			{ID: proto.String(bo.User + "@c.us"), Pushname: proto.String("Bo Push")},
			{ID: proto.String(ana.String()), Pushname: proto.String("46700000001")},
			{ID: proto.String("status@broadcast"), Pushname: proto.String("Status")},
		},
		InlineContacts: []*waHistorySync.InlineContact{
			{PnJID: proto.String(ana.String()), LidJID: proto.String(lid.String()), FullName: proto.String("Ana Full"), FirstName: proto.String("Ana")},
			{LidJID: proto.String(lidOnly.String()), FirstName: proto.String("Only First")},
		},
		Conversations: []*waHistorySync.Conversation{{
			ID:       proto.String(group.String()),
			Name:     proto.String("Large Batch Group"),
			Messages: msgs,
		}},
	}})

	if st := c.Status(); st.Syncing || st.SyncProgress != 0 {
		t.Fatalf("expected idle status after HistorySync completes, got %+v", st)
	}
	if linked, err := c.st.LinkedChat(ctx, lid.String()); err != nil || linked != ana.String() {
		t.Fatalf("expected InlineContact PN/LID link, got %q %v", linked, err)
	}
	contacts, _, err := c.st.SearchContacts(ctx, "Ana Full", 10)
	if err != nil || len(contacts) != 1 || contacts[0].FullName != "Ana Full" {
		t.Fatalf("expected Ana Full contact, got %+v %v", contacts, err)
	}
	contacts, _, err = c.st.SearchContacts(ctx, "Bo Push", 10)
	if err != nil || len(contacts) != 1 || contacts[0].PushName != "Bo Push" {
		t.Fatalf("expected Bo Push contact, got %+v %v", contacts, err)
	}
	contacts, _, err = c.st.SearchContacts(ctx, "Only First", 10)
	if err != nil || len(contacts) != 1 || contacts[0].JID != lidOnly.String() || contacts[0].FullName != "Only First" {
		t.Fatalf("expected LID-only InlineContact, got %+v %v", contacts, err)
	}

	page, err := c.st.ListMessages(ctx, store.MessageFilter{ChatJID: group.String(), Limit: 1})
	if err != nil || page.Total != totalMsgs {
		t.Fatalf("expected %d batched messages, got total=%d err=%v", totalMsgs, page.Total, err)
	}
	chats, _, err := c.st.Chats(ctx, "", group.String(), 10, 0)
	if err != nil || len(chats) != 1 || chats[0].LastSeen.Unix() != t0.Add((totalMsgs-1)*time.Second).Unix() {
		t.Fatalf("unexpected chat LastSeen after batched sync: %+v %v", chats, err)
	}

	// Verify SyncProgress is exposed while HistorySync is in flight.
	c.setSyncing(true, 42)
	if st := c.Status(); !st.Syncing || st.SyncProgress != 42 {
		t.Fatalf("expected Syncing=true SyncProgress=42, got %+v", st)
	}
	c.setSyncing(true, 0)
	if st := c.Status(); !st.Syncing || st.SyncProgress != 42 {
		t.Fatalf("0 progress should preserve non-zero progress during overlapping sync, got %+v", st)
	}
	c.setSyncing(false, 0)
	if st := c.Status(); !st.Syncing {
		t.Fatalf("expected Syncing=true while second sync remains in flight, got %+v", st)
	}
	c.setSyncing(false, 0)
	if st := c.Status(); st.Syncing || st.SyncProgress != 0 {
		t.Fatalf("expected idle after all syncs end, got %+v", st)
	}
}

func TestRichMessageTypesAndEncReactionAndQuotedFallback(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()

	// PtvMessage (with and without caption)
	ptv := &waE2E.Message{PtvMessage: &waE2E.VideoMessage{
		DirectPath: proto.String("/v/ptv"), MediaKey: []byte{9}, FileLength: proto.Uint64(123),
	}}
	ptvCap := &waE2E.Message{PtvMessage: &waE2E.VideoMessage{
		Caption: proto.String("quick note"), DirectPath: proto.String("/v/ptv2"), MediaKey: []byte{8},
	}}
	if c.record(ctx, info("PTV1", ana, t0), ptv, false) != stored {
		t.Fatal("failed storing PTV1")
	}
	if c.record(ctx, info("PTV2", ana, t0.Add(time.Second)), ptvCap, false) != stored {
		t.Fatal("failed storing PTV2")
	}
	media, err := c.st.GetMedia(ctx, group.String(), "PTV1")
	if err != nil || media.MediaType != "video" || media.MediaURL != "/v/ptv" {
		t.Fatalf("unexpected PTV media: %+v %v", media, err)
	}

	// Location & LiveLocation
	loc := &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
		Name:             proto.String("Cafe"),
		Address:          proto.String("Main St 1"),
		Comment:          proto.String("Meet here"),
		URL:              proto.String("https://maps.example/cafe"),
		DegreesLatitude:  proto.Float64(59.329323),
		DegreesLongitude: proto.Float64(18.068581),
	}}
	liveLoc := &waE2E.Message{LiveLocationMessage: &waE2E.LiveLocationMessage{
		Caption:          proto.String("On my way"),
		DegreesLatitude:  proto.Float64(-23.550520),
		DegreesLongitude: proto.Float64(-46.633308),
	}}
	c.record(ctx, info("LOC1", ana, t0.Add(2*time.Second)), loc, false)
	c.record(ctx, info("LOC2", ana, t0.Add(3*time.Second)), liveLoc, false)

	// ContactMessage (with item1., params, ORG semicolons, dedup, cap at 8)
	vcard := strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"FN:Ana Lima",
		"ORG:Acme Corp;Engineering;",
		"item1.TEL;type=CELL;waid=46700000001:+46 70 000 00 01",
		"TEL;TYPE=WORK:+46 70 000 00 01",
		"EMAIL;type=INTERNET:ana@acme.com",
		"TEL:+1 111", "TEL:+1 222", "TEL:+1 333", "TEL:+1 444", "TEL:+1 555", "TEL:+1 666",
		"END:VCARD",
	}, "\r\n")
	contactMsg := &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
		DisplayName: proto.String("Ana Lima"),
		Vcard:       proto.String(vcard),
	}}
	c.record(ctx, info("CTC1", ana, t0.Add(4*time.Second)), contactMsg, false)

	// ContactsArrayMessage capped at 20 cards
	var cards []*waE2E.ContactMessage
	for i := range 22 {
		cards = append(cards, &waE2E.ContactMessage{DisplayName: proto.String(fmt.Sprintf("Person %02d", i))})
	}
	cardsMsg := &waE2E.Message{ContactsArrayMessage: &waE2E.ContactsArrayMessage{
		DisplayName: proto.String("Team"),
		Contacts:    cards,
	}}
	c.record(ctx, info("CTC2", ana, t0.Add(5*time.Second)), cardsMsg, false)

	// GroupInviteMessage
	invite := &waE2E.Message{GroupInviteMessage: &waE2E.GroupInviteMessage{
		GroupName: proto.String("Design Review"),
		Caption:   proto.String("Join us"),
	}}
	c.record(ctx, info("INV1", ana, t0.Add(6*time.Second)), invite, false)

	// EncReactionMessage (both with Key nil in decrypted proto and failing decrypt)
	c.decryptReaction = func(_ context.Context, evt *events.Message) (*waE2E.ReactionMessage, error) {
		if evt.Info.ID == "ER_FAIL" {
			return nil, errors.New("bad key")
		}
		return &waE2E.ReactionMessage{
			Text:              proto.String("🔥"),
			SenderTimestampMS: proto.Int64(t0.Add(7 * time.Second).UnixMilli()),
		}, nil
	}
	encRx := &waE2E.Message{EncReactionMessage: &waE2E.EncReactionMessage{
		TargetMessageKey: key("PTV1"),
		EncPayload:       []byte{1},
		EncIV:            []byte{2},
	}}
	if got := c.record(ctx, info("ER1", bo, t0.Add(7*time.Second)), encRx, false); got != changed {
		t.Fatalf("expected EncReactionMessage to change target, got %d", got)
	}
	if got := c.record(ctx, info("ER_FAIL", bo, t0.Add(8*time.Second)), encRx, false); got != ignored {
		t.Fatalf("expected failing EncReactionMessage to be ignored, got %d", got)
	}
	c.decryptReaction = func(_ context.Context, _ *events.Message) (*waE2E.ReactionMessage, error) {
		return &waE2E.ReactionMessage{
			Key:               key("PTV2"),
			Text:              proto.String("👏"),
			SenderTimestampMS: proto.Int64(t0.Add(8 * time.Second).UnixMilli()),
		}, nil
	}
	if got := c.record(ctx, info("ER2", bo, t0.Add(8*time.Second)), &waE2E.Message{EncReactionMessage: &waE2E.EncReactionMessage{
		EncPayload: []byte{1}, EncIV: []byte{2},
	}}, false); got != changed {
		t.Fatalf("expected EncReactionMessage with decrypted key to apply, got %d", got)
	}

	// QuotedFallback: missing original in DB + >250 rune truncation + view-once quoted
	longQuote := strings.Repeat("á", 260)
	c.record(ctx, info("QF1", bo, t0.Add(9*time.Second)), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("reply to missing long"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("MISSING_1"),
			QuotedMessage: text(longQuote),
		},
	}}, false)
	c.record(ctx, info("QF2", bo, t0.Add(10*time.Second)), &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("reply to missing view-once"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID: proto.String("MISSING_2"),
			QuotedMessage: &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("secret")}},
			}},
		},
	}}, false)

	byID := map[string]store.Message{}
	for _, m := range read(t, c, true) {
		byID[m.ID] = m
	}

	if m := byID["PTV1"]; m.MsgType != "video" || m.Content != "[video note]" || len(m.Reactions) != 1 || m.Reactions[0].Emoji != "🔥" {
		t.Fatalf("PTV1 unexpected: %+v", m)
	}
	if m := byID["PTV2"]; m.MsgType != "video" || m.Content != "quick note" || len(m.Reactions) != 1 || m.Reactions[0].Emoji != "👏" {
		t.Fatalf("PTV2 unexpected: %+v", m)
	}
	if m := byID["LOC1"]; m.MsgType != "location" || !strings.Contains(m.Content, "[location]") || !strings.Contains(m.Content, "Cafe") || !strings.Contains(m.Content, "Coordinates: 59.329323, 18.068581") {
		t.Fatalf("LOC1 unexpected: %+v", m)
	}
	if m := byID["LOC2"]; m.MsgType != "location" || !strings.Contains(m.Content, "[live location]") || !strings.Contains(m.Content, "On my way") || !strings.Contains(m.Content, "Coordinates: -23.550520, -46.633308") {
		t.Fatalf("LOC2 unexpected: %+v", m)
	}
	if m := byID["CTC1"]; m.MsgType != "contact" ||
		!strings.Contains(m.Content, "ORG: Acme Corp, Engineering") ||
		!strings.Contains(m.Content, "TEL: +46 70 000 00 01") ||
		strings.Contains(m.Content, "TEL: +1 666") ||
		strings.Count(m.Content, "TEL: +46 70 000 00 01") != 1 ||
		!strings.Contains(m.Content, "EMAIL: ana@acme.com") {
		t.Fatalf("CTC1 unexpected: %q", m.Content)
	}
	if m := byID["CTC2"]; m.MsgType != "contact" || !strings.Contains(m.Content, "[contact cards]\nTeam") || !strings.Contains(m.Content, "... and 2 more") {
		t.Fatalf("CTC2 unexpected: %q", m.Content)
	}
	if m := byID["INV1"]; !strings.Contains(m.Content, "[group invite]\nDesign Review\nJoin us") {
		t.Fatalf("INV1 unexpected: %q", m.Content)
	}
	if m := byID["QF1"]; !strings.HasPrefix(m.QuotedText, strings.Repeat("á", 200)) {
		t.Fatalf("QF1 quoted fallback unexpected: %q", m.QuotedText)
	}
	if got := quotedFallbackText(&waE2E.ContextInfo{QuotedMessage: text(longQuote)}); len([]rune(got)) != 251 || !strings.HasSuffix(got, "…") {
		t.Fatalf("quotedFallbackText rune truncation unexpected: len=%d %q", len([]rune(got)), got)
	}
	if m := byID["QF2"]; m.QuotedText != "[view-once photo] secret" {
		t.Fatalf("QF2 view-once quoted fallback unexpected: %q", m.QuotedText)
	}
}

func TestTerminalEventsAndStatusRace(t *testing.T) {
	dir := t.TempDir()
	st := testClient(t).st
	var out bytes.Buffer
	c, err := New(t.Context(), Options{
		DataDir: dir,
		Store:   st,
		Out:     &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	var versionChecks atomic.Int32
	c.fetchVersion = func(context.Context) (*waStore.WAVersionContainer, error) {
		versionChecks.Add(1)
		return nil, errors.New("offline")
	}

	c.wm.Store.ID = &ana
	c.wm.Store.PushName = "Ana"
	c.handleEvent(&events.Connected{})
	if got := c.Status(); !got.Paired || !got.Connected || got.JID != ana.String() || got.PushName != "Ana" {
		t.Fatalf("after Connected: %+v", got)
	}

	c.handleEvent(&events.Disconnected{})
	if got := c.Status(); got.Connected || !got.Paired {
		t.Fatalf("after Disconnected: %+v", got)
	}

	c.handleEvent(&events.StreamReplaced{})
	if got := c.Status(); got.Connected || got.DisconnectReason != "stream_replaced" {
		t.Fatalf("after StreamReplaced: %+v", got)
	}

	c.handleEvent(&events.TemporaryBan{Code: 101, Expire: 5 * time.Minute})
	if got := c.Status(); got.Connected || !strings.Contains(got.DisconnectReason, "temporary_ban") || !strings.Contains(got.DisconnectReason, "101") {
		t.Fatalf("after TemporaryBan: %+v", got)
	}

	c.handleEvent(&events.ClientOutdated{})
	if got := c.Status(); got.Connected || got.DisconnectReason != "client_outdated" {
		t.Fatalf("after ClientOutdated: %+v", got)
	}

	// Hammer Status() and ownJID() concurrently while LoggedOut fires and whatsmeow clears Store.ID = nil.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = c.Status()
					_ = c.ownJID()
				}
			}
		}()
	}
	c.wm.Store.ID = nil
	c.handleEvent(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	close(stop)
	wg.Wait()

	if got := c.Status(); !got.LoggedOut || got.Paired || got.Connected || got.JID != "" || got.PushName != "" || got.DisconnectReason == "" {
		t.Fatalf("after LoggedOut: %+v", got)
	}
	c.Disconnect()

	if versionChecks.Load() == 0 {
		t.Fatal("expected ClientOutdated to trigger refreshWAVersion")
	}
	c.outMu.Lock()
	logged := out.String()
	c.outMu.Unlock()
	if !strings.Contains(logged, "whatsapp-mcp login") || !strings.Contains(logged, "replaced by another session") {
		t.Fatalf("unexpected log output: %q", logged)
	}
}

func TestMediaCacheLRUEvictionLimitsAndOrphanCleanup(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed an orphan .download- file and a real cached file before New().
	chatDir := filepath.Join(dir, "media", sanitise(group.String()))
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(chatDir, ".download-leftover")
	if err := os.WriteFile(orphan, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	keptFile := filepath.Join(chatDir, "KEEP.jpg")
	if err := os.WriteFile(keptFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := New(t.Context(), Options{
		DataDir:            dir,
		Store:              st,
		MediaCacheMaxBytes: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected orphan download removed by New(), stat=%v", err)
	}
	if _, err := os.Stat(keptFile); err != nil {
		t.Fatalf("expected real file preserved by cleanOrphanDownloads, err=%v", err)
	}
	_ = os.Remove(keptFile)

	// Pre-download FileLength > limit check.
	ctx := t.Context()
	c.record(ctx, info("BIG1", ana, t0), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		DirectPath: proto.String("/big1"), MediaKey: []byte{1}, FileLength: proto.Uint64(101),
	}}, false)
	if _, err := c.DownloadMedia(ctx, group.String(), "BIG1"); err == nil || !strings.Contains(err.Error(), "maximum download size") {
		t.Fatalf("expected pre-download size limit error, got %v", err)
	}

	// Post-download size > limit check when FileLength == 0.
	c.record(ctx, info("BIG2", ana, t0.Add(time.Second)), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		DirectPath: proto.String("/big2"), MediaKey: []byte{1},
	}}, false)
	c.downloadFile = func(_ context.Context, _ *mediaDownloadable, f *os.File) error {
		_, err := f.Write(bytes.Repeat([]byte("x"), 101))
		return err
	}
	if _, err := c.DownloadMedia(ctx, group.String(), "BIG2"); err == nil || !strings.Contains(err.Error(), "maximum download size") {
		t.Fatalf("expected post-download size limit error, got %v", err)
	}

	// LRU eviction: A (40B), B (40B), touch A, then C (40B) -> B evicted, A & C kept.
	for i, id := range []string{"A", "B", "C"} {
		c.record(ctx, info(id, ana, t0.Add(time.Duration(i+2)*time.Second)), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			DirectPath: proto.String("/" + id), MediaKey: []byte{1}, FileLength: proto.Uint64(40),
		}}, false)
	}
	c.downloadFile = func(_ context.Context, _ *mediaDownloadable, f *os.File) error {
		_, err := f.Write(bytes.Repeat([]byte("a"), 40))
		return err
	}

	attA, err := c.DownloadMedia(ctx, group.String(), "A")
	if err != nil {
		t.Fatal(err)
	}
	attB, err := c.DownloadMedia(ctx, group.String(), "B")
	if err != nil {
		t.Fatal(err)
	}
	// Make A older than B, then hit A via DownloadMedia so Chtimes makes A newer than B.
	older := time.Now().Add(-2 * time.Minute)
	middle := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(attA.Path, older, older)
	_ = os.Chtimes(attB.Path, middle, middle)

	if _, err := c.DownloadMedia(ctx, group.String(), "A"); err != nil {
		t.Fatal(err)
	}
	attC, err := c.DownloadMedia(ctx, group.String(), "C")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(attB.Path); !os.IsNotExist(err) {
		t.Fatalf("expected LRU file B evicted from disk, err=%v", err)
	}
	if mB, err := c.st.GetMedia(ctx, group.String(), "B"); err != nil || mB.MediaPath != "" {
		t.Fatalf("expected ClearMediaPath for evicted B, got %+v %v", mB, err)
	}
	if _, err := os.Stat(attA.Path); err != nil {
		t.Fatalf("expected recently touched A kept, err=%v", err)
	}
	if _, err := os.Stat(attC.Path); err != nil {
		t.Fatalf("expected newly downloaded C kept, err=%v", err)
	}
}

func TestSyncGroupsAndDisconnectWaitsForHistorySync(t *testing.T) {
	c, err := New(t.Context(), Options{
		DataDir: t.TempDir(),
		Store:   testClient(t).st,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	c.getJoinedGroups = func(context.Context) ([]*types.GroupInfo, error) {
		return []*types.GroupInfo{
			{JID: group, GroupName: types.GroupName{Name: "Project Alpha"}},
		}, nil
	}
	n, err := c.SyncGroups(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("SyncGroups: n=%d err=%v", n, err)
	}
	chats, _, err := c.st.Chats(t.Context(), "", group.String(), 10, 0)
	if err != nil || len(chats) != 1 || chats[0].Name != "Project Alpha" || !chats[0].IsGroup {
		t.Fatalf("expected SyncGroups chat, got %+v %v", chats, err)
	}

	// Simulate an in-flight HistorySync batch and verify Disconnect waits for syncWG.
	if !c.tryBeginSync() {
		t.Fatal("tryBeginSync failed")
	}
	disconnected := make(chan struct{})
	go func() {
		c.Disconnect()
		close(disconnected)
	}()
	select {
	case <-disconnected:
		t.Fatal("Disconnect returned before in-flight sync finished")
	case <-time.After(50 * time.Millisecond):
	}
	c.syncWG.Done()
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnect did not finish after syncWG.Done()")
	}
}

func TestNewEnvelopesControlMessagesRichContentAndHistoryStubs(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()

	// New envelopes unwrapped identically to whatsmeow's UnwrapRaw.
	for name, m := range map[string]*waE2E.Message{
		"groupMentioned": {GroupMentionedMessage: &waE2E.FutureProofMessage{Message: text("hello @group")}},
		"spoiler":        {SpoilerMessage: &waE2E.FutureProofMessage{Message: text("secret ending")}},
		"botForwarded":   {BotForwardedMessage: &waE2E.FutureProofMessage{Message: text("bot forward")}},
		"audioSticker":   {AudioStickerMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}}},
		"limitSharing":   {LimitSharingMessage: &waE2E.FutureProofMessage{Message: text("limited")}},
	} {
		inner, _ := peel(m)
		got := ExtractText(inner)
		if strings.HasPrefix(got, "[") && name != "audioSticker" {
			t.Errorf("%s was not unwrapped: %q", name, got)
		}
		if name == "audioSticker" && got != "[sticker]" {
			t.Errorf("audioSticker got %q, want [sticker]", got)
		}
	}

	// Control messages are ignored rather than stored as placeholder rows.
	for name, m := range map[string]*waE2E.Message{
		"pin":            {PinInChatMessage: &waE2E.PinInChatMessage{Key: key("A1")}},
		"keep":           {KeepInChatMessage: &waE2E.KeepInChatMessage{Key: key("A1")}},
		"historyNotice":  {MessageHistoryNotice: &waE2E.MessageHistoryNotice{}},
		"placeholder":    {PlaceholderMessage: &waE2E.PlaceholderMessage{}},
		"stickerSyncRmr": {StickerSyncRmrMessage: &waE2E.StickerSyncRMRMessage{}},
	} {
		if got := c.record(ctx, info(name, ana, t0), m, false); got != ignored {
			t.Errorf("control message %s returned outcome %d, want ignored", name, got)
		}
	}

	// CommentMessage unwraps body and links target as QuotedID; Product & Order format details.
	c.record(ctx, info("PARENT", ana, t0), text("Announcement"), false)
	c.record(ctx, info("CMT1", bo, t0.Add(time.Second)), &waE2E.Message{CommentMessage: &waE2E.CommentMessage{
		TargetMessageKey: key("PARENT"),
		Message:          text("Great news!"),
	}}, false)
	c.record(ctx, info("PROD1", ana, t0.Add(2*time.Second)), &waE2E.Message{ProductMessage: &waE2E.ProductMessage{
		Product: &waE2E.ProductMessage_ProductSnapshot{
			Title:           proto.String("Coffee Beans"),
			Description:     proto.String("Single origin"),
			CurrencyCode:    proto.String("BRL"),
			PriceAmount1000: proto.Int64(49900),
		},
	}}, false)
	c.record(ctx, info("ORD1", ana, t0.Add(3*time.Second)), &waE2E.Message{OrderMessage: &waE2E.OrderMessage{
		OrderTitle:        proto.String("Order #42"),
		ItemCount:         proto.Int32(3),
		TotalCurrencyCode: proto.String("BRL"),
		TotalAmount1000:   proto.Int64(120500),
		Message:           proto.String("Deliver after 6pm"),
	}}, false)

	byID := map[string]store.Message{}
	for _, m := range read(t, c, false) {
		byID[m.ID] = m
	}
	if m := byID["CMT1"]; m.Content != "Great news!" || m.QuotedID != "PARENT" || m.QuotedText != "Announcement" {
		t.Fatalf("CommentMessage unexpected: %+v", m)
	}
	if m := byID["PROD1"]; !strings.Contains(m.Content, "Coffee Beans") || !strings.Contains(m.Content, "BRL 49.90") {
		t.Fatalf("ProductMessage unexpected: %q", m.Content)
	}
	if m := byID["ORD1"]; !strings.Contains(m.Content, "Order #42") || !strings.Contains(m.Content, "3 items") || !strings.Contains(m.Content, "BRL 120.50") {
		t.Fatalf("OrderMessage unexpected: %q", m.Content)
	}

	// History sync stubs (REVOKE, CIPHERTEXT, VIEWED_ONCE) and LastMsgTimestamp + DisplayName.
	emptyChat := types.NewJID("5511888877777", types.DefaultUserServer)
	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{
			{
				ID:               proto.String(emptyChat.String()),
				DisplayName:      proto.String("Fallback Display"),
				LastMsgTimestamp: proto.Uint64(uint64(t0.Add(time.Hour).Unix())),
			},
			{
				ID: proto.String(group.String()),
				Messages: []*waHistorySync.HistorySyncMsg{
					{Message: &waWeb.WebMessageInfo{
						Key:              key("PARENT"),
						MessageStubType:  waWeb.WebMessageInfo_REVOKE.Enum(),
						MessageTimestamp: proto.Uint64(uint64(t0.Add(10 * time.Second).Unix())),
					}},
					{Message: &waWeb.WebMessageInfo{
						Key:              key("CIPHER1"),
						MessageStubType:  waWeb.WebMessageInfo_CIPHERTEXT.Enum(),
						MessageTimestamp: proto.Uint64(uint64(t0.Add(11 * time.Second).Unix())),
					}},
					{Message: &waWeb.WebMessageInfo{
						Key:              key("VOSTUB1"),
						Participant:      proto.String(ana.String()),
						MessageStubType:  waWeb.WebMessageInfo_VIEWED_ONCE.Enum(),
						MessageTimestamp: proto.Uint64(uint64(t0.Add(12 * time.Second).Unix())),
					}},
				},
			},
		},
	}})

	chats, _, err := c.st.Chats(ctx, "", emptyChat.String(), 10, 0)
	if err != nil || len(chats) != 1 || chats[0].Name != "Fallback Display" || chats[0].LastSeen.Unix() != t0.Add(time.Hour).Unix() {
		t.Fatalf("empty history conv metadata unexpected: %+v %v", chats, err)
	}
	h, err := c.st.History(ctx, group.String())
	if err != nil || h.Missing != 1 {
		t.Fatalf("expected CIPHERTEXT stub to record 1 gap, got %+v %v", h, err)
	}
	after := map[string]store.Message{}
	for _, m := range read(t, c, false) {
		after[m.ID] = m
	}
	if _, stillThere := after["PARENT"]; stillThere {
		t.Fatal("REVOKE stub did not delete PARENT")
	}
	if m := after["VOSTUB1"]; !m.ViewOnce || m.MsgType != "view_once" {
		t.Fatalf("VIEWED_ONCE stub not stored as view_once: %+v", m)
	}
}

func TestOwnPollVoteWithdrawnByLIDAndDeleteForMeAndContactLinks(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()
	ownLID := types.NewJID("55555", types.HiddenUserServer)
	peerLID := types.NewJID("66666", types.HiddenUserServer)
	c.wm = &whatsmeow.Client{Store: &waStore.Device{ID: &ana, LID: ownLID}}

	// Contact event captures FirstName fallback and PN/LID link.
	c.handleEvent(&events.Contact{
		JID: peerLID,
		Action: &waSyncAction.ContactAction{
			FirstName: proto.String("Bo"),
			PnJID:     proto.String(bo.String()),
			LidJID:    proto.String(peerLID.String()),
		},
	})
	if linked, err := c.st.LinkedChat(ctx, peerLID.String()); err != nil || linked != bo.String() {
		t.Fatalf("events.Contact did not observe PN/LID link: %q %v", linked, err)
	}
	if contacts, _, err := c.st.SearchContacts(ctx, "Bo", 10); err != nil || len(contacts) != 1 || contacts[0].FullName != "Bo" {
		t.Fatalf("events.Contact FirstName fallback failed: %+v %v", contacts, err)
	}

	// History poll vote recorded with own PN, then withdrawn live with own LID.
	pollMsg := &waWeb.WebMessageInfo{
		Key:              key("P_OWN"),
		Message:          lunchPoll(),
		MessageTimestamp: proto.Uint64(uint64(t0.Unix())),
		Participant:      proto.String(bo.String()),
		PollUpdates: []*waWeb.PollUpdate{{
			PollUpdateMessageKey: &waCommon.MessageKey{ID: proto.String("V_HIST"), FromMe: proto.Bool(true)},
			Vote:                 &waE2E.PollVoteMessage{SelectedOptions: [][]byte{hashOf("Pizza")}},
			SenderTimestampMS:    proto.Int64(t0.Add(time.Second).UnixMilli()),
		}},
	}
	c.onHistorySync(ctx, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{
			ID:       proto.String(group.String()),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: pollMsg}},
		}},
	}})
	votes(c, map[string][]string{"V_WITHDRAW": {}})
	in := info("V_WITHDRAW", ownLID, t0.Add(2*time.Second))
	in.IsFromMe = true
	c.onMessage(ctx, &events.Message{Info: in, Message: vote("P_OWN", t0.Add(2*time.Second))})
	got := read(t, c, false)
	if len(got) != 1 || got[0].Poll == nil || got[0].Poll.Options[0].Votes != 0 {
		t.Fatalf("own poll vote not withdrawn across LID: %+v", got)
	}

	// DeleteForMe removes message and its cached attachment across linked addresses.
	c.record(ctx, types.MessageInfo{MessageSource: types.MessageSource{Chat: bo, Sender: bo}, ID: "DELME", Timestamp: t0}, text("delete me"), false)
	c.handleEvent(&events.DeleteForMe{ChatJID: peerLID, MessageID: "DELME", Timestamp: t0.Add(time.Minute)})
	if p, err := c.st.ListMessages(ctx, store.MessageFilter{ChatJID: bo.String()}); err != nil || p.Total != 0 {
		t.Fatalf("DeleteForMe did not delete message: %+v %v", p, err)
	}
}

func TestConnectFailureKeepAliveOfflineSyncPendingSTTAndMediaSingleflight(t *testing.T) {
	c := testClient(t)
	ctx := t.Context()

	// OfflineSyncPreview / Completed and monotonic syncProgress.
	c.handleEvent(&events.OfflineSyncPreview{Messages: 5})
	if !c.Status().Syncing {
		t.Fatal("expected Syncing=true during OfflineSyncPreview")
	}
	c.handleEvent(&events.OfflineSyncCompleted{})
	if c.Status().Syncing {
		t.Fatal("expected Syncing=false after OfflineSyncCompleted")
	}
	c.setSyncing(true, 70)
	c.setSyncing(true, 40)
	if got := c.Status().SyncProgress; got != 70 {
		t.Fatalf("syncProgress regressed from 70 to %d", got)
	}
	c.setSyncing(false, 0)
	c.setSyncing(false, 0)

	// ConnectFailure & ManualLoginReconnect populate DisconnectReason.
	c.handleEvent(&events.ConnectFailure{Reason: events.ConnectFailureGeneric, Message: "banned"})
	if got := c.Status(); got.Connected || !strings.HasPrefix(got.DisconnectReason, "connect_failure") {
		t.Fatalf("ConnectFailure status unexpected: %+v", got)
	}
	c.handleEvent(&events.ManualLoginReconnect{})
	if got := c.Status(); got.Connected || got.DisconnectReason != "manual_login_reconnect" {
		t.Fatalf("ManualLoginReconnect status unexpected: %+v", got)
	}

	// KeepAliveTimeout triggers forceReconnect on 3rd consecutive timeout.
	reconnected := make(chan struct{}, 2)
	c.forceReconnect = func() { reconnected <- struct{}{} }
	c.handleEvent(&events.KeepAliveTimeout{ErrorCount: 1, LastSuccess: t0})
	c.handleEvent(&events.KeepAliveTimeout{ErrorCount: 2, LastSuccess: t0})
	select {
	case <-reconnected:
		t.Fatal("forceReconnect triggered too early")
	default:
	}
	c.handleEvent(&events.KeepAliveTimeout{ErrorCount: 3, LastSuccess: t0})
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("expected forceReconnect after 3 keepalive timeouts")
	}
	c.handleEvent(&events.KeepAliveRestored{})

	// Pending transcription recovery + TranscriptionError status visibility.
	c.sttRetryBase = 5 * time.Millisecond
	var sttDone atomic.Bool
	c.stt = &stubSTT{
		name: "groq/whisper-large-v3-turbo",
		fn: func(context.Context, []byte, string) (string, error) {
			if !sttDone.Swap(true) {
				return "", errors.New("groq rejected the API key (401)")
			}
			return "recovered voice note", nil
		},
	}
	c.downloadPendingAudio = func(context.Context, *mediaDownloadable) ([]byte, error) {
		return []byte("opus"), nil
	}
	c.startTranscriptionWorkers()
	defer c.Disconnect()

	// Seed two pending voice notes directly in store (simulating restart).
	for i, id := range []string{"P1", "P2"} {
		m := store.StoredMessage{
			Message: store.Message{
				ID: id, ChatJID: group.String(), Content: "[voice note]",
				Timestamp: t0.Add(time.Duration(i) * time.Second), MsgType: "audio", MediaType: "audio",
			},
			MediaURL: "/v/" + id, MediaKey: []byte{1},
		}
		if err := c.st.UpsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := c.st.MarkTranscriptionPending(ctx, group.String(), id); err != nil {
			t.Fatal(err)
		}
	}
	// Trigger first failure synchronously to assert Status().TranscriptionError.
	c.transcribeJob(ctx, voiceJob{chatJID: group.String(), msgID: "P1", media: &mediaDownloadable{directPath: "/v/P1", mediaType: whatsmeow.MediaAudio}})
	if got := c.Status().TranscriptionError; !strings.Contains(got, "401") {
		t.Fatalf("expected TranscriptionError with 401, got %q", got)
	}
	// Enqueue remaining pending (P2) via recovery path -> clears TranscriptionError on success.
	c.enqueuePendingTranscriptions(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hits, _, _ := c.st.Search(ctx, "recovered", group.String(), 10); len(hits) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hits, _, err := c.st.Search(ctx, "recovered", group.String(), 10); err != nil || len(hits) != 1 || hits[0].ID != "P2" {
		t.Fatalf("pending transcription was not recovered: %+v %v", hits, err)
	}
	if got := c.Status().TranscriptionError; got != "" {
		t.Fatalf("expected TranscriptionError cleared after success, got %q", got)
	}

	// DownloadMedia singleflight + expired 410 classification.
	c.record(ctx, info("SF1", ana, t0.Add(time.Minute)), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		DirectPath: proto.String("/v/sf1"), MediaKey: []byte{1}, FileLength: proto.Uint64(5),
	}}, false)
	c.record(ctx, info("EXP1", ana, t0.Add(2*time.Minute)), &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		DirectPath: proto.String("/v/exp1"), MediaKey: []byte{1},
	}}, false)

	var dlCalls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 2)
	c.downloadFile = func(_ context.Context, m *mediaDownloadable, f *os.File) error {
		if m.directPath == "/v/exp1" {
			return whatsmeow.ErrMediaDownloadFailedWith410
		}
		dlCalls.Add(1)
		started <- struct{}{}
		<-gate
		_, err := f.Write([]byte("hello"))
		return err
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	paths := make(chan string, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			att, err := c.DownloadMedia(ctx, group.String(), "SF1")
			if err != nil {
				errs <- err
				return
			}
			paths <- att.Path
		}()
	}
	<-started
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	close(paths)
	for err := range errs {
		t.Fatalf("singleflight DownloadMedia error: %v", err)
	}
	if got := dlCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to download once, got %d calls", got)
	}
	if _, err := c.DownloadMedia(ctx, group.String(), "EXP1"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error for 410, got %v", err)
	}
}
