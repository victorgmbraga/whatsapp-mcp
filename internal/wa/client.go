// Package wa owns the WhatsApp connection: pairing, live events and history
// sync. Everything it learns is written through internal/store.
package wa

import (
	"context"
	"errors"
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
	historySyncDays    = 1825 // five years
	historySyncSizeMB  = 4096
	maxTranscribeBytes = 25 << 20
	sttQueueSize       = 64
)

var waVersionMu sync.Mutex

type voiceJob struct {
	chatJID string
	msgID   string
	audio   *waE2E.AudioMessage
	media   *mediaDownloadable
}

// Client is a linked WhatsApp Web device backed by a message store.
type Client struct {
	wm        *whatsmeow.Client
	container *sqlstore.Container
	st        *store.Store

	// out is where pairing instructions, the QR code and background errors
	// go. Stderr by default, which systemd sends to the journal.
	out   io.Writer
	outMu sync.Mutex

	// stt is optional. When nil, voice notes are stored but not transcribed.
	stt           transcribe.Transcriber
	sttQueue      chan voiceJob
	sttRetryBase  time.Duration
	sttInFlightMu sync.Mutex
	sttInFlight   map[string]bool

	// dataDir is where downloaded attachments are written.
	dataDir         string
	mediaCacheMax   int64
	mediaCacheKnown bool
	mediaCacheBytes int64
	publishMedia    sync.Mutex
	inflightMu      sync.Mutex
	inflightMedia   map[string]*mediaCall

	runCtx           context.Context
	runCancel        context.CancelFunc
	syncCtx          context.Context
	syncCancel       context.CancelFunc
	syncDrainTimeout time.Duration
	bgWG             sync.WaitGroup
	syncWG           sync.WaitGroup

	// Testable hooks wired to whatsmeow in New().
	decryptVote          func(context.Context, *events.Message) (*waE2E.PollVoteMessage, error)
	decryptReaction      func(context.Context, *events.Message) (*waE2E.ReactionMessage, error)
	downloadAudio        func(context.Context, *waE2E.AudioMessage) ([]byte, error)
	downloadPendingAudio func(context.Context, *mediaDownloadable) ([]byte, error)
	downloadFile         func(context.Context, *mediaDownloadable, *os.File) error
	fetchVersion         func(context.Context) (*waStore.WAVersionContainer, error)
	getJoinedGroups      func(context.Context) ([]*types.GroupInfo, error)
	forceReconnect       func()

	disconnectOnce sync.Once

	mu                sync.RWMutex
	initialized       bool
	paired            bool
	own               types.JID
	pushName          string
	connected         bool
	authenticated     chan struct{}
	closing           bool
	syncInFlight      int
	syncProgress      int
	offlineSyncing    bool
	keepAliveTimeouts int
	lastReconnect     time.Time
	sttLastError      string
	loggedOut         bool
	disconnectReason  string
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
	// MediaCacheMaxBytes limits total cached media size on disk. Zero disables
	// eviction; negative values are rejected by New.
	MediaCacheMaxBytes int64
}

var logLevels = map[string]int{
	"":      -1,
	"DEBUG": 0,
	"INFO":  1,
	"WARN":  2,
	"ERROR": 3,
}

type plainLogger struct {
	out io.Writer
	mu  *sync.Mutex
	mod string
	min int
}

func newPlainLogger(out io.Writer, mu *sync.Mutex, mod, minLevel string) *plainLogger {
	if out == nil {
		out = os.Stderr
	}
	if mu == nil {
		mu = &sync.Mutex{}
	}
	return &plainLogger{out: out, mu: mu, mod: mod, min: logLevels[strings.ToUpper(minLevel)]}
}

func (l *plainLogger) outputf(level, msg string, args ...any) {
	if l.out == nil || logLevels[level] < l.min {
		return
	}
	line := fmt.Sprintf("%s [%s %s] %s\n", time.Now().Format("15:04:05.000"), l.mod, level, fmt.Sprintf(msg, args...))
	l.mu.Lock()
	_, _ = io.WriteString(l.out, line)
	l.mu.Unlock()
}

func (l *plainLogger) Errorf(msg string, args ...any) { l.outputf("ERROR", msg, args...) }
func (l *plainLogger) Warnf(msg string, args ...any)  { l.outputf("WARN", msg, args...) }
func (l *plainLogger) Infof(msg string, args ...any)  { l.outputf("INFO", msg, args...) }
func (l *plainLogger) Debugf(msg string, args ...any) { l.outputf("DEBUG", msg, args...) }
func (l *plainLogger) Sub(mod string) waLog.Logger {
	return &plainLogger{out: l.out, mu: l.mu, mod: l.mod + "/" + mod, min: l.min}
}

