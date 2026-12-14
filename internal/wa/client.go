// Package wa owns the WhatsApp connection: pairing, live events and history
// sync. Everything it learns is written through internal/store.
package wa

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/transcribe"
)

// How much backlog to ask WhatsApp for during pairing. The defaults deliver
// about one message per chat, which builds a list but cannot be searched.
const (
	historySyncDays   = 1825 // five years
	historySyncSizeMB = 4096
)

// Client is a linked WhatsApp Web device backed by a message store.
type Client struct {
	wm *whatsmeow.Client
	st *store.Store

	// out is where pairing instructions, the QR code and background errors
	// go. Stderr by default, which systemd sends to the journal.
	out io.Writer

	// stt is optional. When nil, voice notes are stored but not transcribed.
	stt transcribe.Transcriber

	// dataDir is where downloaded attachments are written.
	dataDir      string
	publishMedia sync.Mutex

	// decryptVote reads a poll vote. whatsmeow's, swapped in tests.
	decryptVote func(context.Context, *events.Message) (*waE2E.PollVoteMessage, error)

	mu            sync.RWMutex
	connected     bool
	authenticated chan struct{}
	syncing       bool
}

// Options configures a client.
type Options struct {
	// DataDir holds the session database and downloaded media.
	DataDir string
	// Store is the message store to write history into.
	Store *store.Store
	// Out receives pairing output. Defaults to os.Stderr.
	Out io.Writer
	// Debug turns on whatsmeow's protocol logging, to Out.
	Debug bool
	// Transcriber turns voice notes into searchable text. Optional.
	Transcriber transcribe.Transcriber
	// DeviceName is what shows under Linked Devices on the phone. Defaults to
	// "WhatsApp MCP". WhatsApp shows "Other device" when a client sends
	// nothing, which is what happens by default.
	DeviceName string
}

// New opens the session database and builds a client. It does not connect.
func New(ctx context.Context, opts Options) (*Client, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	out := opts.Out
	if out == nil {
		out = os.Stderr
	}

	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	// Identify ourselves before the client is built. WhatsApp reads these
	// during pairing and shows them under Linked Devices forever after, so
	// changing them later has no effect on an existing link.
	//
	// The icon is not ours to choose. WhatsApp picks it from PlatformType,
	// which is a fixed enum, so DESKTOP gets a monitor rather than the blank
	// mark that UNKNOWN produces.
	name := opts.DeviceName
	if name == "" {
		name = "WhatsApp MCP"
	}
	waStore.DeviceProps.Os = &name
	waStore.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()

	// Ask for a deep history sync rather than the shallow default.
	//
	// WhatsApp decides how much backlog to push, and with the defaults it
	// sends roughly one message per chat: enough to build a chat list, far too
	// little to search. Raising these turns hundreds of one-line stubs into
	// real conversations.
	//
	// These are only read during pairing, so an existing link keeps whatever
	// it negotiated. Re-pair to apply a change.
	if hs := waStore.DeviceProps.HistorySyncConfig; hs != nil {
		hs.FullSyncDaysLimit = proto.Uint32(historySyncDays)
		hs.FullSyncSizeMbLimit = proto.Uint32(historySyncSizeMB)
		hs.RecentSyncDaysLimit = proto.Uint32(historySyncDays)
		hs.StorageQuotaMb = proto.Uint32(historySyncSizeMB)
	}

	level := "ERROR"
	if opts.Debug {
		level = "DEBUG"
	}
	logger := waLog.Stdout("whatsapp", level, true)

	// The session database holds the linked device's Signal keys. It is
	// credentials, so it lives 0700 alongside the message store.
	sessionPath := filepath.Join(opts.DataDir, "session.db")
	// Session keys can arrive concurrently during pairing. Apply the busy
	// timeout on every SQLite connection, not only the first one in the pool.
	const pragmas = "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	container, err := sqlstore.New(ctx, "sqlite", "file:"+sessionPath+pragmas, logger)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("load device: %w", err)
	}

	c := &Client{
		wm:            whatsmeow.NewClient(device, logger),
		authenticated: make(chan struct{}, 1),
		st:            opts.Store,
		out:           out,
		stt:           opts.Transcriber,
		dataDir:       opts.DataDir,
	}
	c.decryptVote = c.wm.DecryptPollVote
	c.wm.AddEventHandler(c.handleEvent)
	return c, nil
}

