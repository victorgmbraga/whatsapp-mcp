package wa

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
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
	// changed: an edit, a deletion or a reaction, applied to an earlier message.
	changed
)

// onMessage persists a live incoming or outgoing message.
func (c *Client) onMessage(ctx context.Context, evt *events.Message) {
	msg := unwrap(evt.Message)
	result := c.record(ctx, evt.Info, msg)
	if result == ignored {
		return
	}
	c.notePushName(ctx, evt.Info)
	if result != stored {
		return
	}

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
	if !evt.Info.IsFromMe && !evt.Info.IsGroup {
		name = evt.Info.PushName
	}
	_ = c.st.UpsertChat(ctx, store.Chat{
		JID:      evt.Info.Chat.ToNonAD().String(),
		Name:     name,
		IsGroup:  evt.Info.IsGroup,
		LastSeen: evt.Info.Timestamp,
	})

	if c.stt != nil && msg.GetAudioMessage() != nil {
		go c.transcribeVoiceNote(evt.Info, msg.GetAudioMessage())
	}
}

// onHistorySync persists a batch of backfilled conversations.
//
// The store deliberately does not enforce the chat reference, so a message
// that arrives before its chat is kept rather than dropped.
func (c *Client) onHistorySync(ctx context.Context, evt *events.HistorySync) {
	c.setSyncing(true)
	defer c.setSyncing(false)

	own := c.ownJID()
	for _, conv := range evt.Data.GetConversations() {
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		chatJID = chatJID.ToNonAD()
		if isNotAConversation(chatJID.String()) {
			continue
		}

		var newest time.Time
		for _, hm := range conv.GetMessages() {
			wm := hm.GetMessage()
			if wm.GetKey() == nil {
				continue
			}
			info := historyInfo(chatJID, wm, own)
			result := c.record(ctx, info, unwrap(wm.GetMessage()))
			if result != ignored {
				c.notePushName(ctx, info)
			}
			if result == stored && info.Timestamp.After(newest) {
				newest = info.Timestamp
			}
		}

		_ = c.st.UpsertChat(ctx, store.Chat{
			JID:      chatJID.String(),
			Name:     conv.GetName(),
			IsGroup:  chatJID.Server == types.GroupServer,
			LastSeen: newest,
		})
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
	if jid, err := types.ParseJID(sender); err == nil && sender != "" {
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
func (c *Client) record(ctx context.Context, info types.MessageInfo, msg *waE2E.Message) outcome {
	chatJID := info.Chat.ToNonAD().String()
	if msg == nil || isNotAConversation(chatJID) {
		return ignored
	}
	sender := ""
	if !info.Sender.IsEmpty() {
		sender = info.Sender.ToNonAD().String()
	}

	if pm := msg.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			c.deleteMessage(ctx, chatJID, pm.GetKey().GetID(), info.Timestamp)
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
			_ = c.st.ApplyEdit(ctx, store.Edit{
				ChatJID:      chatJID,
				ID:           pm.GetKey().GetID(),
				SenderJID:    sender,
				AltSenderJID: alt,
				IsFromMe:     info.IsFromMe,
				Content:      ExtractText(edited),
				MsgType:      messageType(edited),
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
		if r.GetKey().GetID() == "" {
			return ignored
		}
		_ = c.st.SetReaction(ctx, store.StoredReaction{
			Reaction: store.Reaction{Emoji: r.GetText(), SenderJID: sender, IsFromMe: info.IsFromMe},
			ChatJID:  chatJID,
			TargetID: r.GetKey().GetID(),
			At:       whenMS(r.GetSenderTimestampMS(), info.Timestamp),
		})
		return changed
	}

	if isControl(msg) {
		return ignored
	}

	sm := store.StoredMessage{Message: store.Message{
		ID:        info.ID,
		ChatJID:   chatJID,
		SenderJID: sender,
		Content:   ExtractText(msg),
		Timestamp: info.Timestamp,
		IsFromMe:  info.IsFromMe,
		MsgType:   messageType(msg),
		QuotedID:  contextInfoOf(msg).GetStanzaID(),
	}}
	fillMedia(&sm, msg)
	if err := c.st.UpsertMessage(ctx, sm); err != nil {
		return ignored
	}
	return stored
}

// deleteMessage applies a deletion for everyone, including removing the
// attachment if it was downloaded.
func (c *Client) deleteMessage(ctx context.Context, chatJID, id string, at time.Time) {
	if id == "" {
		return
	}
	path, err := c.st.MarkDeleted(ctx, chatJID, id, at)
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
	if info.IsFromMe || info.Sender.IsEmpty() || !usableName(info.PushName) {
		return
	}
	_ = c.st.UpsertContact(ctx, store.Contact{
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
	if c.wm == nil || c.wm.Store.ID == nil {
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
// documents with a caption, edits and album items. They nest in any order.
func unwrap(msg *waE2E.Message) *waE2E.Message {
	for range 8 {
		var inner *waE2E.Message
		switch {
		case msg.GetDeviceSentMessage().GetMessage() != nil:
			inner = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage().GetMessage() != nil:
			inner = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage().GetMessage() != nil:
			inner = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2().GetMessage() != nil:
			inner = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetViewOnceMessageV2Extension().GetMessage() != nil:
			inner = msg.GetViewOnceMessageV2Extension().GetMessage()
		case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			inner = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetEditedMessage().GetMessage() != nil:
			inner = msg.GetEditedMessage().GetMessage()
		case msg.GetAssociatedChildMessage().GetMessage() != nil:
			inner = msg.GetAssociatedChildMessage().GetMessage()
		}
		if inner == nil {
			return msg
		}
		msg = inner
	}
	return msg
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