// New opens the session database and builds a client. It does not connect.
func New(ctx context.Context, opts Options) (*Client, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if opts.MediaCacheMaxBytes < 0 {
		return nil, fmt.Errorf("media cache max bytes must not be negative")
	}
	out := opts.Out
	if out == nil {
		out = os.Stderr
	}

	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	c := &Client{
		authenticated: make(chan struct{}, 1),
		st:            opts.Store,
		out:           out,
		stt:           opts.Transcriber,
		dataDir:       opts.DataDir,
		mediaCacheMax: opts.MediaCacheMaxBytes,
		initialized:   true,
	}
	if err := cleanOrphanDownloads(opts.DataDir); err != nil {
		c.printf("clean orphan downloads: %v\n", err)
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
	logger := newPlainLogger(out, &c.outMu, "whatsapp", level)

	// The session database holds the linked device's Signal keys. It is
	// credentials, so it lives 0700 alongside the message store.
	sessionPath := filepath.Join(opts.DataDir, "session.db")
	// Session keys can arrive concurrently during pairing. Apply the busy
	// timeout on every SQLite connection, not only the first one in the pool.
	const pragmas = "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=foreign_keys(1)"
	container, err := sqlstore.New(ctx, "sqlite", "file:"+sessionPath+pragmas, logger)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = container.Close()
		return nil, fmt.Errorf("load device: %w", err)
	}

	c.container = container
	c.wm = whatsmeow.NewClient(device, logger)
	c.runCtx, c.runCancel = context.WithCancel(context.Background())
	c.syncCtx, c.syncCancel = context.WithCancel(context.Background())
	if device.ID != nil {
		c.paired = true
		c.own = *device.ID
		c.pushName = device.PushName
		if !device.LID.IsEmpty() {
			_ = c.st.ObserveLink(ctx, device.ID.ToNonAD().String(), device.LID.ToNonAD().String())
		}
	}
	c.decryptVote = c.wm.DecryptPollVote
	c.decryptReaction = c.wm.DecryptReaction
	c.downloadAudio = func(ctx context.Context, m *waE2E.AudioMessage) ([]byte, error) {
		return c.wm.Download(ctx, m)
	}
	c.downloadPendingAudio = func(ctx context.Context, m *mediaDownloadable) ([]byte, error) {
		return c.wm.Download(ctx, m)
	}
	c.downloadFile = func(ctx context.Context, m *mediaDownloadable, f *os.File) error {
		return c.wm.DownloadToFile(ctx, m, f)
	}
	c.fetchVersion = func(ctx context.Context) (*waStore.WAVersionContainer, error) {
		return whatsmeow.GetLatestVersion(ctx, nil)
	}
	c.getJoinedGroups = c.wm.GetJoinedGroups
	c.forceReconnect = func() {
		if c.wm == nil {
			return
		}
		c.wm.Disconnect()
		if err := c.wm.Connect(); err != nil {
			c.printf("WhatsApp keepalive reconnect failed: %v\n", err)
		}
	}
	c.startTranscriptionWorkers()
	c.wm.AddEventHandler(c.handleEvent)
	return c, nil
}

func (c *Client) startTranscriptionWorkers() {
	if c.stt == nil {
		return
	}
	if c.runCtx == nil {
		c.runCtx, c.runCancel = context.WithCancel(context.Background())
	}
	workers := 2
	if strings.HasPrefix(c.stt.Name(), "local/") {
		workers = 1
	}
	c.sttQueue = make(chan voiceJob, sttQueueSize)
	for range workers {
		c.bgWG.Add(1)
		go c.sttWorker()
	}
}

func (c *Client) sttWorker() {
	defer c.bgWG.Done()
	for {
		select {
		case <-c.runCtx.Done():
			return
		default:
		}
		select {
		case <-c.runCtx.Done():
			return
		case job := <-c.sttQueue:
			if c.runCtx.Err() != nil {
				c.unmarkSTTInFlight(job.chatJID, job.msgID)
				return
			}
			c.transcribeJob(c.runCtx, job)
		}
	}
}

func (c *Client) syncContext() context.Context {
	if c.syncCtx != nil {
		return c.syncCtx
	}
	return context.Background()
}

