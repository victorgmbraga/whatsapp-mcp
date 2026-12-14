package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/wa"
)

type fakeWA struct {
	attachments map[string]wa.Attachment
	status      *wa.Status
}

func (f *fakeWA) Status() wa.Status {
	if f.status != nil {
		return *f.status
	}
	return wa.Status{Paired: true, Connected: true, JID: "1@s.whatsapp.net"}
}

func (f *fakeWA) DownloadMedia(_ context.Context, chatJID, messageID string) (wa.Attachment, error) {
	att, ok := f.attachments[messageID]
	if !ok {
		return wa.Attachment{}, fmt.Errorf("message %s has no attachment", messageID)
	}
	return att, nil
}

// session wires a real MCP client to a real MCP server over the SDK's
// in-memory transport, so these tests exercise the actual protocol.
func session(t *testing.T) (*mcp.ClientSession, *store.Store) {
	t.Helper()
	return sessionWith(t, &fakeWA{})
}

func sessionWith(t *testing.T, fake *fakeWA) (*mcp.ClientSession, *store.Store) {
	t.Helper()
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	srv := New(Deps{Store: st, Client: fake})

	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	return cs, st
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: name, Arguments: args,
	})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

// The exact tool list is the contract: six reads and nothing else. A new tool
// has to be added here on purpose, and a tool that writes must never be.
func TestOnlyReadToolsAreAdvertised(t *testing.T) {
	cs, _ := session(t)

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	want := map[string]bool{
		"search_messages": true, "list_messages": true, "list_chats": true,
		"search_contacts": true, "session_status": true, "download_media": true,
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if !want[tool.Name] {
			t.Errorf("unexpected tool %s. This server is read-only", tool.Name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s must be annotated read-only", tool.Name)
		}
		if tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint {
			t.Errorf("%s must not be annotated destructive", tool.Name)
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("tool %s is not advertised", name)
		}
	}
}

// The model is told up front that it cannot send, so it drafts instead of
// promising a delivery that can never happen.
func TestInstructionsSayItCannotSend(t *testing.T) {
	cs, _ := session(t)
	init := cs.InitializeResult()
	if init == nil || !strings.Contains(init.Instructions, "cannot send") {
		t.Fatalf("want instructions saying the server cannot send, got %+v", init)
	}
}

func TestSearchReturnsStructuredContent(t *testing.T) {
	cs, st := session(t)

	err := st.UpsertMessage(context.Background(), store.StoredMessage{Message: store.Message{
		ID: "1", ChatJID: "a@s.whatsapp.net", Content: "the invoice is overdue",
		Timestamp: time.Now(), MsgType: "text",
	}})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	res := call(t, cs, "search_messages", map[string]any{"query": "invoice"})
	if res.IsError {
		t.Fatalf("search returned an error result")
	}
	if res.StructuredContent == nil {
		t.Fatal("want structured content, got none")
	}

	raw, _ := json.Marshal(res.StructuredContent)
	var out messagesOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Count != 1 || len(out.Messages) != 1 {
		t.Fatalf("want 1 hit, got %d", out.Count)
	}
	if out.Messages[0].Snippet == "" {
		t.Error("want a highlighted snippet")
	}
	if out.Note == "" {
		t.Error("want the untrusted-content note attached to other people's words")
	}
}

func TestSessionStatusExplainsItself(t *testing.T) {
	cs, _ := session(t)

	res := call(t, cs, "session_status", map[string]any{})
	raw, _ := json.Marshal(res.StructuredContent)
	var out statusOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Explained == "" {
		t.Error("want a plain-language explanation of the current state")
	}
}

func TestBadTimestampGivesAUsefulError(t *testing.T) {
	cs, _ := session(t)

	res := call(t, cs, "list_messages", map[string]any{"since": "yesterday"})
	if !res.IsError {
		t.Fatal("an unparseable timestamp should be an error")
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if !strings.Contains(text, "RFC3339") {
		t.Errorf("the error should say what format is expected, got %q", text)
	}
}

// The agent runs as another user and cannot read this service's data
// directory, so download_media must return the bytes themselves, in the block
// type a client can use, and never the private path.
func TestDownloadMediaReturnsTheContents(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
	pdf := []byte("%PDF-1.7\n%fake\n")
	ogg := append([]byte("OggS"), make([]byte, 40)...)

	fake := &fakeWA{attachments: map[string]wa.Attachment{
		"IMG": {Path: write("IMG.jpg", png), MediaType: "image"},
		"DOC": {Path: write("DOC_invoice.pdf", pdf), MediaType: "document", Filename: "invoice.pdf"},
		"PTT": {Path: write("PTT.ogg", ogg), MediaType: "audio"},
	}}
	cs, _ := sessionWith(t, fake)

	cases := []struct {
		id, mime string
		check    func(mcp.Content) []byte
	}{
		{"IMG", "image/png", func(c mcp.Content) []byte {
			if ic, ok := c.(*mcp.ImageContent); ok {
				return ic.Data
			}
			return nil
		}},
		{"DOC", "application/pdf", func(c mcp.Content) []byte {
			if er, ok := c.(*mcp.EmbeddedResource); ok && er.Resource != nil {
				return er.Resource.Blob
			}
			return nil
		}},
		{"PTT", "audio/ogg", func(c mcp.Content) []byte {
			if ac, ok := c.(*mcp.AudioContent); ok {
				return ac.Data
			}
			return nil
		}},
	}

	for _, c := range cases {
		res := call(t, cs, "download_media", map[string]any{"chat_jid": "a@s.whatsapp.net", "message_id": c.id})
		if res.IsError {
			t.Fatalf("%s: unexpected error result", c.id)
		}

		raw, _ := json.Marshal(res.StructuredContent)
		if strings.Contains(string(raw), dir) {
			t.Errorf("%s: the private path leaked into the result: %s", c.id, raw)
		}
		var out downloadMediaOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: unmarshal: %v", c.id, err)
		}
		if out.MIMEType != c.mime {
			t.Errorf("%s: want mime %s, got %s", c.id, c.mime, out.MIMEType)
		}

		var got []byte
		for _, block := range res.Content {
			if b := c.check(block); b != nil {
				got = b
			}
		}
		want, _ := os.ReadFile(fake.attachments[c.id].Path)
		if !bytes.Equal(got, want) {
			t.Errorf("%s: want the file's bytes in a %s block, got %d bytes", c.id, c.mime, len(got))
		}
	}
}

func TestDownloadMediaRefusesOversizedFiles(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.mp4")
	if err := os.WriteFile(p, make([]byte, maxInlineMedia+1), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, _ := sessionWith(t, &fakeWA{attachments: map[string]wa.Attachment{
		"BIG": {Path: p, MediaType: "video"},
	}})

	res := call(t, cs, "download_media", map[string]any{"chat_jid": "a@s.whatsapp.net", "message_id": "BIG"})
	if !res.IsError {
		t.Fatal("a file over the inline limit should be an error, not a huge response")
	}
}

func decode[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	var out T
	if res.IsError {
		t.Fatalf("tool returned an error: %+v", res.Content)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// A model reads a page that merely stops as the whole conversation. Paging has
// to be explicit in the fields and in words, and the cursor has to walk every
// message exactly once.
func TestListMessagesPagesExplicitly(t *testing.T) {
	cs, st := session(t)
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)
	for i := range 5 {
		err := st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
			ID: fmt.Sprintf("m%d", i), ChatJID: "a@s.whatsapp.net", Content: "hi",
			Timestamp: base.Add(time.Duration(i) * time.Minute), MsgType: "text",
		}})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	args := map[string]any{"chat_jid": "a@s.whatsapp.net", "limit": 2}
	first := decode[listMessagesOut](t, call(t, cs, "list_messages", args))
	if !first.HasMore || first.NextCursor == "" || first.Count != 2 {
		t.Fatalf("want a first page of 2 with more to come, got %+v", first)
	}
	if !strings.Contains(first.Note, "next_cursor") {
		t.Errorf("the note must say in words that this is one page, got %q", first.Note)
	}
	if first.Covered == nil || !first.Covered.Newest.Equal(base.Add(4*time.Minute)) || !first.Covered.Oldest.Equal(base.Add(3*time.Minute)) {
		t.Errorf("want the span the page covers, got %+v", first.Covered)
	}
	if !first.ReactionsExcluded {
		t.Error("want reactions_excluded, so missing reactions do not read as none")
	}

	seen := len(first.Messages)
	cursor := first.NextCursor
	for cursor != "" {
		args["cursor"] = cursor
		page := decode[listMessagesOut](t, call(t, cs, "list_messages", args))
		seen += len(page.Messages)
		cursor = page.NextCursor
		if !page.HasMore && strings.Contains(page.Note, "next_cursor") {
			t.Error("the last page must not ask for another call")
		}
	}
	if seen != 5 {
		t.Errorf("want 5 messages across the pages, got %d", seen)
	}

	args["cursor"] = "made-up"
	if res := call(t, cs, "list_messages", args); !res.IsError {
		t.Error("a cursor this server did not issue must be refused")
	}
}

func TestSearchAndChatsSayThereIsMore(t *testing.T) {
	cs, st := session(t)
	ctx := context.Background()
	for i, chat := range []string{"a@s.whatsapp.net", "b@s.whatsapp.net", "c@s.whatsapp.net"} {
		at := time.Unix(int64(1_700_000_000+i), 0)
		_ = st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
			ID: "1", ChatJID: chat, Content: "invoice overdue", Timestamp: at, MsgType: "text",
		}})
		_ = st.UpsertChat(ctx, store.Chat{JID: chat, LastSeen: at})
	}

	hits := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"query": "invoice", "limit": 2}))
	if !hits.HasMore || !strings.Contains(hits.Note, "More messages match") {
		t.Errorf("want has_more and a note saying so, got %+v", hits)
	}

	chats := decode[chatsOut](t, call(t, cs, "list_chats", map[string]any{"limit": 2}))
	if !chats.HasMore || chats.NextOffset != 2 {
		t.Fatalf("want more chats from offset 2, got %+v", chats)
	}
	rest := decode[chatsOut](t, call(t, cs, "list_chats", map[string]any{"limit": 2, "offset": chats.NextOffset}))
	if rest.HasMore || rest.Count != 1 {
		t.Errorf("want the last chat and no more, got %+v", rest)
	}
}

