package wa

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

// Live messages and history sync go through one path, record, so the two
// cannot disagree about what a message is. They used to: history skipped the
// unwrapping whatsmeow does for live messages, so the same document read as a
// document live and as "[documentWithCaptionMessage]" from history.
//
// History arrives once, while the device is being linked, and WhatsApp never
// sends it again. A message recorded wrongly then stays wrong until the
// device is unlinked and linked again.

// outcome says what record did with a message.
type outcome int

const (
	// ignored: WhatsApp's own bookkeeping, or a chat that is not a conversation.
	ignored outcome = iota
	// stored: a message, new or redelivered.
	stored
	// changed: an edit, a deletion, a reaction or a poll vote, applied to an
	// earlier message.
	changed
)

// onMessage persists a live incoming or outgoing message.
func (c *Client) onMessage(ctx context.Context, evt *events.Message) {
	// In a direct chat the alternate address belongs to the peer. On
	// outgoing messages SenderAlt would identify our own account.
	if !evt.Info.IsGroup {
		alt := evt.Info.SenderAlt
		if evt.Info.IsFromMe {
			alt = evt.Info.RecipientAlt
		}
		if !alt.IsEmpty() {
			_ = c.st.ObserveLink(ctx, evt.Info.Chat.ToNonAD().String(), alt.ToNonAD().String())
		}
	} else if !evt.Info.Sender.IsEmpty() && !evt.Info.SenderAlt.IsEmpty() {
		_ = c.st.ObserveLink(ctx, evt.Info.Sender.ToNonAD().String(), evt.Info.SenderAlt.ToNonAD().String())
	}
	// whatsmeow has already taken the view-once envelope off and says so.
	msg, once := peel(evt.Message)
	once = once || evt.IsViewOnce
	result := c.record(ctx, evt.Info, msg, once)
	if result == ignored {
		return
	}
	c.notePushName(ctx, evt.Info)
	if result != stored {
		return
	}
	c.noteChat(ctx, evt.Info)

	if c.transcribes(msg, once) {
		chatJID := evt.Info.Chat.ToNonAD().String()
		if err := c.st.MarkTranscriptionPending(ctx, chatJID, evt.Info.ID); err != nil {
			c.printf("transcription: mark pending %s: %v\n", evt.Info.ID, err)
		}
		c.enqueueVoiceNote(evt.Info, msg.GetAudioMessage())
	}
}

// transcribes says whether a message gets a transcript. Only voice notes
// (PTT) below the provider limit are queued, and a view-once voice note is
// meant to be heard once, so a transcript would keep it for good.
func (c *Client) transcribes(msg *waE2E.Message, once bool) bool {
	audio := msg.GetAudioMessage()
	if c.stt == nil || audio == nil || !audio.GetPTT() || viewOnceMedia(msg, once) {
		return false
	}
	return audio.GetFileLength() == 0 || audio.GetFileLength() <= maxTranscribeBytes
}

// onUnavailable records a view-once message sent to this account.
//
// WhatsApp does not give one to a linked device at all: it arrives with no
// content, marked view-once, and can only be opened on the phone. It used to
// be dropped, so a reply like "nice photo" answered nothing visible. For any
// other message that could not be read, whatsmeow asks for it again, and it
// arrives as an ordinary message if that works.
func (c *Client) onUnavailable(ctx context.Context, evt *events.UndecryptableMessage) {
	chatJID := evt.Info.Chat.ToNonAD().String()
	if evt.Info.ID == "" || isNotAConversation(chatJID) {
		return
	}
	if !evt.IsUnavailable || evt.UnavailableType != events.UnavailableTypeViewOnce {
		_ = c.st.RecordGap(ctx, chatJID, evt.Info.ID)
		return
	}
	sender := ""
	if !evt.Info.Sender.IsEmpty() {
		sender = evt.Info.Sender.ToNonAD().String()
	}
	err := c.st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
		ID:        evt.Info.ID,
		ChatJID:   chatJID,
		SenderJID: sender,
		Content:   "[view-once message: it can only be opened on the phone]",
		Timestamp: evt.Info.Timestamp,
		IsFromMe:  evt.Info.IsFromMe,
		MsgType:   "view_once",
		ViewOnce:  true,
	}})
	if err != nil {
		return
	}
	c.notePushName(ctx, evt.Info)
	c.noteChat(ctx, evt.Info)
}