func (c *Client) printf(format string, args ...any) {
	if c.out == nil {
		return
	}
	c.outMu.Lock()
	_, _ = fmt.Fprintf(c.out, format, args...)
	c.outMu.Unlock()
}

func (c *Client) backgroundContext() context.Context {
	if c.runCtx != nil {
		return c.runCtx
	}
	return context.Background()
}

func (c *Client) tryBeginSync() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return false
	}
	c.syncWG.Add(1)
	return true
}

func (c *Client) tryBeginBG() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return false
	}
	c.bgWG.Add(1)
	return true
}

func (c *Client) refreshWAVersion(ctx context.Context) {
	vctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var (
		latest *waStore.WAVersionContainer
		err    error
	)
	if c.fetchVersion != nil {
		latest, err = c.fetchVersion(vctx)
	} else {
		latest, err = whatsmeow.GetLatestVersion(vctx, nil)
	}
	if err != nil || latest == nil {
		return
	}
	waVersionMu.Lock()
	if waStore.GetWAVersion().LessThan(*latest) {
		waStore.SetWAVersion(*latest)
	}
	waVersionMu.Unlock()
}

// Connect starts the connection and handles QR acceptance on first pairing.
// The login command also waits for authentication before exiting.
func (c *Client) Connect(ctx context.Context) error {
	// A stale Web revision can cause a 405 before WhatsApp issues a QR.
	// Use the public revision when available, with a bounded fallback to
	// the one bundled with whatsmeow. This process owns just one client.
	c.refreshWAVersion(ctx)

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
			c.printf("\nScan this with WhatsApp on your phone.\n")
			c.printf("Settings, then Linked Devices, then Link a Device.\n")
			c.printf("\nQR-CODE: %s\n\n", evt.Code)
			c.outMu.Lock()
			err := writeQR(c.out, evt.Code)
			c.outMu.Unlock()
			if err != nil {
				c.printf("Could not draw the QR code (%v). Paste the QR-CODE line above into any QR generator.\n", err)
			}
		case "success":
			// Pairing is not finished when the code is accepted. WhatsApp
			// completes the handshake over the live connection immediately
			// afterwards, and the session it wrote is only durable once that
			// lands. Returning here killed the process mid-handshake, so the
			// phone dropped the device and the local row went stale.
			c.printf("\nCode accepted. Finishing the handshake, this takes a few seconds.\n")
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

// Disconnect closes the connection, waits for in-flight syncs and background
// workers, and closes the session database.
func (c *Client) Disconnect() {
	if c == nil {
		return
	}
	c.disconnectOnce.Do(func() {
		if c.wm != nil {
			c.wm.Disconnect()
		}
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()

		syncDone := make(chan struct{})
		go func() {
			c.syncWG.Wait()
			close(syncDone)
		}()
		drain := c.syncDrainTimeout
		if drain <= 0 {
			drain = 15 * time.Second
		}
		timer := time.NewTimer(drain)
		select {
		case <-syncDone:
			timer.Stop()
		case <-timer.C:
			if c.syncCancel != nil {
				c.syncCancel()
			}
			abortTimer := time.NewTimer(2 * time.Second)
			select {
			case <-syncDone:
				abortTimer.Stop()
			case <-abortTimer.C:
			}
		}
		if c.syncCancel != nil {
			c.syncCancel()
		}

		if c.runCancel != nil {
			c.runCancel()
		}
		c.bgWG.Wait()
		if c.container != nil {
			_ = c.container.Close()
		}
	})
}

// Status reports connection health, for the session health tool.
type Status struct {
	Paired           bool   `json:"paired"`
	Connected        bool   `json:"connected"`
	Syncing          bool   `json:"syncing"`
	SyncProgress     int    `json:"sync_progress,omitempty"`
	LoggedOut        bool   `json:"logged_out,omitempty"`
	DisconnectReason string `json:"disconnect_reason,omitempty"`
	JID              string `json:"jid,omitempty"`
	PushName         string `json:"push_name,omitempty"`
	// Transcription names the active provider, or is empty when off.
	Transcription string `json:"transcription,omitempty"`
	// TranscriptionError records the most recent transcription failure, cleared
	// on the next successful transcript.
	TranscriptionError string `json:"transcription_error,omitempty"`
}

// Status returns the current state of the link.
func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()

	s := Status{
		Connected:          c.connected,
		Syncing:            c.syncInFlight > 0 || c.offlineSyncing,
		SyncProgress:       c.syncProgress,
		LoggedOut:          c.loggedOut,
		DisconnectReason:   c.disconnectReason,
		TranscriptionError: c.sttLastError,
	}
	if c.stt != nil {
		s.Transcription = c.stt.Name()
	}
	if c.initialized {
		if c.paired && !c.own.IsEmpty() {
			s.Paired = true
			s.JID = c.own.String()
			s.PushName = c.pushName
		}
		return s
	}
	if c.wm != nil && c.wm.Store != nil && c.wm.Store.ID != nil {
		s.Paired = true
		s.JID = c.wm.Store.ID.String()
		s.PushName = c.wm.Store.PushName
	}
	return s
}

