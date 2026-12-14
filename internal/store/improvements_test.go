package store

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadPoolIsReadOnlyAndMemoryStoreWorks(t *testing.T) {
	s := newTestStore(t)
	if s.rdb == nil || s.rdb == s.db {
		t.Fatalf("expected separate reader pool for file-backed store")
	}
	if _, err := s.rdb.Exec(`INSERT INTO chats(jid) VALUES('bad@s.whatsapp.net')`); err == nil {
		t.Fatalf("expected reader pool to reject writes")
	}

	mem, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer mem.Close()
	if mem.rdb != mem.db {
		t.Fatalf("expected memory store to share db and rdb")
	}

	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)
	if err := mem.Batch(ctx, func(tx *Store) error {
		return tx.UpsertMessage(ctx, msg("1", "a@s.whatsapp.net", "hello memory", now))
	}); err != nil {
		t.Fatalf("memory batch: %v", err)
	}
	page, err := mem.ListMessages(ctx, MessageFilter{ChatJID: "a@s.whatsapp.net"})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Content != "hello memory" {
		t.Fatalf("memory list: %+v %v", page, err)
	}
	hits, _, err := mem.Search(ctx, "memory", "", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("memory search: %+v %v", hits, err)
	}
}

func TestBatchCommitRollbackPanicAndNested(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	// Error rolls back all writes in the batch.
	wantErr := errors.New("boom")
	err := s.Batch(ctx, func(tx *Store) error {
		if err := tx.UpsertMessage(ctx, msg("1", chat, "rolled back", now)); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("want %v, got %v", wantErr, err)
	}
	if _, n, _ := s.Counts(ctx); n != 0 {
		t.Fatalf("expected rollback to leave 0 messages, got %d", n)
	}

	// Panic rolls back and propagates.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_ = s.Batch(ctx, func(tx *Store) error {
			_ = tx.UpsertMessage(ctx, msg("2", chat, "panicked", now))
			panic("kaboom")
		})
	}()
	if _, n, _ := s.Counts(ctx); n != 0 {
		t.Fatalf("expected panic rollback to leave 0 messages, got %d", n)
	}

	// Nested batch reuses tx, sees uncommitted writes via ListMessages, and commits.
	err = s.Batch(ctx, func(tx *Store) error {
		if err := tx.UpsertMessage(ctx, msg("3", chat, "outer", now)); err != nil {
			return err
		}
		if err := tx.Batch(ctx, func(inner *Store) error {
			if inner != tx {
				t.Fatalf("expected nested Batch to reuse tx store")
			}
			return inner.UpsertMessage(ctx, msg("4", chat, "inner", now.Add(time.Second)))
		}); err != nil {
			return err
		}
		page, err := tx.ListMessages(ctx, MessageFilter{ChatJID: chat})
		if err != nil {
			return err
		}
		if page.Total != 2 || len(page.Messages) != 2 {
			t.Fatalf("expected uncommitted writes visible inside Batch, got %+v", page)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("batch commit: %v", err)
	}
	if _, n, _ := s.Counts(ctx); n != 2 {
		t.Fatalf("expected 2 committed messages, got %d", n)
	}
}

func TestConcurrentReadsDuringBatchWrites(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)
	_ = s.UpsertChat(ctx, Chat{JID: chat, LastSeen: base})
	_ = s.UpsertContact(ctx, Contact{JID: chat, FullName: "Ana"})
	seed(t, s, msg("seed", chat, "initial message", base))

	const batches = 15
	const perBatch = 5
	stop := make(chan struct{})
	errCh := make(chan error, 8)
	var wg sync.WaitGroup

	// Readers run concurrently while Batch holds the single writer connection.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				p, err := s.ListMessages(ctx, MessageFilter{ChatJID: chat, Limit: 500})
				if err != nil {
					errCh <- err
					return
				}
				// Each committed batch adds perBatch messages atomically.
				if (p.Total-1)%perBatch != 0 || p.Total != len(p.Messages) {
					errCh <- errors.New("observed partial batch or inconsistent snapshot")
					return
				}
				if _, err := s.SearchFiltered(ctx, "batch", MessageFilter{ChatJID: chat}); err != nil {
					errCh <- err
					return
				}
				if _, _, err := s.ListChats(ctx, "", 10, 0); err != nil {
					errCh <- err
					return
				}
				if _, _, err := s.SearchContacts(ctx, "Ana", 10); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	for b := range batches {
		err := s.Batch(ctx, func(tx *Store) error {
			for i := range perBatch {
				id := time.Duration(b*perBatch+i) * time.Millisecond
				m := msg("b-"+id.String(), chat, "batch item", base.Add(time.Duration(b*perBatch+i+1)*time.Second))
				if err := tx.UpsertMessage(ctx, m); err != nil {
					return err
				}
			}
			time.Sleep(2 * time.Millisecond)
			return nil
		})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("writer batch %d: %v", b, err)
		}
	}

	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent reader error: %v", err)
	}

	_, count, err := s.Counts(ctx)
	if err != nil || count != 1+batches*perBatch {
		t.Fatalf("want %d messages, got %d (%v)", 1+batches*perBatch, count, err)
	}
}

