package mcpserver

import (
	"fmt"
	"time"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

func dateRange(f *store.MessageFilter, since, until string) error {
	for _, bound := range []struct {
		name, value string
		dest        **time.Time
	}{
		{"since", since, &f.Since}, {"until", until, &f.Until},
	} {
		if bound.value == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, bound.value)
		if err != nil {
			return fmt.Errorf("%s must be RFC3339, for example 2026-08-01T00:00:00Z: %w", bound.name, err)
		}
		*bound.dest = &t
	}
	if f.Since != nil && f.Until != nil && f.Since.After(*f.Until) {
		return fmt.Errorf("since must not be later than until")
	}
	return nil
}

func historyNote(h store.History, syncing bool) string {
	var note string
	if syncing {
		note += " History is still syncing."
	}
	switch h.Import {
	case "partial":
		note += " WhatsApp reported older messages on the phone that were not imported."
	case "unknown":
		note += " Import coverage is unknown. The oldest stored message may not be the beginning."
	}
	if h.Missing > 0 {
		note += " Some messages could not be decrypted and are missing."
	}
	if h.LinkUncertain {
		note += " Only one address could be read. This conversation may also exist under another address."
	}
	return note
}