// handleEvent is the single entry point for everything WhatsApp sends us.
func (c *Client) handleEvent(evt any) {
	// Events arrive on whatsmeow's own goroutines with no context, so give
	// each handler a bounded one rather than using context.Background.
	ctx, cancel := context.WithTimeout(c.backgroundContext(), 30*time.Second)
	defer cancel()

	switch v := evt.(type) {
	case *events.Connected:
		c.setConnected(true)
		if c.wm != nil && c.wm.Store != nil && c.wm.Store.ID != nil && !c.wm.Store.LID.IsEmpty() {
			_ = c.st.ObserveLink(ctx, c.wm.Store.ID.ToNonAD().String(), c.wm.Store.LID.ToNonAD().String())
		}
		// The address book and group list are only readable once connected,
		// and give chats their names. Also resume any pending voice note
		// transcriptions that survived a restart.
		if c.tryBeginBG() {
			bgCtx := c.backgroundContext()
			go func() {
				defer c.bgWG.Done()
				sctx, scancel := context.WithTimeout(bgCtx, 2*time.Minute)
				defer scancel()
				if c.wm != nil && c.wm.Store != nil && c.wm.Store.Contacts != nil {
					if n, err := c.SyncContacts(sctx); err == nil && n > 0 {
						c.printf("Synced %d contacts.\n", n)
					}
					if n, err := c.SyncGroups(sctx); err == nil && n > 0 {
						c.printf("Synced %d groups.\n", n)
					}
				}
				c.enqueuePendingTranscriptions(sctx)
			}()
		}
	case *events.Disconnected:
		c.setConnected(false)
	case *events.OfflineSyncPreview:
		if v.Messages > 0 || v.Notifications > 0 || v.Receipts > 0 {
			c.setOfflineSyncing(true)
		}
	case *events.OfflineSyncCompleted:
		c.setOfflineSyncing(false)
	case *events.KeepAliveTimeout:
		c.onKeepAliveTimeout(v)
	case *events.KeepAliveRestored:
		c.onKeepAliveRestored()
	case *events.LoggedOut:
		reason := v.Reason.String()
		c.setLoggedOut(reason)
		c.printf("Logged out of WhatsApp (%s). Run whatsapp-mcp login to link again.\n", reason)
	case *events.StreamReplaced:
		c.setTerminalDisconnect("stream_replaced")
		c.printf("WhatsApp connection replaced by another session with the same keys.\n")
	case *events.TemporaryBan:
		reason := fmt.Sprintf("temporary_ban (code %d, expire %s)", v.Code, v.Expire)
		c.setTerminalDisconnect(reason)
		c.printf("WhatsApp temporary ban: code %d (%s), expires in %s.\n", v.Code, v.Code.String(), v.Expire)
	case *events.ClientOutdated:
		c.setTerminalDisconnect("client_outdated")
		c.printf("WhatsApp rejected connection: client outdated. Refreshing Web version.\n")
		if c.tryBeginBG() {
			bgCtx := c.backgroundContext()
			go func() {
				defer c.bgWG.Done()
				c.refreshWAVersion(bgCtx)
			}()
		}
	case *events.ConnectFailure:
		reason := fmt.Sprintf("connect_failure (%s)", v.PermanentDisconnectDescription())
		c.setTerminalDisconnect(reason)
		c.printf("WhatsApp connection failed permanently: %s\n", reason)
	case *events.ManualLoginReconnect:
		c.setTerminalDisconnect("manual_login_reconnect")
		c.printf("WhatsApp requires a manual reconnect/re-login.\n")
	case *events.Message:
		c.onMessage(ctx, v)
	case *events.UndecryptableMessage:
		c.onUnavailable(ctx, v)
	case *events.HistorySync:
		// One batch can hold thousands of messages, and the 30 second budget
		// above would cut it off partway and silently lose the rest. History
		// is sent once, so a lost batch does not come back.
		hctx, hcancel := context.WithTimeout(c.syncContext(), 10*time.Minute)
		defer hcancel()
		c.onHistorySync(hctx, v)
	case *events.DeleteForMe:
		if !v.ChatJID.IsEmpty() && v.MessageID != "" {
			chatJID := v.ChatJID.ToNonAD().String()
			if !isNotAConversation(chatJID) {
				at := nonZeroUnixTime(v.Timestamp)
				c.deleteMessage(ctx, chatJID, v.MessageID, at)
				if other, _ := c.st.LinkedChat(ctx, chatJID); other != "" {
					c.deleteMessage(ctx, other, v.MessageID, at)
				}
			}
		}
	case *events.PushName:
		if !v.JID.IsEmpty() && usableName(v.NewPushName) {
			_ = c.st.UpsertContact(ctx, store.Contact{
				JID:      v.JID.ToNonAD().String(),
				PushName: v.NewPushName,
			})
		}
	case *events.Contact:
		if !v.JID.IsEmpty() {
			jid := v.JID.ToNonAD().String()
			if name := firstNonEmpty(v.Action.GetFullName(), v.Action.GetFirstName()); name != "" {
				_ = c.st.UpsertContact(ctx, store.Contact{
					JID:      jid,
					FullName: name,
				})
			}
			if pn := v.Action.GetPnJID(); pn != "" {
				_ = c.st.ObserveLink(ctx, jid, pn)
			}
			if lid := v.Action.GetLidJID(); lid != "" {
				_ = c.st.ObserveLink(ctx, jid, lid)
			}
			if pn, lid := v.Action.GetPnJID(), v.Action.GetLidJID(); pn != "" && lid != "" {
				_ = c.st.ObserveLink(ctx, pn, lid)
			}
		}
	case *events.GroupInfo:
		if !v.JID.IsEmpty() && v.Name != nil && v.Name.Name != "" {
			_ = c.st.UpsertChat(ctx, store.Chat{
				JID:      v.JID.ToNonAD().String(),
				Name:     v.Name.Name,
				IsGroup:  true,
				LastSeen: nonZeroUnixTime(v.Timestamp),
			})
		}
		if v.Sender != nil && v.SenderPN != nil && !v.Sender.IsEmpty() && !v.SenderPN.IsEmpty() {
			_ = c.st.ObserveLink(ctx, v.SenderPN.ToNonAD().String(), v.Sender.ToNonAD().String())
		}
	case *events.JoinedGroup:
		if !v.JID.IsEmpty() {
			_ = c.st.UpsertChat(ctx, store.Chat{
				JID:      v.JID.ToNonAD().String(),
				Name:     v.Name,
				IsGroup:  true,
				LastSeen: time.Unix(0, 0),
			})
		}
		if v.Sender != nil && v.SenderPN != nil && !v.Sender.IsEmpty() && !v.SenderPN.IsEmpty() {
			_ = c.st.ObserveLink(ctx, v.SenderPN.ToNonAD().String(), v.Sender.ToNonAD().String())
		}
	case *events.BusinessName:
		if !v.JID.IsEmpty() && usableName(v.NewBusinessName) {
			_ = c.st.UpsertContact(ctx, store.Contact{
				JID:          v.JID.ToNonAD().String(),
				BusinessName: v.NewBusinessName,
			})
		}
	default:
		if pd, ok := evt.(events.PermanentDisconnect); ok {
			reason := pd.PermanentDisconnectDescription()
			if reason == "" {
				reason = fmt.Sprintf("%T", evt)
			}
			c.setTerminalDisconnect(reason)
			c.printf("WhatsApp permanent disconnect: %s\n", reason)
		}
	}
}