// noteChat records the chat a new message arrived in.
func (c *Client) noteChat(ctx context.Context, info types.MessageInfo) {
	c.noteChatWith(ctx, c.st, info)
}

func (c *Client) noteChatWith(ctx context.Context, st *store.Store, info types.MessageInfo) {
	// Only an INBOUND message may name a chat.
	//
	// evt.Info.PushName is the sender's name, which on a message you sent is
	// your own. Writing it unconditionally renamed every conversation after
	// your own name the moment you replied, so a thread with one person
	// silently became a thread apparently with yourself. The bug was invisible
	// on chats that had a contact record to fall back on and obvious on the
	// ones that did not.
	//
	// An empty name never overwrites a stored one, so leaving it blank here
	// keeps whatever the chat already had.
	name := ""
	if !info.IsFromMe && !info.IsGroup {
		name = info.PushName
	}
	_ = st.UpsertChat(ctx, store.Chat{
		JID:      info.Chat.ToNonAD().String(),
		Name:     name,
		IsGroup:  info.IsGroup,
		LastSeen: info.Timestamp,
	})
}

const historyBatchSize = 500

// onHistorySync persists a batch of backfilled conversations.
//
// The store deliberately does not enforce the chat reference, so a message
// that arrives before its chat is kept rather than dropped.
func (c *Client) onHistorySync(ctx context.Context, evt *events.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}
	if !c.tryBeginSync() {
		return
	}
	defer c.syncWG.Done()

	c.setSyncing(true, int(evt.Data.GetProgress()))
	defer c.setSyncing(false, 0)

	mappings := evt.Data.GetPhoneNumberToLidMappings()
	pushnames := evt.Data.GetPushnames()
	inlineContacts := evt.Data.GetInlineContacts()
	if len(mappings) > 0 || len(pushnames) > 0 || len(inlineContacts) > 0 {
		if err := c.st.Batch(ctx, func(st *store.Store) error {
			for _, pair := range mappings {
				_ = st.ObserveLink(ctx, pair.GetPnJID(), pair.GetLidJID())
			}
			for _, p := range pushnames {
				jid := normalizeJID(p.GetID())
				if jid.IsEmpty() || jid.Server == types.GroupServer || isNotAConversation(jid.String()) || !usableName(p.GetPushname()) {
					continue
				}
				_ = st.UpsertContact(ctx, store.Contact{
					JID:      jid.String(),
					PushName: p.GetPushname(),
				})
			}
			for _, ic := range inlineContacts {
				pn := jidString(normalizeJID(ic.GetPnJID()))
				lid := jidString(normalizeJID(ic.GetLidJID()))
				if pn != "" && lid != "" {
					_ = st.ObserveLink(ctx, pn, lid)
				}
				target := firstNonEmpty(pn, lid)
				name := firstNonEmpty(ic.GetFullName(), ic.GetFirstName())
				if target != "" && !isNotAConversation(target) && name != "" {
					_ = st.UpsertContact(ctx, store.Contact{
						JID:      target,
						FullName: name,
					})
				}
			}
			return nil
		}); err != nil {
			c.printf("history sync metadata batch error: %v\n", err)
		}
	}

	own := c.ownJID()
	for _, conv := range evt.Data.GetConversations() {
		chatJID := normalizeJID(conv.GetID())
		if chatJID.IsEmpty() || isNotAConversation(chatJID.String()) {
			continue
		}

		jid := chatJID.String()
		msgs := conv.GetMessages()
		var newest time.Time
		if ts := conv.GetLastMsgTimestamp(); ts > 0 {
			newest = time.Unix(int64(ts), 0)
		} else if ts := conv.GetConversationTimestamp(); ts > 0 {
			newest = time.Unix(int64(ts), 0)
		}

		recordConvMeta := func(st *store.Store) {
			if conv.GetPnJID() != "" {
				_ = st.ObserveLink(ctx, jid, conv.GetPnJID())
			}
			if conv.GetLidJID() != "" {
				_ = st.ObserveLink(ctx, jid, conv.GetLidJID())
			}
			if conv.EndOfHistoryTransferType != nil {
				_ = st.RecordBoundary(ctx, jid, conv.GetEndOfHistoryTransferType() != waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY)
			}
		}
		upsertConvChat := func(st *store.Store) {
			_ = st.UpsertChat(ctx, store.Chat{
				JID:      jid,
				Name:     firstNonEmpty(conv.GetName(), conv.GetDisplayName()),
				IsGroup:  chatJID.Server == types.GroupServer,
				LastSeen: nonZeroUnixTime(newest),
			})
		}

		if len(msgs) == 0 {
			if err := c.st.Batch(ctx, func(st *store.Store) error {
				recordConvMeta(st)
				upsertConvChat(st)
				return nil
			}); err != nil {
				c.printf("history sync chat %s error: %v\n", jid, err)
			}
			continue
		}

		for start := 0; start < len(msgs); start += historyBatchSize {
			end := min(start+historyBatchSize, len(msgs))
			isFirst := start == 0
			isLast := end == len(msgs)
			if err := c.st.Batch(ctx, func(st *store.Store) error {
				if isFirst {
					recordConvMeta(st)
				}
				for _, hm := range msgs[start:end] {
					wm := hm.GetMessage()
					if wm.GetKey() == nil {
						continue
					}
					info := historyInfo(chatJID, wm, own)
					if wm.GetMessage() == nil {
						if c.recordHistoryStubWith(ctx, st, info, wm) == stored && info.Timestamp.After(newest) {
							newest = info.Timestamp
						}
						continue
					}
					msg, once := peel(wm.GetMessage())
					result := c.recordWith(ctx, st, info, msg, once)
					if result != ignored {
						c.notePushNameWith(ctx, st, info)
					}
					c.recordHistoryVotesWith(ctx, st, chatJID, wm, own)
					for _, r := range wm.GetReactions() {
						k := r.GetKey()
						if k == nil || info.ID == "" {
							continue
						}
						sender := keySender(chatJID, k.GetFromMe(), k.GetParticipant(), own)
						if sender == "" {
							continue
						}
						target := st.TargetChat(ctx, jid, info.ID)
						if !k.GetFromMe() && sender == jid {
							sender = target
						}
						if err := st.SetReaction(ctx, store.StoredReaction{
							Reaction: store.Reaction{Emoji: r.GetText(), SenderJID: sender, IsFromMe: k.GetFromMe()},
							ChatJID:  target, TargetID: info.ID, At: whenMS(r.GetSenderTimestampMS(), info.Timestamp),
						}); err != nil {
							c.printf("history sync reaction %s error: %v\n", info.ID, err)
						}
					}
					if result == stored && info.Timestamp.After(newest) {
						newest = info.Timestamp
					}
				}
				if isLast {
					upsertConvChat(st)
				}
				return nil
			}); err != nil {
				c.printf("history sync batch %s [%d:%d] error: %v\n", jid, start, end, err)
			}
		}
	}
}

