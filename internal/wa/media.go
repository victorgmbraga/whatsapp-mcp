package wa

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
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

func (d *mediaDownloadable) GetDirectPath() string    { return d.directPath }
func (d *mediaDownloadable) GetMediaKey() []byte      { return d.mediaKey }
func (d *mediaDownloadable) GetFileSHA256() []byte    { return d.fileSHA }
func (d *mediaDownloadable) GetFileEncSHA256() []byte { return d.fileEncSHA }
func (d *mediaDownloadable) GetFileLength() uint64    { return d.fileLength }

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
			att.Path = m.MediaPath // already downloaded
			return att, nil
		}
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

	data, err := c.wm.Download(ctx, &mediaDownloadable{
		directPath: directPath(m.MediaURL),
		mediaKey:   m.MediaKey,
		fileSHA:    m.FileSHA256,
		fileEncSHA: m.FileEncSHA,
		fileLength: m.FileLength,
		mediaType:  kind,
	})
	if err != nil {
		return Attachment{}, fmt.Errorf("download failed: %w", err)
	}

	dir := filepath.Join(c.dataDir, "media", sanitise(chatJID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Attachment{}, err
	}

	att.Path = filepath.Join(dir, mediaFileName(messageID, m.Filename, m.MediaType))
	if err := os.WriteFile(att.Path, data, 0o600); err != nil {
		return Attachment{}, err
	}

	_ = c.st.SetMediaPath(ctx, chatJID, messageID, att.Path)
	return att, nil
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
