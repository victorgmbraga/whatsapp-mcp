package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/wa"
)

func (f *fakeWA) GroupInfo(context.Context, string) (*wa.Group, error) {
	return &wa.Group{Subject: "test", AdminsOnlyPosting: true, Members: []wa.Member{{JID: "123@lid", Admin: true}}}, nil
}
func (f *fakeWA) ProfilePicture(context.Context, string) ([]byte, error) {
	return []byte{0xff, 0xd8, 0xff}, nil
}

func TestCheckpointCatchesLateDelivery(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const jid = "555@lid"
	read := func(args map[string]any) listMessagesOut {
		args["chat_jid"] = jid
		args["limit"] = 1
		return decode[listMessagesOut](t, call(t, cs, "list_messages", args))
	}
	empty := read(map[string]any{})
	if empty.Checkpoint == "" || empty.TotalMatching != 0 {
		t.Fatal(empty)
	}
	add := func(id string, at int64) {
		if err := st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{ID: id, ChatJID: jid, Timestamp: time.Unix(at, 0), Content: "hi"}}); err != nil {
			t.Fatal(err)
		}
	}
	add("b", 5)
	add("a", 5)
	add("c", 2)
	first := read(map[string]any{})
	if first.TotalMatching != 3 || first.TotalPages != 3 || first.Checkpoint == "" || first.NextCursor == "" || first.Messages[0].ID != "b" {
		t.Fatal(first)
	}
	second := read(map[string]any{"cursor": first.NextCursor})
	if second.TotalMatching != 3 || second.Messages[0].ID != "a" || second.Checkpoint != "" {
		t.Fatal(second)
	}
	cp := empty.Checkpoint
	for i, id := range []string{"b", "a", "c"} {
		page := read(map[string]any{"after": cp})
		if page.Count != 1 || page.Messages[0].ID != id || page.HasMore != (i < 2) || page.NextCursor != "" {
			t.Fatalf("arrival %d %+v", i, page)
		}
		cp = page.Checkpoint
	}
	add("a", 5)
	idle := read(map[string]any{"after": cp})
	if idle.Checkpoint != first.Checkpoint || idle.Count != 0 {
		t.Fatal(idle)
	}
	for _, args := range []map[string]any{{"after": cp, "chat_jid": "other"}, {"after": cp, "chat_jid": jid, "since": "2020-01-01T00:00:00Z"}, {"after": first.NextCursor, "chat_jid": jid}, {"after": cp, "chat_jid": jid, "cursor": first.NextCursor}} {
		if !call(t, cs, "list_messages", args).IsError {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestSearchFiltersAndHistoryWarnings(t *testing.T) {
	cs, st := session(t)
	ctx := t.Context()
	const phone, lid = "123@s.whatsapp.net", "456@lid"
	if err := st.ObserveLink(ctx, phone, lid); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordBoundary(ctx, phone, true); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGap(ctx, lid, "lost"); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"1", "2", "3"} {
		if err := st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{ID: id, ChatJID: lid, Timestamp: time.Unix(int64(i), 0), Content: "hello", IsFromMe: i == 2}}); err != nil {
			t.Fatal(err)
		}
	}
	r := store.StoredReaction{Reaction: store.Reaction{Emoji: "👍", SenderJID: phone}, ChatJID: lid, TargetID: "2", At: time.Now()}
	if err := st.SetReaction(ctx, r); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args map[string]any
		id   string
	}{
		{map[string]any{"query": "hello", "since": "1970-01-01T00:00:00.5Z", "until": "1970-01-01T00:00:02Z", "from_me": false}, "2"},
		{map[string]any{"query": "hello", "from_me": true}, "3"},
		{map[string]any{"reaction": "👍"}, "2"},
		{map[string]any{"query": "hello", "reaction": "👍"}, "2"},
	} {
		test.args["chat_jid"] = phone
		p := decode[messagesOut](t, call(t, cs, "search_messages", test.args))
		if p.Count != 1 || p.Messages[0].ID != test.id || p.LinkedJID != lid || p.Missing != 1 || p.Import != "partial" || !strings.Contains(p.Note, "older messages") {
			t.Fatalf("%v %+v", test.args, p)
		}
		if test.args["reaction"] != nil && len(p.Messages[0].Reactions) != 1 {
			t.Fatal("reaction missing")
		}
	}
	r.Emoji = ""
	if err := st.SetReaction(ctx, r); err != nil {
		t.Fatal(err)
	}
	if p := decode[messagesOut](t, call(t, cs, "search_messages", map[string]any{"reaction": "👍"})); p.Count != 0 {
		t.Fatal(p)
	}
	if !call(t, cs, "search_messages", map[string]any{"query": "hello", "since": "2026-12-02T00:00:00Z", "until": "2026-12-01T00:00:00Z"}).IsError {
		t.Fatal("reversed date range accepted")
	}
}