// recordHistoryStubWith handles WebMessageInfo rows whose Message protobuf is
// absent and whose meaning is carried by MessageStubType.
func (c *Client) recordHistoryStubWith(ctx context.Context, st *store.Store, info types.MessageInfo, wm *waWeb.WebMessageInfo) outcome {
	chatJID := info.Chat.ToNonAD().String()
	if info.ID == "" || isNotAConversation(chatJID) {
		return ignored
	}
	switch wm.GetMessageStubType() {
	case waWeb.WebMessageInfo_REVOKE:
		at := info.Timestamp
		if rev := wm.GetRevokeMessageTimestamp(); rev > 0 {
			at = time.Unix(int64(rev), 0)
		}
		c.deleteMessageWith(ctx, st, chatJID, info.ID, at)
		if other, _ := st.LinkedChat(ctx, chatJID); other != "" {
			c.deleteMessageWith(ctx, st, other, info.ID, at)
		}
		return changed
	case waWeb.WebMessageInfo_CIPHERTEXT:
		if err := st.RecordGap(ctx, chatJID, info.ID); err != nil {
			c.printf("history sync record gap %s: %v\n", info.ID, err)
		}
		return ignored
	case waWeb.WebMessageInfo_VIEWED_ONCE:
		sender := ""
		if !info.Sender.IsEmpty() {
			sender = info.Sender.ToNonAD().String()
		}
		if err := st.UpsertMessage(ctx, store.StoredMessage{Message: store.Message{
			ID:        info.ID,
			ChatJID:   chatJID,
			SenderJID: sender,
			Content:   "[view-once message: it can only be opened on the phone]",
			Timestamp: info.Timestamp,
			IsFromMe:  info.IsFromMe,
			MsgType:   "view_once",
			ViewOnce:  true,
		}}); err != nil {
			c.printf("history sync view-once stub %s: %v\n", info.ID, err)
			return ignored
		}
		c.notePushNameWith(ctx, st, info)
		return stored
	default:
		return ignored
	}
}