func TestSearchMessagesFiltersSortOffsetAndTranscript(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const grp = "120363111@g.us"
	const senderPN, senderLID = "5511111111111@s.whatsapp.net", "1111111@lid"
	if err := st.ObserveLink(ctx, senderPN, senderLID); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)

	m1 := store.StoredMessage{Message: store.Message{
		ID: "M1", ChatJID: grp, SenderJID: senderPN,
		Content: "budget budget budget review", Timestamp: base, MsgType: "text",
	}}
	m2 := store.StoredMessage{Message: store.Message{
		ID: "M2", ChatJID: grp, SenderJID: senderLID,
		Content: "budget attached", Timestamp: base.Add(time.Minute),
		MsgType: "document", MediaType: "document", Filename: "retainer_agreement.pdf",
	}}
	m3 := store.StoredMessage{Message: store.Message{
		ID: "M3", ChatJID: grp, SenderJID: "other@s.whatsapp.net",
		Content: "budget update", Timestamp: base.Add(2 * time.Minute), MsgType: "text",
	}}
	m4 := store.StoredMessage{Message: store.Message{
		ID: "M4", ChatJID: grp, SenderJID: senderLID,
		Content: "[voice note]", Timestamp: base.Add(3 * time.Minute),
		MsgType: "audio", MediaType: "audio", Transcript: "call me tomorrow morning",
	}}
	for _, m := range []store.StoredMessage{m1, m2, m3, m4} {
		if err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	rel := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"query": "budget", "chat_jid": grp}))
	if rel.Count != 3 || rel.Messages[0].ID != "M1" {
		t.Fatalf("want BM25 relevance M1 first, got %+v", rel.Messages)
	}

	rec1 := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{
		"query": "budget", "chat_jid": grp, "sort": "recent", "limit": 2,
	}))
	if rec1.Count != 2 || !rec1.HasMore || rec1.NextOffset != 2 || rec1.Messages[0].ID != "M3" {
		t.Fatalf("want recent page 1 with next_offset=2, got %+v", rec1)
	}
	if !strings.Contains(rec1.Note, "next_offset") || !strings.Contains(rec1.Note, "offset") {
		t.Errorf("want note mentioning offset/next_offset, got %q", rec1.Note)
	}

	rec2 := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{
		"query": "budget", "chat_jid": grp, "sort": "recent", "limit": 2, "offset": rec1.NextOffset,
	}))
	if rec2.Count != 1 || rec2.HasMore || rec2.NextOffset != 0 || rec2.Messages[0].ID != "M1" {
		t.Fatalf("want recent page 2 with M1, got %+v", rec2)
	}

	bySender := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"sender_jid": senderPN, "chat_jid": grp}))
	if bySender.Count != 3 {
		t.Fatalf("want 3 messages from linked PN/LID sender, got %d", bySender.Count)
	}

	byMedia := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"media_type": "document", "chat_jid": grp}))
	if byMedia.Count != 1 || byMedia.Messages[0].ID != "M2" {
		t.Fatalf("want M2 document hit, got %+v", byMedia.Messages)
	}

	byPrefixFile := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"query": "retain*", "chat_jid": grp}))
	if byPrefixFile.Count != 1 || byPrefixFile.Messages[0].ID != "M2" {
		t.Fatalf("want filename prefix wildcard match M2, got %+v", byPrefixFile.Messages)
	}

	byVoice := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"query": "tomorrow", "chat_jid": grp}))
	if byVoice.Count != 1 || byVoice.Messages[0].ID != "M4" || byVoice.Messages[0].Transcript != "call me tomorrow morning" {
		t.Fatalf("want voice note transcript hit, got %+v", byVoice.Messages)
	}

	for _, bad := range []map[string]any{
		{},
		{"query": "   "},
		{"query": "budget", "media_type": "sticker"},
		{"query": "budget", "sort": "oldest"},
		{"query": "budget", "offset": -1},
	} {
		if res := call(t, cs, "search_messages", bad); !res.IsError {
			t.Errorf("expected error for invalid search_messages args %v", bad)
		}
	}
}