func (c *Client) setConnected(v bool) {
	c.mu.Lock()
	c.connected = v
	if v {
		c.loggedOut = false
		c.disconnectReason = ""
		c.keepAliveTimeouts = 0
		if c.wm != nil && c.wm.Store != nil {
			if id := c.wm.Store.ID; id != nil {
				c.paired = true
				c.own = *id
			}
			c.pushName = c.wm.Store.PushName
		}
		select {
		case c.authenticated <- struct{}{}:
		default:
		}
	} else {
		c.offlineSyncing = false
	}
	c.mu.Unlock()
}

func (c *Client) setOfflineSyncing(v bool) {
	c.mu.Lock()
	c.offlineSyncing = v
	c.mu.Unlock()
}

func (c *Client) onKeepAliveTimeout(v *events.KeepAliveTimeout) {
	c.mu.Lock()
	c.keepAliveTimeouts++
	count := max(v.ErrorCount, c.keepAliveTimeouts)
	shouldReconnect := count >= 3 && !c.closing && c.forceReconnect != nil && time.Since(c.lastReconnect) >= time.Minute
	if shouldReconnect {
		c.lastReconnect = time.Now()
	}
	c.mu.Unlock()

	c.printf("WhatsApp keepalive timeout #%d (last success %s).\n", count, v.LastSuccess.UTC().Format(time.RFC3339))
	if shouldReconnect && c.tryBeginBG() {
		go func() {
			defer c.bgWG.Done()
			c.printf("WhatsApp keepalive stalled; forcing reconnect.\n")
			c.forceReconnect()
		}()
	}
}