// historyInfo works out who sent a message from history, the way whatsmeow's
// ParseWebMessage does, without its rewriting of edits, which record handles
// for live and history messages alike.
//
// In a group the sender is usually in the message's participant field rather
// than in its key. Reading only the key, as this used to, found no sender and
// fell back to the group itself, so a group's history read as if the group
// had written every message. A sender that cannot be found stays unknown.
func historyInfo(chat types.JID, wm *waWeb.WebMessageInfo, own types.JID) types.MessageInfo {
	info := types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			IsFromMe: wm.GetKey().GetFromMe(),
			IsGroup:  chat.Server == types.GroupServer,
		},
		ID:        wm.GetKey().GetID(),
		PushName:  wm.GetPushName(),
		Timestamp: time.Unix(int64(wm.GetMessageTimestamp()), 0),
	}

	var sender string
	switch {
	case info.IsFromMe:
		sender = wm.GetOriginalSelfAuthorUserJIDString()
		if sender == "" && !own.IsEmpty() {
			sender = own.String()
		}
	case chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer:
		sender = chat.String()
	case wm.GetParticipant() != "":
		sender = wm.GetParticipant()
	default:
		sender = wm.GetKey().GetParticipant()
	}
	if jid := normalizeJID(sender); !jid.IsEmpty() {
		info.Sender = jid
	}
	return info
}

// record writes one message into the store and says what it did.
//
// Edits, deletions and reactions arrive as messages of their own, each naming
// an earlier message. They are applied to that message instead of being
// stored, which is what made an edit show up as a blank message beside the
// old text and a deletion as a stray line while the deleted text stayed
// readable.
//
// once says the message came inside a view-once envelope.
func (c *Client) record(ctx context.Context, info types.MessageInfo, msg *waE2E.Message, once bool) outcome {
	return c.recordWith(ctx, c.st, info, msg, once)
}