func TestTranscriptAndMediaPathHelpers(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	voice := msg("V1", chat, "[voice note]", now)
	voice.MsgType, voice.MediaType, voice.MediaPath = "audio", "audio", "/tmp/v1.ogg"
	other := msg("V2", chat, "[image]", now.Add(time.Second))
	other.MsgType, other.MediaType, other.MediaPath = "image", "image", "/tmp/v2.jpg"
	seed(t, s, voice, other)

	if err := s.SetTranscript(ctx, chat, "V1", "meeting moved to friday"); err != nil {
		t.Fatalf("set transcript: %v", err)
	}
	// Missing message must not create a shell row.
	if err := s.SetTranscript(ctx, chat, "NOPE", "phantom"); err != nil {
		t.Fatalf("set transcript missing: %v", err)
	}
	if _, n, _ := s.Counts(ctx); n != 2 {
		t.Fatalf("SetTranscript created shell row: count=%d", n)
	}

	page, err := s.ListMessages(ctx, MessageFilter{ChatJID: chat})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var v1 Message
	for _, m := range page.Messages {
		if m.ID == "V1" {
			v1 = m
		}
	}
	if v1.Transcript != "meeting moved to friday" {
		t.Fatalf("want transcript returned on Message, got %q", v1.Transcript)
	}
	raw, err := json.Marshal(v1)
	if err != nil || !strings.Contains(string(raw), `"transcript":"meeting moved to friday"`) {
		t.Fatalf("want transcript in JSON, got %s (%v)", raw, err)
	}

	if hits, _, err := s.Search(ctx, "friday", "", 10); err != nil || len(hits) != 1 || hits[0].Transcript != "meeting moved to friday" {
		t.Fatalf("want transcript searchable and returned, got %+v %v", hits, err)
	}

	if err := s.ClearMediaPath(ctx, "/tmp/v1.ogg"); err != nil {
		t.Fatalf("clear media path: %v", err)
	}
	m1, err := s.GetMedia(ctx, chat, "V1")
	if err != nil || m1.MediaPath != "" {
		t.Fatalf("want V1 media_path cleared, got %+v %v", m1, err)
	}
	m2, err := s.GetMedia(ctx, chat, "V2")
	if err != nil || m2.MediaPath != "/tmp/v2.jpg" {
		t.Fatalf("want V2 media_path untouched, got %+v %v", m2, err)
	}
}

func TestViewOnceHygiene(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	// Case 1: ViewOnce on initial insert strips media & transcript.
	vo := msg("VO1", chat, "[view-once]", now)
	vo.ViewOnce = true
	vo.MediaType, vo.Filename, vo.MediaURL = "audio", "secret.ogg", "/v/x"
	vo.MediaKey, vo.FileSHA256, vo.FileEncSHA, vo.FileLength = []byte{1}, []byte{2}, []byte{3}, 42
	vo.MediaPath, vo.Transcript = "/tmp/secret.ogg", "secret voice"
	seed(t, s, vo)

	if err := s.SetTranscript(ctx, chat, "VO1", "should not stick"); err != nil {
		t.Fatal(err)
	}
	if hits, _, _ := s.Search(ctx, "secret", "", 10); len(hits) != 0 {
		t.Fatalf("view-once transcript/filename leaked to FTS: %+v", hits)
	}
	if got := list(t, s, MessageFilter{ChatJID: chat}).Messages[0]; got.Transcript != "" || got.Filename != "" || got.MediaType != "" {
		t.Fatalf("view-once kept forbidden fields: %+v", got)
	}

	// Case 2: Normal copy first, then ViewOnce copy wipes media_path and transcript.
	normal := msg("VO2", chat, "[voice note]", now.Add(time.Second))
	normal.MsgType, normal.MediaType, normal.MediaPath, normal.Transcript = "audio", "audio", "/tmp/vo2.ogg", "confidential"
	seed(t, s, normal)

	voLater := msg("VO2", chat, "[view-once]", now.Add(time.Second))
	voLater.ViewOnce = true
	seed(t, s, voLater)

	var mp, tr string
	if err := s.db.QueryRow(`SELECT media_path, transcript FROM messages WHERE chat_jid=? AND id='VO2'`, chat).Scan(&mp, &tr); err != nil {
		t.Fatal(err)
	}
	if mp != "" || tr != "" {
		t.Fatalf("view-once redelivery did not wipe media_path/transcript: %q %q", mp, tr)
	}
	if hits, _, _ := s.Search(ctx, "confidential", "", 10); len(hits) != 0 {
		t.Fatalf("wiped transcript still in FTS: %+v", hits)
	}
}

