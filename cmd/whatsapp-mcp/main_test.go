package main

import (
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
}

func TestCurrentFlagsPass(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--data-dir", "/tmp/x", "--transcribe", "local"},
		{"--http", "127.0.0.1:8765", "--token", "wamcp_x"},
		{"--device-name", "voice"}, // a value that happens to match a removed name
		{"--", "--allow-send"},     // after --, nothing is a flag
	} {
		if err := refuseRemovedFlags(args); err != nil {
			t.Errorf("%v: should pass, got %v", args, err)
		}
	}
}