// Connect starts the connection and handles QR acceptance on first pairing.
// The login command also waits for authentication before exiting.
func (c *Client) Connect(ctx context.Context) error {
	// A stale Web revision can cause a 405 before WhatsApp issues a QR.
	// Use the public revision when available, with a bounded fallback to
	// the one bundled with whatsmeow. This process owns just one client.
	versionCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	latest, err := whatsmeow.GetLatestVersion(versionCtx, nil)
	cancel()
	if err == nil && waStore.GetWAVersion().LessThan(*latest) {
		waStore.SetWAVersion(*latest)
	}

	if c.wm.Store.ID != nil {
		// Already paired. Reconnect using the stored session.
		if err := c.wm.Connect(); err != nil {
			return fmt.Errorf("reconnect: %w", err)
		}
		return nil
	}

	qrChan, err := c.wm.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("qr channel: %w", err)
	}
	if err := c.wm.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	return c.waitForPairing(ctx, qrChan)
}

func (c *Client) waitForPairing(ctx context.Context, qrChan <-chan whatsmeow.QRChannelItem) error {
	for evt := range qrChan {
		switch evt.Event {
		case "code":
			// The raw code is printed on its own line as well as drawn, so it
			// can be pasted into any QR generator if the terminal mangles it.
			fmt.Fprintln(c.out, "\nScan this with WhatsApp on your phone.")
			fmt.Fprintln(c.out, "Settings, then Linked Devices, then Link a Device.")
			fmt.Fprintf(c.out, "\nQR-CODE: %s\n\n", evt.Code)
			if err := writeQR(c.out, evt.Code); err != nil {
				fmt.Fprintf(c.out, "Could not draw the QR code (%v). Paste the QR-CODE line above into any QR generator.\n", err)
			}
		case "success":
			// Pairing is not finished when the code is accepted. WhatsApp
			// completes the handshake over the live connection immediately
			// afterwards, and the session it wrote is only durable once that
			// lands. Returning here killed the process mid-handshake, so the
			// phone dropped the device and the local row went stale.
			fmt.Fprintln(c.out, "\nCode accepted. Finishing the handshake, this takes a few seconds.")
			return nil
		case "err-client-outdated", "err-unexpected-state":
			return fmt.Errorf("pairing failed: %s", evt.Event)
		case "timeout":
			return fmt.Errorf("pairing timed out, run the command again")
		default:
			if evt.Error != nil {
				return fmt.Errorf("pairing failed: %w", evt.Error)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("pairing ended before the device was linked")
}

// WaitForAuthentication waits for the post-login Connected event. The
// session store already has an ID while the handshake is still underway.
func (c *Client) WaitForAuthentication(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("WhatsApp authentication did not complete: %w", ctx.Err())
		case <-c.authenticated:
			c.mu.RLock()
			ready := c.connected
			c.mu.RUnlock()
			if ready {
				return nil
			}
		}
	}
}

// Disconnect closes the connection.
func (c *Client) Disconnect() { c.wm.Disconnect() }

// Status reports connection health, for the session health tool.
type Status struct {
	Paired    bool   `json:"paired"`
	Connected bool   `json:"connected"`
	Syncing   bool   `json:"syncing"`
	JID       string `json:"jid,omitempty"`
	PushName  string `json:"push_name,omitempty"`
	// Transcription names the active provider, or is empty when off.
	Transcription string `json:"transcription,omitempty"`
}

// Status returns the current state of the link.
func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()

	s := Status{Connected: c.connected, Syncing: c.syncing}
	if c.stt != nil {
		s.Transcription = c.stt.Name()
	}
	if id := c.wm.Store.ID; id != nil {
		s.Paired = true
		s.JID = id.String()
		s.PushName = c.wm.Store.PushName
	}
	return s
}