func (c *Client) recordWith(ctx context.Context, st *store.Store, info types.MessageInfo, msg *waE2E.Message, once bool) outcome {
	chatJID := info.Chat.ToNonAD().String()
	if msg == nil || isNotAConversation(chatJID) {
		return ignored
	}
	_ = st.ResolveGap(ctx, chatJID, info.ID)
	sender := ""
	if !info.Sender.IsEmpty() {
		sender = info.Sender.ToNonAD().String()
	}

	if pm := msg.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			// Both addresses need tombstones even if the original is still in flight.
			id := pm.GetKey().GetID()
			c.deleteMessageWith(ctx, st, chatJID, id, info.Timestamp)
			if other, _ := st.LinkedChat(ctx, chatJID); other != "" {
				c.deleteMessageWith(ctx, st, other, id, info.Timestamp)
			}
			return changed
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			edited := unwrap(pm.GetEditedMessage())
			if edited == nil || pm.GetKey().GetID() == "" {
				return ignored
			}
			alt := ""
			if !info.SenderAlt.IsEmpty() {
				alt = info.SenderAlt.ToNonAD().String()
			}
			target := st.TargetChat(ctx, chatJID, pm.GetKey().GetID())
			if target != chatJID && sender == chatJID {
				alt = target
			}
			_ = st.ApplyEdit(ctx, store.Edit{
				ChatJID:      target,
				ID:           pm.GetKey().GetID(),
				SenderJID:    sender,
				AltSenderJID: alt,
				IsFromMe:     info.IsFromMe,
				Content:      ExtractText(edited),
				MsgType:      messageType(edited),
				Mentions:     mentionsOf(contextInfoOf(edited)),
				At:           whenMS(pm.GetTimestampMS(), info.Timestamp),
			})
			return changed
		}
		// Every other protocol message is WhatsApp's own bookkeeping:
		// disappearing-message timers, key exchanges, history sync notices.
		// Nobody wrote any of it, and stored it read as blank messages.
		return ignored
	}

	if r := msg.GetReactionMessage(); r != nil {
		return c.applyReaction(ctx, st, info, chatJID, sender, r.GetKey(), r)
	}
	if enc := msg.GetEncReactionMessage(); enc != nil {
		if c.decryptReaction == nil {
			return ignored
		}
		rx, err := c.decryptReaction(ctx, &events.Message{Info: info, Message: msg})
		if err != nil || rx == nil {
			return ignored
		}
		targetKey := rx.GetKey()
		if targetKey.GetID() == "" {
			targetKey = enc.GetTargetMessageKey()
		}
		return c.applyReaction(ctx, st, info, chatJID, sender, targetKey, rx)
	}

	if msg.GetPollUpdateMessage() != nil {
		return c.recordVoteWith(ctx, st, info, msg, chatJID, sender)
	}
	if add := msg.GetPollAddOptionMessage(); add != nil {
		if id := add.GetPollCreationMessageKey().GetID(); id != "" {
			_ = st.AddPollOption(ctx, st.TargetChat(ctx, chatJID, id), id, add.GetAddOption().GetOptionName())
			return changed
		}
		return ignored
	}
	// An answer to an event invitation shows on the invitation, not as a
	// message, and arrives encrypted with nothing readable in it.
	if msg.GetEncEventResponseMessage() != nil {
		return ignored
	}
	// Non-conversational control payloads that carry no user text.
	if msg.GetPinInChatMessage() != nil ||
		msg.GetKeepInChatMessage() != nil ||
		msg.GetMessageHistoryNotice() != nil ||
		msg.GetPlaceholderMessage() != nil ||
		msg.GetStickerSyncRmrMessage() != nil {
		return ignored
	}

	if isControl(msg) {
		return ignored
	}

	// Unwrap CommentMessage (community thread replies) while keeping the target
	// message key as a reply reference when no explicit quote is set.
	commentTargetID := ""
	if cm := msg.GetCommentMessage(); cm != nil && cm.GetMessage() != nil {
		commentTargetID = cm.GetTargetMessageKey().GetID()
		var cmOnce bool
		msg, cmOnce = peel(cm.GetMessage())
		once = once || cmOnce
	}

	ci := contextInfoOf(msg)
	quotedID := ci.GetStanzaID()
	if quotedID == "" {
		quotedID = commentTargetID
	}
	sm := store.StoredMessage{
		Message: store.Message{
			ID:        info.ID,
			ChatJID:   chatJID,
			SenderJID: sender,
			Content:   ExtractText(msg),
			Timestamp: info.Timestamp,
			IsFromMe:  info.IsFromMe,
			MsgType:   messageType(msg),
			QuotedID:  quotedID,
		},
		QuotedFallback: quotedFallbackText(ci),
		MentionJIDs:    mentionsOf(ci),
		PollOptions:    pollOptions(msg),
	}
	if viewOnceMedia(msg, once) {
		// Recorded as sent, without what would let it be opened again.
		sm.ViewOnce = true
		sm.Content = viewOnceText(msg)
	} else {
		fillMedia(&sm, msg)
	}
	if err := st.UpsertMessage(ctx, sm); err != nil {
		c.printf("upsert message %s in %s: %v\n", info.ID, chatJID, err)
		return ignored
	}
	return stored
}