func TestListMessagesFiltersAndTranscript(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const grp = "120363222@g.us"
	const senderPN, senderLID = "5511222222222@s.whatsapp.net", "2222222@lid"
	if err := st.ObserveLink(ctx, senderPN, senderLID); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	_ = st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
		ID: "L1", ChatJID: grp, SenderJID: senderLID, Content: "[voice note]",
		Timestamp: base, MsgType: "audio", MediaType: "audio", Transcript: "hello from voice",
	}})
	_ = st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
		ID: "L2", ChatJID: grp, SenderJID: "other@s.whatsapp.net", Content: "pic",
		Timestamp: base.Add(time.Second), MsgType: "image", MediaType: "image",
	}})

	bySender := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{"chat_jid": grp, "sender_jid": senderPN}))
	if bySender.Count != 1 || bySender.Messages[0].ID != "L1" || bySender.Messages[0].Transcript != "hello from voice" {
		t.Fatalf("unexpected sender_jid list_messages result: %+v", bySender)
	}

	byMedia := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{"chat_jid": grp, "media_type": "image"}))
	if byMedia.Count != 1 || byMedia.Messages[0].ID != "L2" {
		t.Fatalf("unexpected media_type list_messages result: %+v", byMedia)
	}

	unfiltered := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{"chat_jid": grp}))
	for _, bad := range []map[string]any{
		{"chat_jid": grp, "media_type": "sticker"},
		{"chat_jid": grp, "after": unfiltered.Checkpoint, "sender_jid": senderPN},
		{"chat_jid": grp, "after": unfiltered.Checkpoint, "media_type": "image"},
	} {
		if res := call(t, cs, "list_messages", bad); !res.IsError {
			t.Errorf("expected error for invalid list_messages args %v", bad)
		}
	}
}

