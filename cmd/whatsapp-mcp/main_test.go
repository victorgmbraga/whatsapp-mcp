package main

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/victorgmbraga/whatsapp-mcp/internal/mcpserver"
	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

// An old client config that still passes a sending flag must fail with a
// message that says why, not a generic "flag provided but not defined".
func TestRemovedFlagsAreRefusedByName(t *testing.T) {
	for _, args := range [][]string{
		{"--allow-send"},
		{"-allow-send"},
		{"--data-dir", "/tmp/x", "--send-to=a@s.whatsapp.net"},
		{"--voice", "elevenlabs"},
		{"--agent-chat", "a@s.whatsapp.net", "--agent-command", "claude"},
	} {
		err := refuseRemovedFlags(args)
		if err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Errorf("%v: want a read-only explanation, got %v", args, err)
		}
	}

	// A token on the command line is visible to every user through ps.
	if err := refuseRemovedFlags([]string{"--token", "wamcp_x"}); err == nil || !strings.Contains(err.Error(), "--token-file") {
		t.Errorf("--token should point at --token-file, got %v", err)
	}
	if err := refuseRemovedFlags([]string{"--public-host=x.example.com"}); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Errorf("--public-host should explain loopback, got %v", err)
	}
}

func TestTokenFileIsRequiredPrivateAndLongEnough(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := "wamcp_" + strings.Repeat("a", 64)

	if _, err := readToken(""); err == nil {
		t.Error("no token file should be refused")
	}
	if _, err := readToken(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing token file should be refused")
	}
	if _, err := readToken(write("short", "abc\n", 0o600)); err == nil {
		t.Error("a short token should be refused")
	}
	if _, err := readToken(write("public", good, 0o644)); err == nil {
		t.Error("a token file every user can read should be refused")
	}
	if _, err := readToken(write("worldwrite", good, 0o602)); err == nil {
		t.Error("a token file every user can write should be refused")
	}
	if _, err := readToken(dir); err == nil {
		t.Error("a directory passed as token file should be refused")
	}
	if _, err := readToken(write("huge", strings.Repeat("a", 5000), 0o600)); err == nil {
		t.Error("an oversized token file should be refused")
	}
	got, err := readToken(write("ok", good+"\n", 0o640))
	if err != nil || got != good {
		t.Errorf("want the trimmed token, got %q, %v", got, err)
	}
}

func TestCurrentFlagsPass(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--data-dir", "/tmp/x", "--transcribe", "local"},
		{"--http", "127.0.0.1:8765", "--token-file", "/run/credentials/x/token"},
		{"--device-name", "voice"}, // a value that happens to match a removed name
		{"--", "--allow-send"},     // after --, nothing is a flag
	} {
		if err := refuseRemovedFlags(args); err != nil {
			t.Errorf("%v: should pass, got %v", args, err)
		}
	}
}