// handleEvent is the single entry point for everything WhatsApp sends us.
func (c *Client) handleEvent(evt any) {
	// Events arrive on whatsmeow's own goroutines with no context, so give
	// each handler a bounded one rather than using context.Background.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch v := evt.(type) {
	case *events.Connected:
		c.setConnected(true)
		// The address book is only readable once connected, and it is what
		// gives one to one chats their names.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if n, err := c.SyncContacts(ctx); err == nil && n > 0 {
				fmt.Fprintf(c.out, "Synced %d contacts.\n", n)
			}
		}()
	case *events.Disconnected:
		c.setConnected(false)
	case *events.LoggedOut:
		c.setConnected(false)
		fmt.Fprintln(c.out, "Logged out of WhatsApp. Pair again to reconnect.")
	case *events.Message:
		c.onMessage(ctx, v)
	case *events.UndecryptableMessage:
		c.onUnavailable(ctx, v)
	case *events.HistorySync:
		// One batch can hold thousands of messages, and the 30 second budget
		// above would cut it off partway and silently lose the rest. History
		// is sent once, so a lost batch does not come back.
		hctx, hcancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer hcancel()
		c.onHistorySync(hctx, v)
	case *events.PushName:
		_ = c.st.UpsertContact(ctx, store.Contact{
			JID:      v.JID.ToNonAD().String(),
			PushName: v.NewPushName,
		})
	case *events.Contact:
		_ = c.st.UpsertContact(ctx, store.Contact{
			JID:      v.JID.ToNonAD().String(),
			FullName: v.Action.GetFullName(),
		})
	}
}

func (c *Client) setConnected(v bool) {
	c.mu.Lock()
	c.connected = v
	if v {
		select {
		case c.authenticated <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
}

func (c *Client) setSyncing(v bool) {
	c.mu.Lock()
	c.syncing = v
	c.mu.Unlock()
}

// ExtractText pulls readable text out of any message shape.
//
// WhatsApp carries text in a different field for every message kind, and a
// caption counts as text. Missing one of these is how history ends up full of
// blank rows.
func ExtractText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	switch {
	case msg.GetConversation() != "":
		return msg.GetConversation()
	case msg.GetExtendedTextMessage().GetText() != "":
		return msg.GetExtendedTextMessage().GetText()
	case msg.GetImageMessage().GetCaption() != "":
		return msg.GetImageMessage().GetCaption()
	case msg.GetVideoMessage().GetCaption() != "":
		return msg.GetVideoMessage().GetCaption()
	case msg.GetDocumentMessage().GetCaption() != "":
		return msg.GetDocumentMessage().GetCaption()
	case msg.GetDocumentMessage().GetFileName() != "":
		return msg.GetDocumentMessage().GetFileName()
	}

	// Wrapped payloads. An edited or view-once message hides the real body a
	// level down.
	if e := msg.GetEditedMessage(); e != nil {
		return ExtractText(e.GetMessage())
	}
	if v := msg.GetViewOnceMessage(); v != nil {
		return ExtractText(v.GetMessage())
	}
	if v := msg.GetViewOnceMessageV2(); v != nil {
		return ExtractText(v.GetMessage())
	}
	if d := msg.GetDeviceSentMessage(); d != nil {
		return ExtractText(d.GetMessage())
	}
	if e := msg.GetEphemeralMessage(); e != nil {
		return ExtractText(e.GetMessage())
	}

	if p := pollOf(msg); p != nil {
		return pollText(p)
	}
	if r := pollResultOf(msg); r != nil {
		return pollResultText(r)
	}
	if e := msg.GetEventMessage(); e != nil {
		return eventText(e)
	}
	if t := interactiveText(msg); t != "" {
		return t
	}

	// A media message with no caption has no text at all, and storing it as an
	// empty string makes it invisible to a reader: the model sees a message
	// that appears to say nothing rather than a photo that carried no words.
	// A short placeholder says what arrived without inventing content.
	switch {
	case msg.GetImageMessage() != nil:
		return "[image]"
	case msg.GetVideoMessage() != nil:
		return "[video]"
	case msg.GetAudioMessage() != nil:
		if msg.GetAudioMessage().GetPTT() {
			return "[voice note]"
		}
		return "[audio]"
	case msg.GetStickerMessage() != nil:
		return "[sticker]"
	case msg.GetDocumentMessage() != nil:
		return "[document]"
	case msg.GetLocationMessage() != nil:
		return "[location]"
	case msg.GetLiveLocationMessage() != nil:
		return "[live location]"
	case msg.GetContactMessage() != nil:
		return "[contact card]"
	case msg.GetContactsArrayMessage() != nil:
		return "[contact cards]"
	case msg.GetPollUpdateMessage() != nil:
		return "[poll vote]"
	case msg.GetGroupInviteMessage() != nil:
		return "[group invite]"
	case msg.GetProductMessage() != nil:
		return "[product]"
	case msg.GetOrderMessage() != nil:
		return "[order]"
	case msg.GetListMessage() != nil, msg.GetButtonsMessage() != nil:
		return "[buttons message]"
	case msg.GetTemplateMessage() != nil:
		return "[template message]"
	case msg.GetInteractiveMessage() != nil:
		return "[interactive message]"
	case msg.GetPtvMessage() != nil:
		return "[video note]"
	}

	// Nothing recognized. Storing an empty string here is silent data loss:
	// the reader sees a message that appears to say nothing, with no way to
	// tell that something was dropped. Naming the payload is honest about it
	// and makes the gap findable rather than invisible.
	if name := payloadName(msg); name != "" {
		return "[" + name + "]"
	}
	return "[unsupported message]"
}

// payloadName reports which field of the protobuf actually carried something,
// so an unhandled type says what it was instead of nothing.
func payloadName(msg *waE2E.Message) string {
	r := msg.ProtoReflect()
	var found string
	r.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if bookkeeping[fd.Name()] || fd.Name() == "deviceSentMessage" {
			return true
		}
		found = string(fd.Name())
		return false
	})
	return found
}