func TestSearchContactsHasMoreNoteFoldingAndLinkedJID(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const pn, lid = "5511333333333@s.whatsapp.net", "3333333@lid"
	if err := st.ObserveLink(ctx, pn, lid); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertContact(ctx, store.Contact{JID: pn, FullName: "José Álvares"})
	_ = st.UpsertContact(ctx, store.Contact{JID: lid, PushName: "Zé"})
	_ = st.UpsertContact(ctx, store.Contact{JID: "5511444444444@s.whatsapp.net", FullName: "Ana Silva"})
	_ = st.UpsertContact(ctx, store.Contact{JID: "5511555555555@s.whatsapp.net", BusinessName: "Padaria Central"})

	jose := decode[contactsOut](t, call(t, cs, "search_contacts", map[string]any{"query": "jose"}))
	if jose.Count != 1 || jose.HasMore || jose.Note != untrustedNote {
		t.Fatalf("unexpected search_contacts jose result: %+v", jose)
	}
	if jose.Contacts[0].JID != lid || jose.Contacts[0].LinkedJID != pn || jose.Contacts[0].FullName != "José Álvares" {
		t.Fatalf("unexpected merged contact: %+v", jose.Contacts[0])
	}

	paged := decode[contactsOut](t, call(t, cs, "search_contacts", map[string]any{"query": "", "limit": 2}))
	if paged.Count != 2 || !paged.HasMore || paged.NextOffset != 2 || !strings.HasPrefix(paged.Note, untrustedNote) || !strings.Contains(paged.Note, "next_offset") {
		t.Fatalf("expected has_more=true, next_offset=2 and pagination note on paged contacts, got %+v", paged)
	}
	paged2 := decode[contactsOut](t, call(t, cs, "search_contacts", map[string]any{"query": "", "limit": 2, "offset": paged.NextOffset}))
	if paged2.Count != 1 || paged2.HasMore || paged2.NextOffset != 0 || paged2.Note != untrustedNote {
		t.Fatalf("unexpected second contacts page: %+v", paged2)
	}
	if !call(t, cs, "search_contacts", map[string]any{"query": "", "offset": -1}).IsError {
		t.Fatal("expected error for negative search_contacts offset")
	}
}

