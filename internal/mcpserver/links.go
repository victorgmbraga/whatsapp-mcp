package mcpserver

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
)

// A ticket names a message, never a file. A fresh per-process key keeps
// identifiers out of access logs and invalidates all links on restart.
type mediaLinks struct {
	store *store.Store
	base  string
	seal  cipher.AEAD
}

type ticket struct {
	Chat, ID string
	Expires  int64
}

func newMediaLinks(st *store.Store, addr string) *mediaLinks {
	key := make([]byte, 32)
	rand.Read(key)
	block, _ := aes.NewCipher(key)
	seal, _ := cipher.NewGCMWithRandomNonce(block)
	return &mediaLinks{store: st, base: "http://" + addr + "/media/", seal: seal}
}

func (l *mediaLinks) url(chat, id string, until time.Time) string {
	raw, _ := json.Marshal(ticket{chat, id, until.Unix()})
	return l.base + base64.RawURLEncoding.EncodeToString(l.seal.Seal(nil, nil, raw, nil))
}

func (l *mediaLinks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, err := base64.RawURLEncoding.DecodeString(r.PathValue("ticket"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	raw, err := l.seal.Open(nil, nil, data, nil)
	var t ticket
	if err != nil || json.Unmarshal(raw, &t) != nil || t.Expires <= time.Now().Unix() || !l.store.Allows(t.Chat) {
		http.NotFound(w, r)
		return
	}
	// Recheck deletion and view-once even for a previously valid ticket.
	m, err := l.store.GetMedia(r.Context(), t.Chat, t.ID)
	if err != nil || m.MediaPath == "" {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(m.MediaPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	now := time.Now()
	_ = os.Chtimes(m.MediaPath, now, now)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment")
	http.ServeContent(w, r, "", time.Time{}, file)
}