func (c *Client) applyReaction(ctx context.Context, st *store.Store, info types.MessageInfo, chatJID, sender string, targetKey *waCommon.MessageKey, r *waE2E.ReactionMessage) outcome {
	if r == nil || targetKey.GetID() == "" {
		return ignored
	}
	target := st.TargetChat(ctx, chatJID, targetKey.GetID())
	if info.IsFromMe {
		// Match the account JID used by attached history reactions, even
		// when a live update comes from this account's LID.
		if own := c.ownJID(); !own.IsEmpty() {
			sender = own.String()
		}
	} else if sender == chatJID {
		sender = target
	}
	_ = st.SetReaction(ctx, store.StoredReaction{
		Reaction: store.Reaction{Emoji: r.GetText(), SenderJID: sender, IsFromMe: info.IsFromMe},
		ChatJID:  target,
		TargetID: targetKey.GetID(),
		At:       whenMS(r.GetSenderTimestampMS(), info.Timestamp),
	})
	return changed
}

func quotedFallbackText(ci *waE2E.ContextInfo) string {
	if ci == nil || ci.GetQuotedMessage() == nil {
		return ""
	}
	qm, qOnce := peel(ci.GetQuotedMessage())
	qText := ""
	if viewOnceMedia(qm, qOnce) {
		qText = viewOnceText(qm)
	} else {
		qText = ExtractText(qm)
	}
	return truncateRunes(qText, 250)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

func normalizeJID(raw string) types.JID {
	if raw == "" {
		return types.EmptyJID
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.IsEmpty() || jid.User == "" {
		return types.EmptyJID
	}
	jid = jid.ToNonAD()
	if jid.Server == types.LegacyUserServer {
		jid.Server = types.DefaultUserServer
	}
	return jid
}

func jidString(jid types.JID) string {
	if jid.IsEmpty() {
		return ""
	}
	return jid.String()
}

func nonZeroUnixTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Unix(0, 0)
	}
	return t
}

// recordVote applies a poll vote to its poll.
//
// A vote arrives encrypted with a key from the poll itself, which whatsmeow
// keeps for every message it sees, live or from history. A vote on a poll
// this device never saw cannot be read and is dropped. Either way a vote is
// never a message of its own.
func (c *Client) recordVote(ctx context.Context, info types.MessageInfo, msg *waE2E.Message, chatJID, sender string) outcome {
	return c.recordVoteWith(ctx, c.st, info, msg, chatJID, sender)
}

func (c *Client) recordVoteWith(ctx context.Context, st *store.Store, info types.MessageInfo, msg *waE2E.Message, chatJID, sender string) outcome {
	pu := msg.GetPollUpdateMessage()
	pollID := pu.GetPollCreationMessageKey().GetID()
	if pollID == "" || sender == "" || c.decryptVote == nil {
		return ignored
	}
	vote, err := c.decryptVote(ctx, &events.Message{Info: info, Message: msg})
	if err != nil {
		return ignored
	}
	target := st.TargetChat(ctx, chatJID, pollID)
	if info.IsFromMe {
		// Match the account JID used by history votes, even when a live update
		// comes from this account's LID.
		if own := c.ownJID(); !own.IsEmpty() {
			sender = own.String()
		}
	} else if sender == chatJID {
		sender = target
	}
	if err := st.SetPollVote(ctx, store.PollVote{
		ChatJID:  target,
		PollID:   pollID,
		VoterJID: sender,
		IsFromMe: info.IsFromMe,
		Options:  vote.GetSelectedOptions(),
		At:       whenMS(pu.GetSenderTimestampMS(), info.Timestamp),
	}); err != nil {
		c.printf("record poll vote %s: %v\n", pollID, err)
	}
	return changed
}

// recordHistoryVotes records the votes history sync delivers with a poll.
// They come already decrypted, attached to the poll rather than as messages.
func (c *Client) recordHistoryVotes(ctx context.Context, chat types.JID, wm *waWeb.WebMessageInfo, own types.JID) {
	c.recordHistoryVotesWith(ctx, c.st, chat, wm, own)
}