func TestRestrictedHTTPAndLargeAttachment(t *testing.T) {
	ctx := t.Context()
	const jid, hidden, token = "123@g.us", "456@g.us", "private-test-token"
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path := filepath.Join(dir, "file")
	data := bytes.Repeat([]byte{42}, maxInlineMedia+1)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{jid, hidden} {
		if err := st.UpsertChat(ctx, store.Chat{JID: chat, IsGroup: true}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{ID: "BIG", ChatJID: chat, MediaType: "document", Content: "test"}, MediaPath: path}); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	view := st.Scope([]string{jid})
	d := Deps{Store: view, Client: &fakeWA{attachments: map[string]wa.Attachment{"BIG": {Path: path, MediaType: "document"}}}}
	addr := ts.Listener.Addr().String()
	links := newMediaLinks(view, addr)
	d.links = links
	srv, err := httpServer(New(d), addr, token, links)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv.Handler
	ts.Start()
	client := &http.Client{Transport: bearer{token, http.DefaultTransport}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/", HTTPClient: client, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for tool, args := range map[string]map[string]any{
		"list_chats":      {"chat_jid": hidden, "group_info": true, "picture": true},
		"download_media":  {"chat_jid": hidden, "message_id": "BIG"},
		"list_messages":   {"chat_jid": hidden},
		"search_messages": {"query": "test", "chat_jid": hidden},
	} {
		if !call(t, cs, tool, args).IsError {
			t.Fatalf("%s exposed forbidden chat", tool)
		}
	}
	if status := decode[statusOut](t, call(t, cs, "session_status", map[string]any{})); status.Chats != 1 || status.Messages != 1 {
		t.Fatal(status)
	}
	res := call(t, cs, "list_chats", map[string]any{"chat_jid": jid, "group_info": true, "picture": true})
	chats := decode[chatsOut](t, res)
	if chats.Count != 1 || chats.Group == nil || !chats.Group.Members[0].Admin || chats.PictureFound == nil || !*chats.PictureFound {
		t.Fatal(chats)
	}
	var gotText *mcp.TextContent
	var gotImage *mcp.ImageContent
	for _, block := range res.Content {
		switch v := block.(type) {
		case *mcp.TextContent:
			gotText = v
		case *mcp.ImageContent:
			gotImage = v
		}
	}
	if gotText == nil {
		t.Fatal("missing text content on list_chats with picture")
	}
	var textOut chatsOut
	if err := json.Unmarshal([]byte(gotText.Text), &textOut); err != nil {
		t.Fatalf("unmarshal text content: %v", err)
	}
	if textOut.Group == nil || textOut.PictureFound == nil || !*textOut.PictureFound || textOut.Note != untrustedNote {
		t.Fatalf("unexpected text content payload: %+v", textOut)
	}
	if gotImage == nil || gotImage.MIMEType != "image/jpeg" || len(gotImage.Data) == 0 {
		t.Fatalf("missing or invalid image content: %+v", gotImage)
	}
	out := decode[downloadMediaOut](t, call(t, cs, "download_media", map[string]any{"chat_jid": jid, "message_id": "BIG"}))
	if !strings.HasPrefix(out.URL, ts.URL+"/media/") || strings.Contains(out.URL, token) || out.Bytes != len(data) || out.ExpiresAt == "" {
		t.Fatal(out)
	}
	check := func(c *http.Client, url string, status int) {
		t.Helper()
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("got %d want %d", resp.StatusCode, status)
		}
		if status == 200 {
			payload, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(payload, data) {
				t.Fatal("stream corrupted")
			}
		}
	}
	check(http.DefaultClient, out.URL, 401)
	check(client, out.URL, 200)
	check(client, out.URL+"xx", 404)
	check(client, links.url(jid, "BIG", time.Now().Add(-time.Minute)), 404)
	check(client, links.url(hidden, "BIG", time.Now().Add(time.Minute)), 404)
	if _, err := st.MarkDeleted(ctx, jid, "BIG", time.Now()); err != nil {
		t.Fatal(err)
	}
	check(client, out.URL, 404)
}