func messageType(msg *waE2E.Message) string {
	switch {
	case msg.GetImageMessage() != nil:
		return "image"
	case msg.GetVideoMessage() != nil:
		return "video"
	case msg.GetAudioMessage() != nil:
		return "audio"
	case msg.GetDocumentMessage() != nil:
		return "document"
	case msg.GetStickerMessage() != nil:
		return "sticker"
	case msg.GetLocationMessage() != nil:
		return "location"
	case msg.GetContactMessage() != nil:
		return "contact"
	case pollOf(msg) != nil:
		return "poll"
	case pollResultOf(msg) != nil:
		return "poll_results"
	case msg.GetEventMessage() != nil:
		return "event"
	}
	return "text"
}

// fillMedia records what is needed to fetch an attachment later, without
// downloading it now.
//
// whatsmeow fetches by the direct path, query string included: it appends its
// own parameters with "&". The full URL is kept only when there is no path.
func fillMedia(sm *store.StoredMessage, msg *waE2E.Message) {
	switch {
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		sm.MediaType, sm.MediaURL, sm.MediaKey = "image", firstNonEmpty(m.GetDirectPath(), m.GetURL()), m.GetMediaKey()
		sm.FileSHA256, sm.FileEncSHA, sm.FileLength = m.GetFileSHA256(), m.GetFileEncSHA256(), m.GetFileLength()
	case msg.GetVideoMessage() != nil:
		m := msg.GetVideoMessage()
		sm.MediaType, sm.MediaURL, sm.MediaKey = "video", firstNonEmpty(m.GetDirectPath(), m.GetURL()), m.GetMediaKey()
		sm.FileSHA256, sm.FileEncSHA, sm.FileLength = m.GetFileSHA256(), m.GetFileEncSHA256(), m.GetFileLength()
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		sm.MediaType, sm.MediaURL, sm.MediaKey = "audio", firstNonEmpty(m.GetDirectPath(), m.GetURL()), m.GetMediaKey()
		sm.FileSHA256, sm.FileEncSHA, sm.FileLength = m.GetFileSHA256(), m.GetFileEncSHA256(), m.GetFileLength()
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		sm.MediaType, sm.MediaURL, sm.MediaKey = "document", firstNonEmpty(m.GetDirectPath(), m.GetURL()), m.GetMediaKey()
		sm.FileSHA256, sm.FileEncSHA, sm.FileLength = m.GetFileSHA256(), m.GetFileEncSHA256(), m.GetFileLength()
		sm.Filename = m.GetFileName()
	}
}