func (c *Client) recordHistoryVotesWith(ctx context.Context, st *store.Store, chat types.JID, wm *waWeb.WebMessageInfo, own types.JID) {
	pollID := wm.GetKey().GetID()
	chatJID := chat.String()
	for _, pu := range wm.GetPollUpdates() {
		k := pu.GetPollUpdateMessageKey()
		voter := keySender(chat, k.GetFromMe(), k.GetParticipant(), own)
		if voter == "" || pollID == "" {
			continue
		}
		target := st.TargetChat(ctx, chatJID, pollID)
		if !k.GetFromMe() && voter == chatJID {
			voter = target
		}
		ms := pu.GetSenderTimestampMS()
		if ms <= 0 {
			ms = pu.GetServerTimestampMS()
		}
		if err := st.SetPollVote(ctx, store.PollVote{
			ChatJID:  target,
			PollID:   pollID,
			VoterJID: voter,
			IsFromMe: k.GetFromMe(),
			Options:  pu.GetVote().GetSelectedOptions(),
			At:       whenMS(ms, time.Unix(int64(wm.GetMessageTimestamp()), 0)),
		}); err != nil {
			c.printf("history sync poll vote %s: %v\n", pollID, err)
		}
	}
}

// keySender works out who sent something from its message key: this account,
// the other person in a one to one chat, or the participant named in a group.
// It returns "" when that cannot be known.
func keySender(chat types.JID, fromMe bool, participant string, own types.JID) string {
	var jid types.JID
	switch {
	case fromMe:
		jid = own
	case chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer:
		jid = chat
	default:
		jid = normalizeJID(participant)
	}
	if jid.IsEmpty() || jid.User == "" {
		return ""
	}
	jid = jid.ToNonAD()
	if jid.Server == types.LegacyUserServer {
		jid.Server = types.DefaultUserServer
	}
	return jid.String()
}

// deleteMessage applies a deletion for everyone, including removing the
// attachment if it was downloaded.
func (c *Client) deleteMessage(ctx context.Context, chatJID, id string, at time.Time) {
	c.deleteMessageWith(ctx, c.st, chatJID, id, at)
}

func (c *Client) deleteMessageWith(ctx context.Context, st *store.Store, chatJID, id string, at time.Time) {
	if id == "" {
		return
	}
	path, err := st.MarkDeleted(ctx, chatJID, id, at)
	if err != nil || path == "" {
		return
	}
	// Only ever remove a file from this process's own media folder.
	media := filepath.Join(c.dataDir, "media") + string(filepath.Separator)
	if strings.HasPrefix(filepath.Clean(path), media) {
		_ = os.Remove(path)
	}
}

// notePushName records the name a sender chose for themselves.
func (c *Client) notePushName(ctx context.Context, info types.MessageInfo) {
	c.notePushNameWith(ctx, c.st, info)
}

func (c *Client) notePushNameWith(ctx context.Context, st *store.Store, info types.MessageInfo) {
	if info.IsFromMe || info.Sender.IsEmpty() || !usableName(info.PushName) {
		return
	}
	_ = st.UpsertContact(ctx, store.Contact{
		JID:      info.Sender.ToNonAD().String(),
		PushName: info.PushName,
	})
}

// usableName rejects push names that are an identifier rather than a name.
// Some history carries the sender's number or LID digits there, and a number
// stored as a name gets quoted as one.
func usableName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "@") {
		return false
	}
	return strings.Trim(s, "0123456789+-() .") != ""
}

// ownJID is the linked account, or empty before pairing.
func (c *Client) ownJID() types.JID {
	c.mu.RLock()
	initialized := c.initialized
	paired := c.paired
	own := c.own
	c.mu.RUnlock()
	if initialized {
		if !paired || own.IsEmpty() {
			return types.EmptyJID
		}
		return own.ToNonAD()
	}
	if c.wm == nil || c.wm.Store == nil || c.wm.Store.ID == nil {
		return types.EmptyJID
	}
	return c.wm.Store.ID.ToNonAD()
}