func TestChatAllowlist(t *testing.T) {
	got, err := parseAllowedChats("123@s.whatsapp.net, 445@lid,123-456@g.us,999@g.us")
	if err != nil || len(got) != 4 || got[1] != "445@lid" {
		t.Fatalf("%v %v", got, err)
	}
	for _, raw := range []string{"", "*", "@lid", "123@lid,", "0@lid, *", "123@sXwhatsapp.net", "123@other"} {
		if _, err := parseAllowedChats(raw); err == nil {
			t.Errorf("accepted invalid scope %q", raw)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
	}{
		{"0", 0},
		{"0GiB", 0},
		{"4096", 4096},
		{"4096B", 4096},
		{"1K", 1 << 10},
		{"1KiB", 1 << 10},
		{"1KB", 1000},
		{"512MiB", 512 << 20},
		{"100MB", 100 * 1000 * 1000},
		{"1G", 1 << 30},
		{"10GiB", 10 << 30},
		{" 10gib ", 10 << 30},
		{"2GB", 2 * 1000 * 1000 * 1000},
		{"1T", 1 << 40},
		{"1TiB", 1 << 40},
		{"1TB", 1000 * 1000 * 1000 * 1000},
	}
	for _, tc := range cases {
		got, err := parseByteSize(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d, nil", tc.raw, got, err, tc.want)
		}
	}

	if got, err := parseByteSize("9223372036854775807"); err != nil || got != math.MaxInt64 {
		t.Errorf("parseByteSize(MaxInt64) = %d, %v", got, err)
	}

	for _, bad := range []string{
		"",
		"   ",
		"abc",
		"-1G",
		"+1G",
		"10GiBx",
		"10.5G",
		"9223372036854775808",
		"8388608TiB",
		"99999999999999999999999G",
	} {
		if got, err := parseByteSize(bad); err == nil {
			t.Errorf("parseByteSize(%q) unexpectedly succeeded with %d", bad, got)
		}
	}
}

func TestResolveMediaCacheMax(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	withEnv := func(val string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k == "WHATSAPP_MEDIA_CACHE_MAX" {
				return val, true
			}
			return "", false
		}
	}

	got, err := resolveMediaCacheMax(defaultMediaCacheMax, false, noEnv)
	if err != nil || got != 10<<30 {
		t.Fatalf("default: got %d, %v", got, err)
	}

	got, err = resolveMediaCacheMax(defaultMediaCacheMax, false, withEnv("512MiB"))
	if err != nil || got != 512<<20 {
		t.Fatalf("env override: got %d, %v", got, err)
	}

	got, err = resolveMediaCacheMax("2GiB", true, withEnv("512MiB"))
	if err != nil || got != 2<<30 {
		t.Fatalf("flag must beat env: got %d, %v", got, err)
	}

	if _, err := resolveMediaCacheMax(defaultMediaCacheMax, false, withEnv("")); err == nil {
		t.Fatal("empty WHATSAPP_MEDIA_CACHE_MAX should be rejected")
	}
}

func TestRunArgsVersionAndUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("version: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != version {
		t.Fatalf("want version %q, got %q", version, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	err := runArgs([]string{"unknowncmd"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), `unknown command "unknowncmd"`) {
		t.Fatalf("want unknown command error, got %v", err)
	}
	if !strings.Contains(stderr.String(), "--media-cache-max") {
		t.Fatalf("usage on stderr should document --media-cache-max, got %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runArgs([]string{"--media-cache-max", "bad"}, &stdout, &stderr); err == nil {
		t.Fatal("invalid --media-cache-max should fail")
	}
}

func TestServeHTTPStartupHealthzAndShutdown(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ready := make(chan string, 1)
	done := make(chan error, 1)
	const token = "wamcp_" + "0123456789abcdef0123456789abcdef"

	go func() {
		done <- serveHTTPReady(ctx, mcpserver.Deps{Store: st}, "127.0.0.1:0", token, io.Discard, ready)
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("serveHTTP exited early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP server startup")
	}

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET /healthz = %d %q, want 200 ok", resp.StatusCode, string(body))
	}

	cancel()
	start := time.Now()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for clean HTTP shutdown")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown took too long: %v", elapsed)
	}
}

func TestServeHTTPShutsDownPromptlyWithOpenSSEStream(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ready := make(chan string, 1)
	done := make(chan error, 1)
	const token = "wamcp_" + "0123456789abcdef0123456789abcdef"

	go func() {
		done <- serveHTTPReady(ctx, mcpserver.Deps{Store: st}, "127.0.0.1:0", token, io.Discard, ready)
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("serveHTTP exited early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP server startup")
	}

	// Open an MCP session and keep its SSE stream open during shutdown.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/", strings.NewReader(initBody))
	initReq.Header.Set("Authorization", "Bearer "+token)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	_, _ = io.ReadAll(initResp.Body)
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK || sessionID == "" {
		t.Fatalf("initialize failed: status=%d session=%q", initResp.StatusCode, sessionID)
	}

	sseReq, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", sessionID)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer sseResp.Body.Close()

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown with open SSE returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown with open SSE stream")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown with open SSE stalled for %v (BaseContext not wired?)", elapsed)
	}
}