func TestQuotedFallbackAndCrossAddressQuotes(t *testing.T) {
	const pn, lid = "111@s.whatsapp.net", "222@lid"
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)
	_ = s.ObserveLink(ctx, pn, lid)

	voice := msg("QVOICE", pn, "[voice note]", base)
	voice.MsgType, voice.MediaType, voice.Transcript = "audio", "audio", "transcript beats placeholder"

	peerOrig := msg("QPEER", lid, "from linked lid", base.Add(time.Second))
	peerDel := msg("QPEERDEL", lid, "secret deleted", base.Add(2*time.Second))

	replyVoice := msg("R1", pn, "heard it", base.Add(3*time.Second))
	replyVoice.QuotedID, replyVoice.QuotedFallback = "QVOICE", "stale fallback"

	replyFallback := msg("R2", pn, "reply to missing", base.Add(4*time.Second))
	replyFallback.QuotedID = "MISSING"
	replyFallback.QuotedFallback = strings.Repeat("á", 250)

	replyPeer := msg("R3", pn, "cross addr reply", base.Add(5*time.Second))
	replyPeer.QuotedID, replyPeer.QuotedFallback = "QPEER", "fallback when lid out of scope"

	replyPeerDel := msg("R4", pn, "reply to peer del", base.Add(6*time.Second))
	replyPeerDel.QuotedID, replyPeerDel.QuotedFallback = "QPEERDEL", "must not show"

	seed(t, s, voice, peerOrig, peerDel, replyVoice, replyFallback, replyPeer, replyPeerDel)
	if _, err := s.MarkDeleted(ctx, lid, "QPEERDEL", base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	byID := map[string]Message{}
	for _, m := range list(t, s, MessageFilter{ChatJID: pn}).Messages {
		byID[m.ID] = m
	}
	if byID["R1"].QuotedText != "transcript beats placeholder" {
		t.Errorf("R1 QuotedText = %q", byID["R1"].QuotedText)
	}
	if got := byID["R2"].QuotedText; len([]rune(got)) != 201 || !strings.HasSuffix(got, "…") {
		t.Errorf("R2 QuotedText runes = %d (%q)", len([]rune(got)), got)
	}
	if byID["R3"].QuotedText != "from linked lid" {
		t.Errorf("R3 QuotedText = %q", byID["R3"].QuotedText)
	}
	if byID["R4"].QuotedText != "[deleted]" {
		t.Errorf("R4 QuotedText = %q", byID["R4"].QuotedText)
	}

	// Scope excluding lid must not leak lid's message via qp join.
	scoped := s.Scope([]string{pn})
	sByID := map[string]Message{}
	for _, m := range list(t, scoped, MessageFilter{ChatJID: pn}).Messages {
		sByID[m.ID] = m
	}
	if sByID["R3"].QuotedText != "fallback when lid out of scope" {
		t.Errorf("scoped R3 leaked peer message: %q", sByID["R3"].QuotedText)
	}

	// MarkDeleted erases quoted_text.
	if _, err := s.MarkDeleted(ctx, pn, "R2", base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var qt string
	if err := s.db.QueryRow(`SELECT quoted_text FROM messages WHERE chat_jid=? AND id='R2'`, pn).Scan(&qt); err != nil || qt != "" {
		t.Fatalf("expected deleted quoted_text erased, got %q (%v)", qt, err)
	}
}

func TestOneToOneNamePrecedenceAndCrossAddressResolution(t *testing.T) {
	const pn, lid = "5511999999999@s.whatsapp.net", "7777777@lid"
	const group = "120363000@g.us"
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	_ = s.ObserveLink(ctx, pn, lid)
	_ = s.UpsertChat(ctx, Chat{JID: lid, Name: "Old Chat Push", LastSeen: now})
	_ = s.UpsertContact(ctx, Contact{JID: lid, PushName: "LID Push"})
	_ = s.UpsertContact(ctx, Contact{JID: pn, BusinessName: "Biz Name", FullName: "Address Book Name"})

	_ = s.UpsertChat(ctx, Chat{JID: group, Name: "Team Chat", IsGroup: true, LastSeen: now})
	_ = s.UpsertContact(ctx, Contact{JID: group, FullName: "Wrong Contact"})

	// Check 1:1 and group chat name precedence in ListChats.
	chats, _, err := s.ListChats(ctx, "", 10, 0)
	if err != nil || len(chats) != 2 {
		t.Fatalf("ListChats: %+v %v", chats, err)
	}
	for _, c := range chats {
		if c.JID == lid && c.Name != "Address Book Name" {
			t.Errorf("1:1 chat name precedence wrong: got %q", c.Name)
		}
		if c.JID == group && c.Name != "Team Chat" {
			t.Errorf("group chat name precedence wrong: got %q", c.Name)
		}
	}

	// Check 1:1 without FullName: BusinessName > Chat.Name > PushName.
	const bizJID = "5511888888888@s.whatsapp.net"
	_ = s.UpsertChat(ctx, Chat{JID: bizJID, Name: "Chat Fallback", LastSeen: now})
	_ = s.UpsertContact(ctx, Contact{JID: bizJID, BusinessName: "Cafe Central", PushName: "Ignored Push"})
	gotBiz, _, _ := s.Chats(ctx, "", bizJID, 10, 0)
	if len(gotBiz) != 1 || gotBiz[0].Name != "Cafe Central" {
		t.Fatalf("expected BusinessName over Chat.Name, got %+v", gotBiz)
	}

	// Cross-address SenderName, Mention, Reaction, and Poll Voter resolution.
	m := msg("M1", group, "hello @7777777", now)
	m.SenderJID = lid
	m.MentionJIDs = []string{lid}
	m.PollOptions = []string{"Yes"}
	seed(t, s, m)
	_ = s.SetReaction(ctx, StoredReaction{
		Reaction: Reaction{Emoji: "👍", SenderJID: lid},
		ChatJID:  group, TargetID: "M1", At: now.Add(time.Second),
	})
	_ = s.SetPollVote(ctx, PollVote{
		ChatJID: group, PollID: "M1", VoterJID: lid,
		Options: hashes("Yes"), At: now.Add(time.Second),
	})

	msgs := list(t, s, MessageFilter{ChatJID: group, IncludeReactions: true}).Messages
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(msgs))
	}
	got := msgs[0]
	if got.SenderName != "Address Book Name" {
		t.Errorf("SenderName = %q", got.SenderName)
	}
	if got.ChatName != "Team Chat" {
		t.Errorf("ChatName = %q", got.ChatName)
	}
	if got.Content != "hello @Address Book Name" {
		t.Errorf("Mention resolution content = %q", got.Content)
	}
	if len(got.Reactions) != 1 || got.Reactions[0].SenderName != "Address Book Name" {
		t.Errorf("Reaction SenderName = %+v", got.Reactions)
	}
	if got.Poll == nil || len(got.Poll.Options[0].Voters) != 1 || got.Poll.Options[0].Voters[0].SenderName != "Address Book Name" {
		t.Errorf("Poll Voter SenderName = %+v", got.Poll)
	}

	// Direct message on lid resolves ChatName from pn when unrestricted,
	// and does not leak pn when scoped to lid alone.
	seed(t, s, msg("DM1", lid, "hi", now))
	dmUnrestricted := list(t, s, MessageFilter{ChatJID: lid}).Messages[0]
	if dmUnrestricted.ChatName != "Address Book Name" {
		t.Errorf("DM ChatName = %q", dmUnrestricted.ChatName)
	}
	dmScoped := list(t, s.Scope([]string{lid}), MessageFilter{ChatJID: lid}).Messages[0]
	if dmScoped.ChatName != "Old Chat Push" {
		t.Errorf("scoped DM ChatName leaked pn: %q", dmScoped.ChatName)
	}
}

