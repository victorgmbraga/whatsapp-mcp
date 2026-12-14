package wa

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

const (
	maxDownloadBytes  int64 = 512 << 20
	downloadTimeout         = 5 * time.Minute
	maxMediaNameBytes       = 200
)

type mediaCall struct {
	done chan struct{}
	att  Attachment
	err  error
}

// mediaDownloadable adapts stored media metadata back into the shape whatsmeow
// needs to fetch and decrypt an attachment.
//
// WhatsApp never sends the file itself. It sends a URL, a media key and two
// hashes, and the bytes are fetched and decrypted separately. That is why
// attachments have to be resolved on demand rather than arriving with the
// message.
type mediaDownloadable struct {
	directPath string
	mediaKey   []byte
	fileSHA    []byte
	fileEncSHA []byte
	fileLength uint64
	mediaType  whatsmeow.MediaType
}

func (d *mediaDownloadable) GetMediaType() whatsmeow.MediaType { return d.mediaType }
func (d *mediaDownloadable) GetDirectPath() string             { return d.directPath }
func (d *mediaDownloadable) GetMediaKey() []byte               { return d.mediaKey }
func (d *mediaDownloadable) GetFileSHA256() []byte             { return d.fileSHA }
func (d *mediaDownloadable) GetFileEncSHA256() []byte          { return d.fileEncSHA }
func (d *mediaDownloadable) GetFileLength() uint64             { return d.fileLength }

// Attachment is a downloaded file and what is known about it.
type Attachment struct {
	// ChatJID is the exact chat address under which the message is stored.
	ChatJID string
	// Path is where it was written, inside the data directory. Only this
	// process can read it there, so it is never handed to the agent.
	Path string
	// Filename is the sender's name for it, empty for photos and voice notes.
	Filename string
	// MediaType is image, video, audio or document.
	MediaType string
}

func (c *Client) effectiveFileLimit() int64 {
	if c.mediaCacheMax > 0 && c.mediaCacheMax < maxDownloadBytes {
		return c.mediaCacheMax
	}
	return maxDownloadBytes
}

func (c *Client) downloadToFile(ctx context.Context, m *mediaDownloadable, f *os.File) error {
	if c.downloadFile != nil {
		return c.downloadFile(ctx, m, f)
	}
	return c.wm.DownloadToFile(ctx, m, f)
}

// DownloadMedia fetches and decrypts an attachment, caches it in the data
// directory and says where.
//
// The caller does not have to know the media type or hunt for a direct path.
// Everything needed was stored when the message arrived.
func (c *Client) DownloadMedia(ctx context.Context, chatJID, messageID string) (Attachment, error) {
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	m, err := c.st.GetMedia(ctx, chatJID, messageID)
	if err != nil {
		return Attachment{}, err
	}
	if m.MediaType == "" {
		return Attachment{}, fmt.Errorf("message %s has no attachment", messageID)
	}
	realChat := m.ChatJID
	if realChat == "" {
		realChat = chatJID
	}
	att := Attachment{ChatJID: realChat, Filename: m.Filename, MediaType: m.MediaType}
	if m.MediaPath != "" {
		if _, err := os.Stat(m.MediaPath); err == nil {
			now := time.Now()
			_ = os.Chtimes(m.MediaPath, now, now)
			att.Path = m.MediaPath // already downloaded
			return att, nil
		}
	}

	limit := c.effectiveFileLimit()
	if m.FileLength > uint64(limit) {
		return Attachment{}, fmt.Errorf("attachment exceeds the maximum download size")
	}

	key := realChat + "\x00" + messageID
	for {
		c.inflightMu.Lock()
		if c.inflightMedia == nil {
			c.inflightMedia = make(map[string]*mediaCall)
		}
		if existing, ok := c.inflightMedia[key]; ok {
			c.inflightMu.Unlock()
			select {
			case <-ctx.Done():
				return Attachment{}, ctx.Err()
			case <-existing.done:
				if existing.err != nil && errors.Is(existing.err, context.Canceled) && ctx.Err() == nil {
					continue
				}
				return existing.att, existing.err
			}
		}
		call := &mediaCall{done: make(chan struct{})}
		c.inflightMedia[key] = call
		c.inflightMu.Unlock()

		call.att, call.err = c.downloadAndCache(ctx, realChat, messageID, m, att, limit)
		c.inflightMu.Lock()
		delete(c.inflightMedia, key)
		c.inflightMu.Unlock()
		close(call.done)
		return call.att, call.err
	}
}

