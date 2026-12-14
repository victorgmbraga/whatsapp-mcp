package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