func (c *Client) onKeepAliveRestored() {
	c.mu.Lock()
	prev := c.keepAliveTimeouts
	c.keepAliveTimeouts = 0
	c.mu.Unlock()
	if prev > 0 {
		c.printf("WhatsApp keepalive restored.\n")
	}
}

func (c *Client) setLoggedOut(reason string) {
	c.mu.Lock()
	c.connected = false
	c.offlineSyncing = false
	c.paired = false
	c.own = types.EmptyJID
	c.pushName = ""
	c.loggedOut = true
	c.disconnectReason = reason
	c.mu.Unlock()
}

func (c *Client) setTerminalDisconnect(reason string) {
	c.mu.Lock()
	c.connected = false
	c.offlineSyncing = false
	c.disconnectReason = reason
	c.mu.Unlock()
}

func (c *Client) setSyncing(active bool, progress int) {
	c.mu.Lock()
	if active {
		c.syncInFlight++
		if progress > c.syncProgress {
			c.syncProgress = progress
		}
	} else if c.syncInFlight > 0 {
		c.syncInFlight--
		if c.syncInFlight == 0 {
			c.syncProgress = 0
		}
	}
	c.mu.Unlock()
}

func (c *Client) setSTTError(msg string) {
	c.mu.Lock()
	c.sttLastError = msg
	c.mu.Unlock()
}