// transcribeVoiceNote downloads a voice note, decrypts it and stores the text.
//
// This runs on its own goroutine because transcription of a long note takes
// far longer than an event handler should block for, and a slow provider must
// never stall the WhatsApp connection.
//
// Failure is deliberately quiet. A voice note that cannot be transcribed is
// still stored and still readable; only the search text is missing, and an
// error here must not lose the message.
func (c *Client) transcribeVoiceNote(info types.MessageInfo, audio *waE2E.AudioMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	data, err := c.wm.Download(ctx, audio)
	if err != nil {
		fmt.Fprintf(c.out, "transcription: could not fetch voice note %s: %v\n", info.ID, err)
		return
	}

	// WhatsApp voice notes are Ogg Opus. Groq takes that as is, and local
	// whisper decodes it with ffmpeg.
	text, err := c.stt.Transcribe(ctx, data, "voice-note.ogg")
	if err != nil {
		fmt.Fprintf(c.out, "transcription failed for %s: %v\n", info.ID, err)
		return
	}
	if strings.TrimSpace(text) == "" {
		return
	}

	// Writing the transcript fires the FTS trigger, so it becomes searchable
	// with no further work.
	_ = c.st.UpsertMessage(ctx, store.StoredMessage{
		Message: store.Message{
			ID:        info.ID,
			ChatJID:   info.Chat.ToNonAD().String(),
			Timestamp: info.Timestamp,
		},
		Transcript: text,
	})
}

// SyncContacts copies WhatsApp's own contact list into the store.
//
// This is the fix for chats showing no name. History sync delivers messages
// and chat ids, but for a one to one chat it sends no name, because the name
// is not a property of the conversation. It lives in the address book, which
// whatsmeow keeps in its own store and which nothing here was reading.
//
// Without this, a freshly paired account shows hundreds of unnamed chats even
// though the names were sitting on disk the whole time.
func (c *Client) SyncContacts(ctx context.Context) (int, error) {
	all, err := c.wm.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return 0, fmt.Errorf("read contact store: %w", err)
	}

	n := 0
	for jid, info := range all {
		if !info.Found {
			continue
		}
		contact := store.Contact{
			PushName:     info.PushName,
			BusinessName: info.BusinessName,
			FullName:     firstNonEmpty(info.FullName, info.FirstName),
		}

		contact.JID = jid.ToNonAD().String()
		if err := c.st.UpsertContact(ctx, contact); err != nil {
			continue
		}
		n++

		// Deliberately NOT duplicating this row under a LID.
		//
		// An earlier version did, using GetLIDForPN, and it wrote the wrong
		// person's name against a LID: two contacts resolved to the same
		// identifier and one overwrote the other, so a real conversation was
		// labeled with somebody else's name. Mislabelling who you are talking
		// to is worse than showing no name at all.
		//
		// LID chats get their name from history sync, which carries the
		// correct one, and from push names captured on arrival.
	}
	return n, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// isNotAConversation filters out the pseudo chats WhatsApp delivers alongside
// real ones.
//
// status@broadcast is the status feed. Stored as a chat, every status anyone
// posts reads like a message they sent you, which is misleading rather than
// merely untidy.
func isNotAConversation(jid string) bool {
	switch jid {
	case "status@broadcast", "", "0@s.whatsapp.net":
		return true
	}
	return strings.HasSuffix(jid, "@newsletter")
}