func TestSessionStatusStates(t *testing.T) {
	cases := []struct {
		name       string
		status     wa.Status
		wantSubstr []string
		forbid     []string
	}{
		{
			name:       "logged out with reason",
			status:     wa.Status{LoggedOut: true, DisconnectReason: "logged_out"},
			wantSubstr: []string{"logged out", "logged_out", "whatsapp-mcp login"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "logged out without reason",
			status:     wa.Status{LoggedOut: true},
			wantSubstr: []string{"logged out", "whatsapp-mcp login"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "not paired",
			status:     wa.Status{Paired: false},
			wantSubstr: []string{"Not linked", "whatsapp-mcp login"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "syncing with progress",
			status:     wa.Status{Paired: true, Connected: true, Syncing: true, SyncProgress: 42},
			wantSubstr: []string{"42%", "backfilling"},
		},
		{
			name:       "syncing without progress",
			status:     wa.Status{Paired: true, Connected: true, Syncing: true, SyncProgress: 0},
			wantSubstr: []string{"backfilling"},
			forbid:     []string{"0%"},
		},
		{
			name:       "stream replaced",
			status:     wa.Status{Paired: true, Connected: false, DisconnectReason: "stream_replaced"},
			wantSubstr: []string{"stream_replaced", "replaced"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "temporary ban",
			status:     wa.Status{Paired: true, Connected: false, DisconnectReason: "temporary_ban (code 101, expire 5m0s)"},
			wantSubstr: []string{"temporary_ban", "banned"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "client outdated",
			status:     wa.Status{Paired: true, Connected: false, DisconnectReason: "client_outdated"},
			wantSubstr: []string{"client_outdated", "outdated"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "connect failure",
			status:     wa.Status{Paired: true, Connected: false, DisconnectReason: "connect_failure (403 banned)"},
			wantSubstr: []string{"connect_failure", "permanently"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "manual login reconnect",
			status:     wa.Status{Paired: true, Connected: false, DisconnectReason: "manual_login_reconnect"},
			wantSubstr: []string{"manual_login_reconnect", "whatsapp-mcp login"},
			forbid:     []string{"reconnects on its own"},
		},
		{
			name:       "connected with transcription error",
			status:     wa.Status{Paired: true, Connected: true, Transcription: "groq/whisper-large-v3-turbo", TranscriptionError: "groq rejected the API key (401)"},
			wantSubstr: []string{"Connected and idle", "transcription failed", "401"},
		},
		{
			name:       "transient disconnect",
			status:     wa.Status{Paired: true, Connected: false},
			wantSubstr: []string{"reconnects on its own"},
		},
		{
			name:       "connected idle",
			status:     wa.Status{Paired: true, Connected: true},
			wantSubstr: []string{"Connected and idle"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stCopy := tc.status
			cs, _ := sessionWith(t, &fakeWA{status: &stCopy})
			out := decode[statusOut](t, call(t, cs, "session_status", map[string]any{}))
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(out.Explained, sub) {
					t.Errorf("Explained = %q, want substring %q", out.Explained, sub)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(out.Explained, bad) {
					t.Errorf("Explained = %q, must not contain %q", out.Explained, bad)
				}
			}
		})
	}
}

func TestDownloadMediaInlineNoteAndLargeFileMIME(t *testing.T) {
	dir := t.TempDir()

	// Inline file carries Note inside TextContent as well as structured output.
	inlinePath := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(inlinePath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	csInline, _ := sessionWith(t, &fakeWA{attachments: map[string]wa.Attachment{
		"SMALL": {Path: inlinePath, MediaType: "document", Filename: "small.txt"},
	}})
	resInline := call(t, csInline, "download_media", map[string]any{"chat_jid": "a@s.whatsapp.net", "message_id": "SMALL"})
	outInline := decode[downloadMediaOut](t, resInline)
	var gotText string
	for _, c := range resInline.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			gotText = tc.Text
		}
	}
	if !strings.Contains(gotText, outInline.Note) {
		t.Errorf("inline TextContent %q should include Note %q", gotText, outInline.Note)
	}

	// Large PDF (> maxInlineMedia) with no extension still sniffs application/pdf.
	largePath := filepath.Join(dir, "blob")
	pdfData := append([]byte("%PDF-1.7\n"), make([]byte, maxInlineMedia)...)
	if err := os.WriteFile(largePath, pdfData, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := New(Deps{
		Store:  st,
		Client: &fakeWA{attachments: map[string]wa.Attachment{"BIGPDF": {Path: largePath, MediaType: "document"}}},
		links:  newMediaLinks(st, "127.0.0.1:8787"),
	})
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), serverT, nil); err != nil {
		t.Fatal(err)
	}
	csLinks, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { csLinks.Close() })

	outLarge := decode[downloadMediaOut](t, call(t, csLinks, "download_media", map[string]any{"chat_jid": "a@s.whatsapp.net", "message_id": "BIGPDF"}))
	if outLarge.MIMEType != "application/pdf" {
		t.Errorf("want sniffed application/pdf for large PDF, got %q", outLarge.MIMEType)
	}
	if outLarge.URL == "" || outLarge.Bytes != len(pdfData) {
		t.Errorf("unexpected large download output: %+v", outLarge)
	}
}

func TestAroundMessageFromMePhraseAndChatMoreNote(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const grp = "120363555@g.us"
	base := time.Unix(1_700_000_000, 0)

	for i := range 5 {
		m := store.StoredMessage{Message: store.Message{
			ID: fmt.Sprintf("M%d", i), ChatJID: grp,
			Content:   fmt.Sprintf("msg %d", i),
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			IsFromMe:  i%2 == 0,
			MsgType:   "text",
		}}
		if i == 1 {
			m.Content = "emitir nota fiscal hoje"
		}
		if i == 3 {
			m.Content = "nota sobre assunto fiscal"
		}
		if err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []string{"1@s.whatsapp.net", "2@s.whatsapp.net", "3@s.whatsapp.net"} {
		_ = st.UpsertChat(ctx, store.Chat{JID: c, LastSeen: base.Add(time.Duration(i) * time.Minute)})
	}

	// around_message_id returns centered window.
	around := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{
		"chat_jid": grp, "around_message_id": "M2", "limit": 3,
	}))
	if around.Count != 3 || around.Messages[0].ID != "M3" || around.Messages[1].ID != "M2" || around.Messages[2].ID != "M1" || !around.HasMore || around.NextCursor == "" {
		t.Fatalf("around_message_id unexpected: %+v", around)
	}
	if !call(t, cs, "list_messages", map[string]any{"around_message_id": "M2"}).IsError {
		t.Fatal("expected error for around_message_id without chat_jid")
	}

	// from_me works alone in search_messages and in list_messages.
	sentSearch := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"chat_jid": grp, "from_me": true}))
	if sentSearch.Count != 3 {
		t.Fatalf("search_messages from_me=true: got %d want 3", sentSearch.Count)
	}
	recvList := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{"chat_jid": grp, "from_me": false}))
	if recvList.Count != 2 || recvList.Checkpoint != "" {
		t.Fatalf("list_messages from_me=false: %+v", recvList)
	}
	unfiltered := decode[listMessagesOut](t, call(t, cs, "list_messages", map[string]any{"chat_jid": grp}))
	if !call(t, cs, "list_messages", map[string]any{"chat_jid": grp, "after": unfiltered.Checkpoint, "from_me": true}).IsError {
		t.Fatal("expected error combining after with from_me")
	}

	// Exact phrase match in search_messages.
	phrase := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"chat_jid": grp, "query": `"nota fiscal"`}))
	if phrase.Count != 1 || phrase.Messages[0].ID != "M1" {
		t.Fatalf("exact phrase search unexpected: %+v", phrase)
	}

	// list_chats adds pagination hint to Note and rejects negative offset.
	chats := decode[chatsOut](t, call(t, cs, "list_chats", map[string]any{"limit": 2}))
	if !chats.HasMore || !strings.Contains(chats.Note, "next_offset") {
		t.Fatalf("expected list_chats pagination note, got %+v", chats)
	}
	if !call(t, cs, "list_chats", map[string]any{"offset": -1}).IsError {
		t.Fatal("expected error for negative list_chats offset")
	}
}