// ExtractText pulls readable text out of any message shape.
//
// WhatsApp carries text in a different field for every message kind, and a
// caption counts as text. Missing one of these is how history ends up full of
// blank rows.
func ExtractText(msg *waE2E.Message) string {
	msg = unwrap(msg)
	if msg == nil {
		return ""
	}
	if cm := msg.GetCommentMessage(); cm != nil && cm.GetMessage() != nil {
		return ExtractText(cm.GetMessage())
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
	case msg.GetPtvMessage().GetCaption() != "":
		return msg.GetPtvMessage().GetCaption()
	case msg.GetDocumentMessage().GetCaption() != "":
		return msg.GetDocumentMessage().GetCaption()
	case msg.GetDocumentMessage().GetFileName() != "":
		return msg.GetDocumentMessage().GetFileName()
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
		return locationText(msg.GetLocationMessage())
	case msg.GetLiveLocationMessage() != nil:
		return liveLocationText(msg.GetLiveLocationMessage())
	case msg.GetContactMessage() != nil:
		return contactText(msg.GetContactMessage())
	case msg.GetContactsArrayMessage() != nil:
		return contactsArrayText(msg.GetContactsArrayMessage())
	case msg.GetPollUpdateMessage() != nil:
		return "[poll vote]"
	case msg.GetGroupInviteMessage() != nil:
		return groupInviteText(msg.GetGroupInviteMessage())
	case msg.GetProductMessage() != nil:
		return productText(msg.GetProductMessage())
	case msg.GetOrderMessage() != nil:
		return orderText(msg.GetOrderMessage())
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
	case msg.GetVideoMessage() != nil, msg.GetPtvMessage() != nil:
		return "video"
	case msg.GetAudioMessage() != nil:
		return "audio"
	case msg.GetDocumentMessage() != nil:
		return "document"
	case msg.GetStickerMessage() != nil:
		return "sticker"
	case msg.GetLocationMessage() != nil, msg.GetLiveLocationMessage() != nil:
		return "location"
	case msg.GetContactMessage() != nil, msg.GetContactsArrayMessage() != nil:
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

type mediaFields interface {
	GetDirectPath() string
	GetURL() string
	GetMediaKey() []byte
	GetFileSHA256() []byte
	GetFileEncSHA256() []byte
	GetFileLength() uint64
}

func setMedia(sm *store.StoredMessage, kind string, m mediaFields) {
	sm.MediaType = kind
	sm.MediaURL = firstNonEmpty(m.GetDirectPath(), m.GetURL())
	sm.MediaKey = m.GetMediaKey()
	sm.FileSHA256 = m.GetFileSHA256()
	sm.FileEncSHA = m.GetFileEncSHA256()
	sm.FileLength = m.GetFileLength()
}

// fillMedia records what is needed to fetch an attachment later, without
// downloading it now.
//
// whatsmeow fetches by the direct path, query string included: it appends its
// own parameters with "&". The full URL is kept only when there is no path.
func fillMedia(sm *store.StoredMessage, msg *waE2E.Message) {
	switch {
	case msg.GetImageMessage() != nil:
		setMedia(sm, "image", msg.GetImageMessage())
	case msg.GetVideoMessage() != nil:
		setMedia(sm, "video", msg.GetVideoMessage())
	case msg.GetPtvMessage() != nil:
		setMedia(sm, "video", msg.GetPtvMessage())
	case msg.GetAudioMessage() != nil:
		setMedia(sm, "audio", msg.GetAudioMessage())
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		setMedia(sm, "document", m)
		sm.Filename = m.GetFileName()
	}
}

func (c *Client) markSTTInFlight(chatJID, msgID string) bool {
	key := chatJID + "\x00" + msgID
	c.sttInFlightMu.Lock()
	defer c.sttInFlightMu.Unlock()
	if c.sttInFlight == nil {
		c.sttInFlight = make(map[string]bool)
	}
	if c.sttInFlight[key] {
		return false
	}
	c.sttInFlight[key] = true
	return true
}

func (c *Client) unmarkSTTInFlight(chatJID, msgID string) {
	key := chatJID + "\x00" + msgID
	c.sttInFlightMu.Lock()
	delete(c.sttInFlight, key)
	c.sttInFlightMu.Unlock()
}

func (c *Client) enqueueVoiceNote(info types.MessageInfo, audio *waE2E.AudioMessage) {
	if c.sttQueue == nil || audio == nil {
		return
	}
	if c.runCtx != nil && c.runCtx.Err() != nil {
		return
	}
	chatJID := info.Chat.ToNonAD().String()
	if !c.markSTTInFlight(chatJID, info.ID) {
		return
	}
	select {
	case c.sttQueue <- voiceJob{chatJID: chatJID, msgID: info.ID, audio: audio}:
	default:
		c.unmarkSTTInFlight(chatJID, info.ID)
		c.printf("transcription: queue full, skipping voice note %s\n", info.ID)
	}
}

func (c *Client) enqueuePendingTranscriptions(ctx context.Context) {
	if c.stt == nil || c.sttQueue == nil || c.st == nil {
		return
	}
	pending, err := c.st.PendingTranscriptions(ctx, sttQueueSize)
	if err != nil {
		c.printf("transcription: load pending: %v\n", err)
		return
	}
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		if p.MediaURL == "" {
			_ = c.st.ClearTranscriptionPending(ctx, p.ChatJID, p.MessageID)
			continue
		}
		if !c.markSTTInFlight(p.ChatJID, p.MessageID) {
			continue
		}
		job := voiceJob{
			chatJID: p.ChatJID,
			msgID:   p.MessageID,
			media: &mediaDownloadable{
				directPath: directPath(p.MediaURL),
				mediaKey:   p.MediaKey,
				fileSHA:    p.FileSHA256,
				fileEncSHA: p.FileEncSHA,
				fileLength: p.FileLength,
				mediaType:  whatsmeow.MediaAudio,
			},
		}
		select {
		case c.sttQueue <- job:
		default:
			c.unmarkSTTInFlight(p.ChatJID, p.MessageID)
			return
		}
	}
}

func (c *Client) downloadVoiceBytes(ctx context.Context, audio *waE2E.AudioMessage) ([]byte, error) {
	if c.downloadAudio != nil {
		return c.downloadAudio(ctx, audio)
	}
	if c.wm == nil {
		return nil, fmt.Errorf("whatsmeow client unavailable")
	}
	return c.wm.Download(ctx, audio)
}

func (c *Client) downloadPendingVoiceBytes(ctx context.Context, m *mediaDownloadable) ([]byte, error) {
	if c.downloadPendingAudio != nil {
		return c.downloadPendingAudio(ctx, m)
	}
	if c.wm == nil {
		return nil, fmt.Errorf("whatsmeow client unavailable")
	}
	return c.wm.Download(ctx, m)
}

// transcribeVoiceNote downloads a voice note, decrypts it and stores the text.
//
// This runs on background worker goroutines because transcription takes far
// longer than an event handler should block for, and a slow provider must never
// stall the WhatsApp connection.
//
// Failure is deliberately quiet. A voice note that cannot be transcribed is
// still stored and still readable; only the search text is missing, and an
// error here must not lose the message.
func (c *Client) transcribeVoiceNote(ctx context.Context, info types.MessageInfo, audio *waE2E.AudioMessage) {
	if c.stt == nil || audio == nil {
		return
	}
	c.transcribeJob(ctx, voiceJob{
		chatJID: info.Chat.ToNonAD().String(),
		msgID:   info.ID,
		audio:   audio,
	})
}

func (c *Client) transcribeJob(ctx context.Context, job voiceJob) {
	defer c.unmarkSTTInFlight(job.chatJID, job.msgID)
	if c.stt == nil || (job.audio == nil && job.media == nil) {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	clearPending := func() {
		if c.st == nil {
			return
		}
		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer scancel()
		_ = c.st.ClearTranscriptionPending(sctx, job.chatJID, job.msgID)
	}

	retryBase := c.sttRetryBase
	if retryBase <= 0 {
		retryBase = 2 * time.Second
	}

	var data []byte
	var err error
	for attempt := range 2 {
		if job.audio != nil {
			data, err = c.downloadVoiceBytes(tctx, job.audio)
		} else {
			data, err = c.downloadPendingVoiceBytes(tctx, job.media)
		}
		if err == nil {
			break
		}
		if tctx.Err() != nil ||
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) ||
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
			attempt == 1 {
			break
		}
		timer := time.NewTimer(retryBase)
		select {
		case <-tctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	if err != nil {
		c.printf("transcription: could not fetch voice note %s: %v\n", job.msgID, err)
		if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) ||
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) {
			clearPending()
		}
		return
	}
	if len(data) == 0 {
		clearPending()
		return
	}
	if len(data) > maxTranscribeBytes {
		c.printf("transcription: voice note %s exceeds %d bytes, skipping\n", job.msgID, maxTranscribeBytes)
		clearPending()
		return
	}

	var text string
	for attempt := range 3 {
		// WhatsApp voice notes are Ogg Opus. Groq takes that as is, and local
		// whisper decodes it with ffmpeg.
		text, err = c.stt.Transcribe(tctx, data, "voice-note.ogg")
		if err == nil {
			break
		}
		delay, retryable := transcribe.IsRetryable(err)
		if !retryable || attempt == 2 {
			c.printf("transcription failed for %s: %v\n", job.msgID, err)
			if tctx.Err() == nil {
				c.setSTTError(err.Error())
				if !retryable {
					clearPending()
				}
			}
			return
		}
		wait := retryBase << attempt
		if delay > wait {
			wait = delay
		}
		timer := time.NewTimer(wait)
		select {
		case <-tctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	c.setSTTError("")
	text = strings.TrimSpace(text)
	if text == "" {
		clearPending()
		return
	}

	// Writing the transcript fires the FTS trigger, so it becomes searchable
	// with no further work. Use WithoutCancel so an already-completed
	// transcription still persists while Disconnect waits for workers to drain.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer scancel()
	if err := c.st.SetTranscript(sctx, job.chatJID, job.msgID, text); err != nil {
		c.printf("transcription: save transcript %s: %v\n", job.msgID, err)
	}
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
	if c.wm == nil || c.wm.Store == nil || c.wm.Store.Contacts == nil {
		return 0, nil
	}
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

// SyncGroups copies WhatsApp's joined group names into the store.
func (c *Client) SyncGroups(ctx context.Context) (int, error) {
	var (
		groups []*types.GroupInfo
		err    error
	)
	switch {
	case c.getJoinedGroups != nil:
		groups, err = c.getJoinedGroups(ctx)
	case c.wm != nil:
		groups, err = c.wm.GetJoinedGroups(ctx)
	default:
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read joined groups: %w", err)
	}
	n := 0
	for _, g := range groups {
		if g == nil || g.JID.IsEmpty() {
			continue
		}
		jid := g.JID.ToNonAD().String()
		if isNotAConversation(jid) {
			continue
		}
		if err := c.st.UpsertChat(ctx, store.Chat{
			JID:      jid,
			Name:     g.Name,
			IsGroup:  true,
			LastSeen: time.Unix(0, 0),
		}); err != nil {
			continue
		}
		n++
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