func (c *Client) downloadAndCache(ctx context.Context, chatJID, messageID string, m store.Media, att Attachment, limit int64) (Attachment, error) {
	var kind whatsmeow.MediaType
	switch m.MediaType {
	case "image":
		kind = whatsmeow.MediaImage
	case "video":
		kind = whatsmeow.MediaVideo
	case "audio":
		kind = whatsmeow.MediaAudio
	default:
		kind = whatsmeow.MediaDocument
	}

	// Stream to a private temporary file. Only publish a verified, complete
	// download, and never hold a large attachment in memory.
	dir := filepath.Join(c.dataDir, "media", sanitise(chatJID))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Attachment{}, fmt.Errorf("cannot create attachment cache")
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return Attachment{}, fmt.Errorf("cannot open attachment cache")
	}
	defer os.Remove(tmp.Name())

	dlCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	err = c.downloadToFile(dlCtx, &mediaDownloadable{
		directPath: directPath(m.MediaURL),
		mediaKey:   m.MediaKey,
		fileSHA:    m.FileSHA256,
		fileEncSHA: m.FileEncSHA,
		fileLength: m.FileLength,
		mediaType:  kind,
	}, tmp)
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		if err != nil {
			c.printf("download media %s failed: %v\n", messageID, err)
			return Attachment{}, classifyDownloadError(err)
		}
		c.printf("download media %s close failed: %v\n", messageID, closeErr)
		return Attachment{}, fmt.Errorf("could not download or verify attachment")
	}
	info, err := os.Stat(tmp.Name())
	if err != nil || info.Size() > limit {
		return Attachment{}, fmt.Errorf("attachment exceeds the maximum download size")
	}
	return c.publishAttachment(ctx, chatJID, messageID, tmp.Name(), att)
}

func classifyDownloadError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
		return fmt.Errorf("attachment expired on WhatsApp servers and can no longer be downloaded")
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403):
		return fmt.Errorf("WhatsApp denied access to this attachment (403)")
	case errors.Is(err, whatsmeow.ErrNotConnected):
		return fmt.Errorf("not connected to WhatsApp")
	default:
		return fmt.Errorf("could not download or verify attachment")
	}
}

// Concurrent downloads may race to finish. Reuse the winner and only clean
// up the current attempt if indexing fails.
func (c *Client) publishAttachment(ctx context.Context, chatJID, messageID, tmp string, att Attachment) (Attachment, error) {
	c.publishMedia.Lock()
	defer c.publishMedia.Unlock()
	m, err := c.st.GetMedia(ctx, chatJID, messageID)
	if err != nil {
		return Attachment{}, err
	}
	if att.ChatJID == "" {
		att.ChatJID = m.ChatJID
		if att.ChatJID == "" {
			att.ChatJID = chatJID
		}
	}
	realChat := att.ChatJID
	if m.MediaPath != "" {
		if _, err := os.Stat(m.MediaPath); err == nil {
			now := time.Now()
			_ = os.Chtimes(m.MediaPath, now, now)
			att.Path = m.MediaPath
			return att, nil
		}
	}
	var fileSize int64
	if info, err := os.Stat(tmp); err == nil {
		fileSize = info.Size()
	}
	att.Path = filepath.Join(filepath.Dir(tmp), mediaFileName(messageID, att.Filename, att.MediaType))
	if err := os.Rename(tmp, att.Path); err != nil {
		return Attachment{}, fmt.Errorf("cannot cache attachment")
	}
	if err := c.st.SetMediaPath(ctx, realChat, messageID, att.Path); err != nil {
		_ = os.Remove(att.Path)
		return Attachment{}, fmt.Errorf("attachment is no longer available")
	}
	if c.mediaCacheMax > 0 {
		c.evictMediaCache(ctx, att.Path, fileSize)
	}
	return att, nil
}

type cacheEntry struct {
	path    string
	size    int64
	modTime time.Time
}

