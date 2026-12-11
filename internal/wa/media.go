package wa

import (
	"context"
	"fmt"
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

// DownloadMedia fetches and decrypts an attachment, writes it into the data
// directory and returns the path.
//
// Unlike the implementation this replaces, the caller does not have to know
// the media type or hunt for a direct path. Everything needed was stored when
// the message arrived.
func (c *Client) DownloadMedia(ctx context.Context, chatJID, messageID string) (string, error) {
	m, err := c.st.GetMedia(ctx, chatJID, messageID)
	if err != nil {
		return "", err
	}
	if m.MediaType == "" {
		return "", fmt.Errorf("message %s has no attachment", messageID)
	}
	if m.MediaPath != "" {
		if _, err := os.Stat(m.MediaPath); err == nil {
			return m.MediaPath, nil // already downloaded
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
		return "", fmt.Errorf("download failed: %w", err)
	}

	dir := filepath.Join(c.dataDir, "media", sanitise(chatJID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	path := filepath.Join(dir, mediaFileName(messageID, m.Filename, m.MediaType))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}

	_ = c.st.SetMediaPath(ctx, chatJID, messageID, path)
	return path, nil
}

// directPath strips the CDN host off a stored media URL, because whatsmeow
// wants the path portion rather than the full URL.
func directPath(url string) string {
	if i := strings.Index(url, ".net/"); i != -1 {
		if q := strings.Index(url[i+4:], "?"); q != -1 {
			return url[i+4 : i+4+q]
		}
		return url[i+4:]
	}
	return url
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
