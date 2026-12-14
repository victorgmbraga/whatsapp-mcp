package wa

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
)

const (
	maxDownloadBytes int64 = 512 << 20
	downloadTimeout        = 5 * time.Minute
)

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
	m, err := c.st.GetMedia(ctx, chatJID, messageID)
	if err != nil {
		return Attachment{}, err
	}
	if m.MediaType == "" {
		return Attachment{}, fmt.Errorf("message %s has no attachment", messageID)
	}
	att := Attachment{Filename: m.Filename, MediaType: m.MediaType}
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
		return Attachment{}, fmt.Errorf("could not download or verify attachment")
	}
	info, err := os.Stat(tmp.Name())
	if err != nil || info.Size() > limit {
		return Attachment{}, fmt.Errorf("attachment exceeds the maximum download size")
	}
	return c.publishAttachment(ctx, chatJID, messageID, tmp.Name(), att)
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
	if m.MediaPath != "" {
		if _, err := os.Stat(m.MediaPath); err == nil {
			now := time.Now()
			_ = os.Chtimes(m.MediaPath, now, now)
			att.Path = m.MediaPath
			return att, nil
		}
	}
	att.Path = filepath.Join(filepath.Dir(tmp), mediaFileName(messageID, att.Filename, att.MediaType))
	if err := os.Rename(tmp, att.Path); err != nil {
		return Attachment{}, fmt.Errorf("cannot cache attachment")
	}
	if err := c.st.SetMediaPath(ctx, chatJID, messageID, att.Path); err != nil {
		_ = os.Remove(att.Path)
		return Attachment{}, fmt.Errorf("attachment is no longer available")
	}
	if c.mediaCacheMax > 0 {
		c.evictMediaCache(ctx, att.Path)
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
func (c *Client) evictMediaCache(ctx context.Context, keepPath string) {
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
		return
	}
	slices.SortFunc(entries, func(a, b cacheEntry) int {
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})
	for _, e := range entries {
		if total <= c.mediaCacheMax {
			break
		}
		if err := os.Remove(e.path); err == nil || os.IsNotExist(err) {
			total -= e.size
			_ = c.st.ClearMediaPath(ctx, e.path)
		}
	}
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

// mediaFileName names a downloaded attachment.
//
// The message id is always part of it. Two documents both called invoice.pdf
// in one chat used to land on the same path, so the second download overwrote
// the first and the first message then pointed at the wrong file. The
// original name is kept after the id, because it is what a person recognises.
func mediaFileName(messageID, filename, mediaType string) string {
	if filename == "" {
		return sanitise(messageID + extensionFor(mediaType))
	}
	return sanitise(messageID + "_" + filename)
}

// sanitise keeps a filename safe to join onto a path.
func sanitise(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "..", "_")
	s = strings.ReplaceAll(s, string(os.PathSeparator), "_")
	if s == "" {
		return "file"
	}
	return s
}