// evictMediaCache enforces mediaCacheMax by removing the least-recently-used
// cached files (other than keepPath) and clearing their store paths. Caller must
// hold c.publishMedia.
func (c *Client) evictMediaCache(ctx context.Context, keepPath string, addedBytes int64) {
	if c.mediaCacheKnown {
		c.mediaCacheBytes += addedBytes
		if c.mediaCacheBytes <= c.mediaCacheMax {
			return
		}
	}
	mediaDir := filepath.Join(c.dataDir, "media")
	keepClean := filepath.Clean(keepPath)
	var total int64
	var entries []cacheEntry
	_ = filepath.WalkDir(mediaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".download-") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		if filepath.Clean(path) == keepClean {
			return nil
		}
		entries = append(entries, cacheEntry{
			path:    path,
			size:    info.Size(),
			modTime: info.ModTime(),
		})
		return nil
	})
	if total <= c.mediaCacheMax {
		c.mediaCacheBytes = total
		c.mediaCacheKnown = true
		return
	}
	slices.SortFunc(entries, func(a, b cacheEntry) int {
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, e := range entries {
		if total <= c.mediaCacheMax {
			break
		}
		if err := os.Remove(e.path); err == nil || os.IsNotExist(err) {
			total -= e.size
			_ = c.st.ClearMediaPath(clearCtx, e.path)
		}
	}
	c.mediaCacheBytes = total
	c.mediaCacheKnown = true
}

// cleanOrphanDownloads removes temporary .download-* files left behind by an
// interrupted download.
func cleanOrphanDownloads(dataDir string) error {
	mediaDir := filepath.Join(dataDir, "media")
	if _, err := os.Stat(mediaDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return filepath.WalkDir(mediaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() && d.Type().IsRegular() && strings.HasPrefix(d.Name(), ".download-") {
			if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
				return rmErr
			}
		}
		return nil
	})
}

// directPath gives whatsmeow the part of a media address it downloads from.
//
// Messages are now stored with WhatsApp's direct path, which passes through.
// Older rows hold the full URL, and for those the host is dropped but the
// query string kept: whatsmeow appends its own parameters to it with "&", so
// it expects the path exactly as WhatsApp issued it. This used to cut the
// query off too.
func directPath(stored string) string {
	if strings.HasPrefix(stored, "/") {
		return stored
	}
	u, err := url.Parse(stored)
	if err != nil || u.Path == "" {
		return stored
	}
	return u.RequestURI()
}

func extensionFor(mediaType string) string {
	switch mediaType {
	case "image":
		return ".jpg"
	case "video":
		return ".mp4"
	case "audio":
		return ".ogg"
	}
	return ".bin"
}

// mediaFileName names a downloaded attachment, bounded safely below Linux's
// 255-byte filename limit while preserving the message id and extension.
//
// The message id is always part of it. Two documents both called invoice.pdf
// in one chat used to land on the same path, so the second download overwrote
// the first and the first message then pointed at the wrong file. The
// original name is kept after the id, because it is what a person recognises.
func mediaFileName(messageID, filename, mediaType string) string {
	idPart := sanitise(messageID)
	if len(idPart) > 120 {
		sum := sha256.Sum256([]byte(messageID))
		idPart = truncateUTF8Bytes(idPart, 80) + "_" + hex.EncodeToString(sum[:8])
	}
	if filename == "" {
		return idPart + extensionFor(mediaType)
	}
	cleanName := sanitise(filename)
	full := idPart + "_" + cleanName
	if len(full) <= maxMediaNameBytes {
		return full
	}
	ext := filepath.Ext(cleanName)
	if len(ext) > 20 || ext == cleanName {
		ext = ""
	}
	stem := strings.TrimSuffix(cleanName, ext)
	budget := maxMediaNameBytes - len(idPart) - 1 - len(ext)
	if budget < 1 {
		return idPart + ext
	}
	return idPart + "_" + truncateUTF8Bytes(stem, budget) + ext
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// sanitise keeps a filename safe to join onto a path.
func sanitise(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if r == '/' || r == '\\' || r == os.PathSeparator {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.ReplaceAll(b.String(), "..", "_")
	out = strings.TrimSpace(out)
	if strings.HasPrefix(out, ".download-") {
		out = "_" + out
	}
	if out == "" || out == "." {
		return "file"
	}
	return out
}