func TestReconcilePendingDeletionAndPollVotes(t *testing.T) {
	const pn, lid = "5511777777777@s.whatsapp.net", "8888888@lid"
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)
	_ = s.ObserveLink(ctx, pn, lid)

	// 1. Deletion recorded on pn before original arrives on lid.
	if _, err := s.MarkDeleted(ctx, pn, "DEL1", base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	seed(t, s, msg("DEL1", lid, "never resurrect", base))
	if got := list(t, s, MessageFilter{ChatJID: lid}).Messages; len(got) != 0 {
		t.Fatalf("cross-address deletion resurrected: %+v", got)
	}
	if hits, _, _ := s.Search(ctx, "resurrect", "", 10); len(hits) != 0 {
		t.Fatalf("cross-address deleted message in FTS: %+v", hits)
	}

	// 2. Poll votes recorded on pn before poll message arrives on lid.
	sum := sha256.Sum256([]byte("Pizza"))
	if err := s.SetPollVote(ctx, PollVote{
		ChatJID: pn, PollID: "POLL1", VoterJID: pn, IsFromMe: false,
		Options: [][]byte{sum[:]}, At: base.Add(10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPollVote(ctx, PollVote{
		ChatJID: pn, PollID: "POLL1", VoterJID: "me@s.whatsapp.net", IsFromMe: true,
		Options: [][]byte{sum[:]}, At: base.Add(20 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	poll := msg("POLL1", lid, "[poll] Dinner?", base)
	poll.MsgType, poll.PollOptions = "poll", []string{"Pizza", "Pasta"}
	seed(t, s, poll)

	msgs := list(t, s, MessageFilter{ChatJID: lid}).Messages
	if len(msgs) != 1 || msgs[0].Poll == nil {
		t.Fatalf("want reconciled poll, got %+v", msgs)
	}
	pizza := msgs[0].Poll.Options[0]
	if pizza.Votes != 2 || len(pizza.Voters) != 2 {
		t.Fatalf("want 2 reconciled votes, got %+v", pizza)
	}
	if pizza.Voters[0].SenderJID != lid || pizza.Voters[1].SenderJID != "me@s.whatsapp.net" {
		t.Errorf("unexpected voter JIDs after reconcile: %+v", pizza.Voters)
	}

	var leftover int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM poll_votes WHERE chat_jid=? AND poll_id='POLL1'`, pn).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("expected old pn poll_votes cleaned up, got %d (%v)", leftover, err)
	}
}

func TestFoldSearchContactsAndChats(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	const pn, lid = "5511666666666@s.whatsapp.net", "9999999@lid"
	_ = s.ObserveLink(ctx, pn, lid)

	_ = s.UpsertContact(ctx, Contact{JID: pn, FullName: "José Álvares"})
	_ = s.UpsertContact(ctx, Contact{JID: lid, PushName: "Zé"})
	_ = s.UpsertContact(ctx, Contact{JID: "5511555555555@s.whatsapp.net", BusinessName: "São Paulo Bakery"})
	_ = s.UpsertContact(ctx, Contact{JID: "5511444444444@s.whatsapp.net", FullName: "Ana 100%_real\\deal"})
	_ = s.UpsertContact(ctx, Contact{JID: "5511333333333@s.whatsapp.net", FullName: "Ana 1000XrealXdeal"})
	_ = s.UpsertContact(ctx, Contact{JID: "120363999@g.us", FullName: "Group Should Be Excluded"})

	_ = s.UpsertChat(ctx, Chat{JID: lid, LastSeen: now})
	_ = s.UpsertChat(ctx, Chat{JID: "5511555555555@s.whatsapp.net", LastSeen: now.Add(time.Second)})

	// Accent folding in ListChats.
	chats, _, err := s.ListChats(ctx, "sao paulo", 10, 0)
	if err != nil || len(chats) != 1 || chats[0].Name != "São Paulo Bakery" {
		t.Fatalf("folded ListChats: %+v %v", chats, err)
	}
	chats, _, err = s.ListChats(ctx, "ALVARES", 10, 0)
	if err != nil || len(chats) != 1 || chats[0].JID != lid || chats[0].LinkedJID != pn {
		t.Fatalf("folded merged ListChats: %+v %v", chats, err)
	}

	// SearchContacts merges PN/LID, folds accents, excludes groups, orders FullName first.
	all, hasMore, err := s.SearchContacts(ctx, "", 2)
	if err != nil || !hasMore || len(all) != 2 {
		t.Fatalf("SearchContacts pagination: %+v hasMore=%v err=%v", all, hasMore, err)
	}
	if all[0].FullName != "Ana 100%_real\\deal" || all[1].FullName != "Ana 1000XrealXdeal" {
		t.Fatalf("expected FullName alphabetical ordering, got %+v", all)
	}

	// Merged contact searchable by push name on LID and full name on PN.
	jose, _, err := s.SearchContacts(ctx, "ze", 10)
	if err != nil || len(jose) != 1 || jose[0].JID != lid || jose[0].LinkedJID != pn || jose[0].FullName != "José Álvares" || jose[0].PushName != "Zé" {
		t.Fatalf("merged contact search by push name: %+v %v", jose, err)
	}

	// Special LIKE characters are escaped literally.
	lit, _, err := s.SearchContacts(ctx, "100%_real\\deal", 10)
	if err != nil || len(lit) != 1 || lit[0].FullName != "Ana 100%_real\\deal" {
		t.Fatalf("LIKE escaping failed: %+v %v", lit, err)
	}
}

func TestFTSFilenamePrefixAndSearchFilters(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)
	const grp = "120363111@g.us"
	const senderPN, senderLID = "5511111111111@s.whatsapp.net", "1111111@lid"
	_ = s.ObserveLink(ctx, senderPN, senderLID)

	m1 := msg("1", grp, "please review", base)
	m1.SenderJID, m1.MediaType, m1.Filename = senderPN, "document", "retainer_agreement.pdf"

	m2 := msg("2", grp, "photo of receipt receipt receipt", base.Add(time.Minute))
	m2.SenderJID, m2.MediaType, m2.Filename = senderLID, "image", "receipt.jpg"

	m3 := msg("3", grp, "receipt from yesterday", base.Add(2*time.Minute))
	m3.SenderJID, m3.MediaType = "other@s.whatsapp.net", "text"

	seed(t, s, m1, m2, m3)

	// Filename FTS + prefix wildcard *.
	hits, _, err := s.Search(ctx, "retain*", grp, 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "1" {
		t.Fatalf("filename prefix search: %+v %v", hits, err)
	}

	// Sort: "recent" overrides BM25 density.
	bm25Page, err := s.SearchFiltered(ctx, "receipt", MessageFilter{ChatJID: grp})
	if err != nil || len(bm25Page.Messages) != 2 || bm25Page.Messages[0].ID != "2" {
		t.Fatalf("expected BM25 id 2 first, got %+v %v", bm25Page.Messages, err)
	}
	recentPage, err := s.SearchFiltered(ctx, "receipt", MessageFilter{ChatJID: grp, Sort: "recent"})
	if err != nil || len(recentPage.Messages) != 2 || recentPage.Messages[0].ID != "3" {
		t.Fatalf("expected recent id 3 first, got %+v %v", recentPage.Messages, err)
	}

	// Offset + HasMore in SearchFiltered.
	offPage, err := s.SearchFiltered(ctx, "receipt", MessageFilter{ChatJID: grp, Sort: "recent", Limit: 1, Offset: 1})
	if err != nil || offPage.HasMore || len(offPage.Messages) != 1 || offPage.Messages[0].ID != "2" {
		t.Fatalf("offset page: %+v %v", offPage, err)
	}

	// SenderJID matches across chat_peers in ListMessages and SearchFiltered.
	bySender, err := s.ListMessages(ctx, MessageFilter{ChatJID: grp, SenderJID: senderPN})
	if err != nil || bySender.Total != 2 || len(bySender.Messages) != 2 {
		t.Fatalf("sender filter ListMessages: %+v %v", bySender, err)
	}
	byMedia, err := s.ListMessages(ctx, MessageFilter{ChatJID: grp, MediaType: "document"})
	if err != nil || byMedia.Total != 1 || byMedia.Messages[0].ID != "1" {
		t.Fatalf("media_type filter ListMessages: %+v %v", byMedia, err)
	}
	byMediaSearch, err := s.SearchFiltered(ctx, "", MessageFilter{ChatJID: grp, MediaType: "image"})
	if err != nil || len(byMediaSearch.Messages) != 1 || byMediaSearch.Messages[0].ID != "2" {
		t.Fatalf("media_type filter SearchFiltered: %+v %v", byMediaSearch, err)
	}

	// Newer checkpoint rejected when combined with SenderJID or MediaType.
	unfiltered, err := s.ListMessages(ctx, MessageFilter{ChatJID: grp})
	if err != nil || unfiltered.Checkpoint == "" {
		t.Fatalf("expected checkpoint: %+v %v", unfiltered, err)
	}
	if _, err := s.ListMessages(ctx, MessageFilter{ChatJID: grp, Newer: unfiltered.Checkpoint, SenderJID: senderPN}); err == nil {
		t.Fatal("expected error combining Newer with SenderJID")
	}
	if _, err := s.ListMessages(ctx, MessageFilter{ChatJID: grp, Newer: unfiltered.Checkpoint, MediaType: "image"}); err == nil {
		t.Fatal("expected error combining Newer with MediaType")
	}
}

func TestMigrateOldFTSDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_fts.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := msg("L1", chat, "see attached", time.Unix(1_700_000_000, 0))
	m.MediaType, m.Filename = "document", "contract_2025.pdf"
	seed(t, s, m)

	// Downgrade FTS5 virtual table and triggers to the pre-filename version.
	if _, err := s.db.Exec(`
		DROP TRIGGER messages_fts_insert;
		DROP TRIGGER messages_fts_delete;
		DROP TRIGGER messages_fts_update;
		DROP TABLE messages_fts;
		CREATE VIRTUAL TABLE messages_fts USING fts5(
			content,
			transcript,
			content = 'messages',
			content_rowid = 'rowid',
			tokenize = "unicode61 remove_diacritics 2"
		);
		CREATE TRIGGER messages_fts_insert AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, content, transcript) VALUES (new.rowid, new.content, new.transcript);
		END;
		CREATE TRIGGER messages_fts_delete AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content, transcript) VALUES ('delete', old.rowid, old.content, old.transcript);
		END;
		CREATE TRIGGER messages_fts_update AFTER UPDATE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, content, transcript) VALUES ('delete', old.rowid, old.content, old.transcript);
			INSERT INTO messages_fts(rowid, content, transcript) VALUES (new.rowid, new.content, new.transcript);
		END;
		INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
		PRAGMA user_version = 0;
	`); err != nil {
		t.Fatalf("simulate legacy fts: %v", err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen upgraded fts: %v", err)
	}
	defer s.Close()

	var uv int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil || uv != 2 {
		t.Fatalf("expected user_version=2, got %d (%v)", uv, err)
	}
	hits, _, err := s.Search(t.Context(), "contract_2025", "", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "L1" {
		t.Fatalf("expected legacy filename indexed after rebuild: %+v %v", hits, err)
	}
}

func TestPhraseSearchAndFromMeFilters(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)

	m1 := msg("1", chat, "preciso da nota fiscal hoje", base)
	m1.IsFromMe = true
	m2 := msg("2", chat, "nota sobre revisão fiscal amanhã", base.Add(time.Minute))
	m2.IsFromMe = false
	m3 := msg("3", chat, "outra nota fiscalizada", base.Add(2*time.Minute))
	m3.IsFromMe = true
	seed(t, s, m1, m2, m3)

	// Exact phrase matches adjacent words only, not separated words.
	phraseHits, _, err := s.Search(ctx, `"nota fiscal"`, chat, 10)
	if err != nil || len(phraseHits) != 1 || phraseHits[0].ID != "1" {
		t.Fatalf("exact phrase search: got %+v err=%v", phraseHits, err)
	}
	// Phrase with trailing prefix wildcard matches "nota fiscal" and "nota fiscalizada".
	prefixPhrase, _, err := s.Search(ctx, `"nota fisc"*`, chat, 10)
	if err != nil || len(prefixPhrase) != 2 {
		t.Fatalf("prefix phrase search: got %+v err=%v", prefixPhrase, err)
	}
	// Unclosed quote falls back safely without FTS error.
	if _, _, err := s.Search(ctx, `"unclosed phrase`, chat, 10); err != nil {
		t.Fatalf("unclosed quote errored: %v", err)
	}

	// from_me alone works in SearchFiltered and ListMessages.
	tr := true
	fa := false
	sentSearch, err := s.SearchFiltered(ctx, "", MessageFilter{ChatJID: chat, FromMe: &tr})
	if err != nil || len(sentSearch.Messages) != 2 {
		t.Fatalf("SearchFiltered from_me=true: %+v %v", sentSearch, err)
	}
	recvList, err := s.ListMessages(ctx, MessageFilter{ChatJID: chat, FromMe: &fa})
	if err != nil || recvList.Total != 1 || recvList.Messages[0].ID != "2" || recvList.Checkpoint != "" {
		t.Fatalf("ListMessages from_me=false: %+v %v", recvList, err)
	}
	unfiltered, err := s.ListMessages(ctx, MessageFilter{ChatJID: chat})
	if err != nil || unfiltered.Checkpoint == "" {
		t.Fatalf("expected checkpoint: %+v %v", unfiltered, err)
	}
	if _, err := s.ListMessages(ctx, MessageFilter{ChatJID: chat, Newer: unfiltered.Checkpoint, FromMe: &tr}); err == nil {
		t.Fatal("expected error combining Newer with FromMe")
	}
}

func TestListMessagesAroundAnchorAndEdges(t *testing.T) {
	const pn, lid = "5511000000001@s.whatsapp.net", "1000001@lid"
	s := newTestStore(t)
	ctx := t.Context()
	base := time.Unix(1_700_000_000, 0)
	_ = s.ObserveLink(ctx, pn, lid)

	// 7 messages across linked PN and LID addresses.
	for i := range 7 {
		target := pn
		if i%2 == 1 {
			target = lid
		}
		seed(t, s, msg(string(rune('A'+i)), target, "msg", base.Add(time.Duration(i)*time.Minute)))
	}

	// Middle anchor D (index 3), limit 5 -> F, E, D, C, B (newest first), has_more=true (A remains).
	mid, err := s.ListMessages(ctx, MessageFilter{ChatJID: pn, AroundMessageID: "D", Limit: 5})
	if err != nil {
		t.Fatalf("around middle: %v", err)
	}
	gotIDs := make([]string, len(mid.Messages))
	for i, m := range mid.Messages {
		gotIDs[i] = m.ID
	}
	if strings.Join(gotIDs, ",") != "F,E,D,C,B" || !mid.HasMore || mid.Next == nil || mid.Total != 7 {
		t.Fatalf("around middle unexpected: ids=%v hasMore=%v next=%v total=%d", gotIDs, mid.HasMore, mid.Next, mid.Total)
	}

	// Continue backwards from Next cursor -> should yield A.
	rest, err := s.ListMessages(ctx, MessageFilter{ChatJID: pn, After: mid.Next, Limit: 5})
	if err != nil || len(rest.Messages) != 1 || rest.Messages[0].ID != "A" || rest.HasMore {
		t.Fatalf("paging after around cursor: %+v %v", rest, err)
	}

	// Oldest anchor A (index 0), limit 3 -> C, B, A (redistributes budget to newer), has_more=false.
	oldest, err := s.ListMessages(ctx, MessageFilter{ChatJID: lid, AroundMessageID: "A", Limit: 3})
	if err != nil {
		t.Fatalf("around oldest: %v", err)
	}
	gotIDs = make([]string, len(oldest.Messages))
	for i, m := range oldest.Messages {
		gotIDs[i] = m.ID
	}
	if strings.Join(gotIDs, ",") != "C,B,A" || oldest.HasMore {
		t.Fatalf("around oldest unexpected: ids=%v hasMore=%v", gotIDs, oldest.HasMore)
	}

	// Newest anchor G (index 6), limit 3 -> G, F, E (redistributes budget to older), has_more=true.
	newest, err := s.ListMessages(ctx, MessageFilter{ChatJID: pn, AroundMessageID: "G", Limit: 3})
	if err != nil {
		t.Fatalf("around newest: %v", err)
	}
	gotIDs = make([]string, len(newest.Messages))
	for i, m := range newest.Messages {
		gotIDs[i] = m.ID
	}
	if strings.Join(gotIDs, ",") != "G,F,E" || !newest.HasMore {
		t.Fatalf("around newest unexpected: ids=%v hasMore=%v", gotIDs, newest.HasMore)
	}

	// Missing anchor or invalid filter combinations error cleanly.
	if _, err := s.ListMessages(ctx, MessageFilter{ChatJID: pn, AroundMessageID: "MISSING"}); err == nil {
		t.Fatal("expected error for missing anchor")
	}
	if _, err := s.ListMessages(ctx, MessageFilter{AroundMessageID: "D"}); err == nil {
		t.Fatal("expected error without chat_jid")
	}
	if _, err := s.ListMessages(ctx, MessageFilter{ChatJID: pn, AroundMessageID: "D", Since: &base}); err == nil {
		t.Fatal("expected error combining around_message_id with since")
	}
}

func TestCrossAddressGetMediaEditMentionsCountsContactsAndPendingSTT(t *testing.T) {
	const pn, lid = "5511999900001@s.whatsapp.net", "9990001@lid"
	const grp = "120363888@g.us"
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0)

	_ = s.ObserveLink(ctx, pn, lid)
	_ = s.UpsertChat(ctx, Chat{JID: pn, LastSeen: now})
	_ = s.UpsertChat(ctx, Chat{JID: lid, LastSeen: now.Add(time.Second)})
	_ = s.UpsertChat(ctx, Chat{JID: grp, Name: "Team", IsGroup: true, LastSeen: now})
	_ = s.UpsertContact(ctx, Contact{JID: pn, FullName: "Ana Silva"})
	_ = s.UpsertContact(ctx, Contact{JID: "5511999900002@s.whatsapp.net", FullName: "Bruno Costa"})
	_ = s.UpsertContact(ctx, Contact{JID: "5511999900003@s.whatsapp.net", FullName: "Carla Dias"})

	// Counts deduplicates verified PN/LID chat pairs (pn+lid = 1, grp = 1 -> 2 total).
	chatsCount, _, err := s.Counts(ctx)
	if err != nil || chatsCount != 2 {
		t.Fatalf("expected 2 deduplicated chats, got %d (%v)", chatsCount, err)
	}

	// SearchContactsPage supports offset paging.
	page1, more1, err := s.SearchContactsPage(ctx, "", 2, 0)
	if err != nil || len(page1) != 2 || !more1 {
		t.Fatalf("contacts page 1: %+v more=%v err=%v", page1, more1, err)
	}
	page2, more2, err := s.SearchContactsPage(ctx, "", 2, 2)
	if err != nil || len(page2) != 1 || more2 || page2[0].FullName != "Carla Dias" {
		t.Fatalf("contacts page 2: %+v more=%v err=%v", page2, more2, err)
	}

	// GetMedia falls back across verified PN/LID and respects allowlist.
	doc := msg("DOC1", pn, "[document]", now)
	doc.MsgType, doc.MediaType, doc.MediaURL = "document", "document", "/v/doc1"
	seed(t, s, doc)

	gotMedia, err := s.GetMedia(ctx, lid, "DOC1")
	if err != nil || gotMedia.ChatJID != pn || gotMedia.MediaURL != "/v/doc1" {
		t.Fatalf("cross-address GetMedia: %+v %v", gotMedia, err)
	}
	if _, err := s.Scope([]string{lid}).GetMedia(ctx, lid, "DOC1"); err == nil {
		t.Fatal("scoped GetMedia leaked media from disallowed linked address")
	}

	// Group edit from LID matches original sent by linked PN without AltSenderJID.
	orig := msg("GE1", grp, "hello @9990001", now)
	orig.SenderJID = pn
	orig.MentionJIDs = []string{lid}
	reply := msg("GE2", grp, "agreed", now.Add(time.Second))
	reply.QuotedID = "GE1"
	seed(t, s, orig, reply)

	if err := s.ApplyEdit(ctx, Edit{
		ChatJID: grp, ID: "GE1", SenderJID: lid,
		Content: "edited @9990001", MsgType: "text",
		Mentions: []string{lid}, At: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	msgs := list(t, s, MessageFilter{ChatJID: grp}).Messages
	byID := map[string]Message{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	if byID["GE1"].Content != "edited @Ana Silva" || !byID["GE1"].Edited {
		t.Fatalf("group cross-address edit failed: %+v", byID["GE1"])
	}
	if byID["GE2"].QuotedText != "edited @Ana Silva" {
		t.Fatalf("quoted_text mention was not resolved: %q", byID["GE2"].QuotedText)
	}

	// Pending transcription lifecycle: mark -> list -> clear / set transcript / delete.
	ptt1 := msg("PTT1", pn, "[voice note]", now.Add(3*time.Second))
	ptt1.MsgType, ptt1.MediaType, ptt1.MediaURL = "audio", "audio", "/v/ptt1"
	ptt2 := msg("PTT2", pn, "[voice note]", now.Add(4*time.Second))
	ptt2.MsgType, ptt2.MediaType, ptt2.MediaURL = "audio", "audio", "/v/ptt2"
	seed(t, s, ptt1, ptt2)

	if err := s.MarkTranscriptionPending(ctx, pn, "PTT1"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkTranscriptionPending(ctx, pn, "PTT2"); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingTranscriptions(ctx, 10)
	if err != nil || len(pending) != 2 || pending[0].MessageID != "PTT2" || pending[1].MessageID != "PTT1" {
		t.Fatalf("PendingTranscriptions: %+v %v", pending, err)
	}
	if err := s.SetTranscript(ctx, pn, "PTT2", "done"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearTranscriptionPending(ctx, pn, "PTT1"); err != nil {
		t.Fatal(err)
	}
	pending, err = s.PendingTranscriptions(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending after SetTranscript+Clear, got %+v %v", pending, err)
	}

	// Partial indexes exist.
	for _, idx := range []string{"idx_messages_media_path", "idx_messages_media_type", "idx_messages_stt_pending"} {
		var name string
		if err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Errorf("missing expected index %s: %v", idx, err)
		}
	}
}
