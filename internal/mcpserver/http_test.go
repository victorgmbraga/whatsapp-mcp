package mcpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/wa"
)

func TestServingHTTPWithoutATokenIsRefused(t *testing.T) {
	for _, token := range []string{"", "   "} {
		if _, err := HTTPServer(nil, "127.0.0.1:0", token); err == nil {
			t.Errorf("token %q should be refused", token)
		}
	}
}

// The only client is an agent on this machine. Anything that could be reached
// from the network is refused before a socket is opened.
func TestOnlyLoopbackAddressesAreServed(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8787", "localhost:8787", "[::1]:8787", "127.0.0.2:0"} {
		if _, err := HTTPServer(New(Deps{}), addr, "t"); err != nil {
			t.Errorf("%s is loopback and should be allowed: %v", addr, err)
		}
	}
	for _, addr := range []string{":8787", "0.0.0.0:8787", "[::]:8787", "192.168.1.10:8787", "example.com:8787", "127.0.0.1"} {
		if _, err := HTTPServer(New(Deps{}), addr, "t"); err == nil {
			t.Errorf("%s must be refused", addr)
		}
	}
}

func TestTokensAreLongAndPrefixed(t *testing.T) {
	a, err := NewToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	b, _ := NewToken()

	if a == b {
		t.Error("tokens must not repeat")
	}
	if !strings.HasPrefix(a, "wamcp_") {
		t.Errorf("want a recognizable prefix, got %q", a)
	}
	if len(a) < 40 {
		t.Errorf("token is too short to resist guessing: %d chars", len(a))
	}
}

// The HTTP endpoint is a door into someone's entire WhatsApp history, so every
// unauthenticated shape must be refused.
func TestHTTPRejectsBadTokens(t *testing.T) {
	reached := false
	guarded := requireToken("right-token", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name   string
		header string
	}{
		{"no header", ""},
		{"wrong token", "Bearer wrong-token"},
		{"bare token, no scheme", "right-token"},
		{"empty bearer", "Bearer "},
		{"prefix of the real token", "Bearer right-tok"},
		{"real token plus suffix", "Bearer right-tokenX"},
	}

	for _, c := range cases {
		reached = false
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: want 401, got %d", c.name, rec.Code)
		}
		if reached {
			t.Errorf("%s: request reached the server", c.name)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: want a WWW-Authenticate header", c.name)
		}
	}
}

func TestHTTPAcceptsTheRightToken(t *testing.T) {
	reached := false
	guarded := requireToken("right-token", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer right-token")
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, req)

	if !reached || rec.Code != http.StatusOK {
		t.Errorf("a valid token should pass, got %d", rec.Code)
	}
}

// The health check must work without a token so the service can be probed, and
// it must reveal nothing.
func TestHealthCheckNeedsNoTokenAndLeaksNothing(t *testing.T) {
	srv, err := HTTPServer(New(Deps{}), "127.0.0.1:0", "secret-token")
	if err != nil {
		t.Fatalf("build server: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 without a token, got %d", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "secret-token") || len(body) > 32 {
		t.Errorf("health check should reveal nothing, got %q", body)
	}
}

// bearer adds the token to every request, as the agent's MCP client would.
type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// The path the agent actually uses: a real MCP client over streamable HTTP on
// loopback, with the token, reading an image back from download_media.
func TestAgentReadsAnImageOverHTTP(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	p := filepath.Join(t.TempDir(), "IMG.jpg")
	if err := os.WriteFile(p, png, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	srv := New(Deps{Store: st, Client: &fakeWA{attachments: map[string]wa.Attachment{
		"IMG": {Path: p, MediaType: "image"},
	}}})
	const token = "wamcp_test_token_long_enough_to_pass_checks"
	httpSrv, err := HTTPServer(srv, "127.0.0.1:0", token)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(httpSrv.Handler)
	t.Cleanup(ts.Close)

	ctx := context.Background()
	connect := func(tok string) (*mcp.ClientSession, error) {
		return mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(ctx,
			&mcp.StreamableClientTransport{
				Endpoint:   ts.URL + "/",
				HTTPClient: &http.Client{Transport: bearer{tok, http.DefaultTransport}},
				MaxRetries: -1,
			}, nil)
	}

	if cs, err := connect("wrong"); err == nil {
		cs.Close()
		t.Fatal("a wrong token must not get a session")
	}

	cs, err := connect(token)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "download_media",
		Arguments: map[string]any{"chat_jid": "a@s.whatsapp.net", "message_id": "IMG"},
	})
	if err != nil || res.IsError {
		t.Fatalf("download_media over HTTP: %v %+v", err, res)
	}
	var got []byte
	for _, c := range res.Content {
		if ic, ok := c.(*mcp.ImageContent); ok && ic.MIMEType == "image/png" {
			got = ic.Data
		}
	}
	if !bytes.Equal(got, png) {
		t.Fatalf("want the PNG bytes back intact over HTTP, got %d bytes", len(got))
	}
}

func TestHTTPServerRejectsOversizedRequestBody(t *testing.T) {
	const token = "wamcp_test_token_long_enough_to_pass_checks"
	httpSrv, err := HTTPServer(New(Deps{}), "127.0.0.1:0", token)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(httpSrv.Handler)
	t.Cleanup(ts.Close)

	oversized := bytes.NewReader(bytes.Repeat([]byte("a"), (4<<20)+1024))
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/", oversized)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413 Request Entity Too Large, got %d", resp.StatusCode)
	}
}

func TestDNSRebindingRejectedAcrossAllRoutes(t *testing.T) {
	const token = "wamcp_test_token_long_enough_to_pass_checks"
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	httpSrv, err := NewHTTP(Deps{Store: st, Client: &fakeWA{}}, "127.0.0.1:0", token)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(httpSrv.Handler)
	t.Cleanup(ts.Close)

	for _, path := range []string{"/healthz", "/media/not-a-ticket", "/"} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "evil.example:8787"
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s with evil Host: got %d, want 403", path, resp.StatusCode)
		}
	}
}
