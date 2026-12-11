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
}

func (f *fakeWA) Status() wa.Status {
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