// whenMS prefers WhatsApp's millisecond time for an edit or reaction, which
// orders several of them within one second, and falls back to the message's.
func whenMS(ms int64, fallback time.Time) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms)
	}
	return fallback
}

// unwrap strips the envelopes WhatsApp puts around what a person sent:
// copies to the sender's other devices, disappearing messages, view-once,
// documents with a caption, edits, album items, bot replies and animated
// stickers. They nest in any order.
func unwrap(msg *waE2E.Message) *waE2E.Message {
	inner, _ := peel(msg)
	return inner
}

// peel is unwrap that also says whether a view-once envelope was taken off.
func peel(msg *waE2E.Message) (*waE2E.Message, bool) {
	once := false
	for range 8 {
		var inner *waE2E.Message
		switch {
		case msg.GetDeviceSentMessage().GetMessage() != nil:
			inner = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage().GetMessage() != nil:
			inner = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage().GetMessage() != nil:
			inner, once = msg.GetViewOnceMessage().GetMessage(), true
		case msg.GetViewOnceMessageV2().GetMessage() != nil:
			inner, once = msg.GetViewOnceMessageV2().GetMessage(), true
		case msg.GetViewOnceMessageV2Extension().GetMessage() != nil:
			inner, once = msg.GetViewOnceMessageV2Extension().GetMessage(), true
		case msg.GetBotInvokeMessage().GetMessage() != nil:
			inner = msg.GetBotInvokeMessage().GetMessage()
		case msg.GetBotForwardedMessage().GetMessage() != nil:
			inner = msg.GetBotForwardedMessage().GetMessage()
		case msg.GetGroupMentionedMessage().GetMessage() != nil:
			inner = msg.GetGroupMentionedMessage().GetMessage()
		case msg.GetSpoilerMessage().GetMessage() != nil:
			inner = msg.GetSpoilerMessage().GetMessage()
		case msg.GetAudioStickerMessage().GetMessage() != nil:
			inner = msg.GetAudioStickerMessage().GetMessage()
		case msg.GetLottieStickerMessage().GetMessage() != nil:
			inner = msg.GetLottieStickerMessage().GetMessage()
		case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			inner = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetEditedMessage().GetMessage() != nil:
			inner = msg.GetEditedMessage().GetMessage()
		case msg.GetAssociatedChildMessage().GetMessage() != nil:
			inner = msg.GetAssociatedChildMessage().GetMessage()
		case msg.GetLimitSharingMessage().GetMessage() != nil:
			inner = msg.GetLimitSharingMessage().GetMessage()
		case msg.GetQuestionMessage().GetMessage() != nil:
			inner = msg.GetQuestionMessage().GetMessage()
		case msg.GetQuestionReplyMessage().GetMessage() != nil:
			inner = msg.GetQuestionReplyMessage().GetMessage()
		}
		if inner == nil {
			return msg, once
		}
		msg = inner
	}
	return msg, once
}

// bookkeeping are fields WhatsApp attaches to messages for encryption and
// threading. A message carrying only these says nothing.
var bookkeeping = map[protoreflect.Name]bool{
	"messageContextInfo":                         true,
	"senderKeyDistributionMessage":               true,
	"fastRatchetKeySenderKeyDistributionMessage": true,
}

// isControl reports a message with nothing in it but bookkeeping.
func isControl(msg *waE2E.Message) bool {
	empty := true
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if bookkeeping[fd.Name()] {
			return true
		}
		empty = false
		return false
	})
	return empty
}

// contextInfoOf finds the reply and mention details on any kind of message.
// Every content type carries its own contextInfo field, so this looks for one
// on whichever content is set rather than listing them all.
func contextInfoOf(msg *waE2E.Message) *waE2E.ContextInfo {
	var found *waE2E.ContextInfo
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return true
		}
		inner := v.Message()
		f := inner.Descriptor().Fields().ByName("contextInfo")
		if f == nil || f.Kind() != protoreflect.MessageKind || !inner.Has(f) {
			return true
		}
		if ci, ok := inner.Get(f).Message().Interface().(*waE2E.ContextInfo); ok {
			found = ci
			return false
		}
		return true
	})
	return found
}
