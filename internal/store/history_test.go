package store

import (
	"testing"
	"time"
)

func TestLinkConflictsNeverMerge(t *testing.T) {
	const pn, lid = "12@s.whatsapp.net", "33@lid"
	for _, conflict := range [][2]string{{pn, "44@lid"}, {"55@s.whatsapp.net", lid}} {
		s := newTestStore(t)
		ctx := t.Context()
		for i, jid := range []string{pn, lid} {
			if err := s.UpsertChat(ctx, Chat{JID: jid, LastSeen: time.Unix(int64(i), 0)}); err != nil {
				t.Fatal(err)
			}
			seed(t, s, msg("a", jid, "day", time.Now()))
		}
		if err := s.ObserveLink(ctx, lid, pn); err != nil {
			t.Fatal(err)
		}
		chats, more, err := s.ListChats(ctx, "12", 1, 0)
		if err != nil || more || len(chats) != 1 || chats[0].JID != lid || chats[0].LinkedJID != pn || chats[0].LastSeen.Unix() != 1 {
			t.Fatalf("merged: %+v %v", chats, err)
		}
		if err := s.ObserveLink(ctx, conflict[0], conflict[1]); err != nil {
			t.Fatal(err)
		}
		for _, j := range []string{pn, lid} {
			p, err := s.SearchFiltered(ctx, "day", MessageFilter{ChatJID: j})
			if err != nil || !p.LinkUncertain || len(p.Messages) != 1 || p.Messages[0].ChatJID != j {
				t.Fatalf("conflict %+v %v", p, err)
			}
		}
	}
}

func TestRestrictedHistory(t *testing.T) {
	const pn, lid = "12@s.whatsapp.net", "33@lid"
	s := newTestStore(t)
	ctx := t.Context()
	for _, jid := range []string{pn, lid} {
		if err := s.UpsertChat(ctx, Chat{JID: jid}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertContact(ctx, Contact{JID: jid, FullName: "Name"}); err != nil {
			t.Fatal(err)
		}
		seed(t, s, msg("a", jid, "day", time.Now()))
	}
	if err := s.ObserveLink(ctx, pn, lid); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordGap(ctx, lid, "missing"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordBoundary(ctx, lid, true); err != nil {
		t.Fatal(err)
	}
	r := s.Scope([]string{pn})
	if chats, n, err := r.Counts(ctx); err != nil || n != 1 || chats != 1 {
		t.Fatalf("count %d %d %v", chats, n, err)
	}
	if chats, _, err := r.ListChats(ctx, "", 1, 0); err != nil || len(chats) != 1 || chats[0].LinkedJID != "" || chats[0].JID != pn {
		t.Fatalf("%v %v", chats, err)
	}
	if contacts, hasMore, err := r.SearchContacts(ctx, "Name", 10); err != nil || hasMore || len(contacts) != 1 || contacts[0].JID != pn {
		t.Fatalf("%v %v %v", contacts, hasMore, err)
	}
	for _, jid := range []string{"", pn} {
		p, err := r.SearchFiltered(ctx, "day", MessageFilter{ChatJID: jid})
		if err != nil || len(p.Messages) != 1 || p.Messages[0].ChatJID != pn || p.Missing != 0 || p.Import != "unknown" || p.LinkedJID != "" {
			t.Fatalf("%+v %v", p, err)
		}
	}
	if _, err := r.ListMessages(ctx, MessageFilter{ChatJID: lid}); err != ErrDenied {
		t.Fatalf("denied: %v", err)
	}
	if _, err := r.GetMedia(ctx, lid, "a"); err != ErrDenied {
		t.Fatal(err)
	}
	if _, n, err := s.Scope([]string{}).Counts(ctx); err != nil || n != 0 {
		t.Fatalf("empty scope %d %v", n, err)
	}
}

func TestGlobalCheckpointBoundToChatScope(t *testing.T) {
	s := newTestStore(t)
	p, err := s.Scope([]string{"a"}).ListMessages(t.Context(), MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Scope([]string{"a", "b"}).ListMessages(t.Context(), MessageFilter{Newer: p.Checkpoint}); err == nil {
		t.Fatal("accepted a checkpoint for a different allowlist")
	}
}
