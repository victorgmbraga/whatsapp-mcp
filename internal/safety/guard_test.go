package safety

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newGuard(t *testing.T, cfg Config) *Guard {
	t.Helper()
	g, err := New(cfg)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	t.Cleanup(func() { g.Close() })
	return g
}

func writeFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The rate limit has to hold under concurrency. Checking and recording in two
// steps let every concurrent call pass the check before any was recorded.
func TestReserveHoldsTheLimitUnderConcurrency(t *testing.T) {
	g := newGuard(t, Config{AllowSend: true, PerMinute: 10})

	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.Reserve("a@s.whatsapp.net") == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := ok.Load(); got != 10 {
		t.Fatalf("want exactly 10 sends through a limit of 10, got %d", got)
	}
}

// A preview must not use up the limit, or reading previews would block sends.
func TestCanSendReservesNothing(t *testing.T) {
	g := newGuard(t, Config{AllowSend: true, PerMinute: 1})

	for range 5 {
		if err := g.CanSend("a@s.whatsapp.net"); err != nil {
			t.Fatalf("a check should never fill the limit: %v", err)
		}
	}
	if err := g.Reserve("a@s.whatsapp.net"); err != nil {
		t.Fatalf("first reservation should succeed: %v", err)
	}
	if err := g.Reserve("a@s.whatsapp.net"); err == nil {
		t.Fatal("second reservation should hit a limit of 1")
	}
	if err := g.CanSend("a@s.whatsapp.net"); err == nil {
		t.Fatal("a check should report the limit once it is full")
	}
}

func TestReserveObeysPolicy(t *testing.T) {
	off := newGuard(t, Config{})
	if err := off.Reserve("a@s.whatsapp.net"); err == nil {
		t.Error("a read-only guard must refuse")
	}

	listed := newGuard(t, Config{AllowSend: true, Allowlist: []string{"friend@s.whatsapp.net"}})
	if err := listed.Reserve("stranger@s.whatsapp.net"); err == nil {
		t.Error("a chat outside the allowlist must be refused")
	}
	if err := listed.Reserve("friend@s.whatsapp.net"); err != nil {
		t.Errorf("a chat on the allowlist should pass: %v", err)
	}
}

// The model chooses the path, so the path is untrusted. Only files inside a
// send directory may leave the machine.
func TestCheckFileStaysInsideTheSendDirectory(t *testing.T) {
	base := t.TempDir()
	outbox := filepath.Join(base, "outbox")
	inside := writeFile(t, filepath.Join(outbox, "photo.jpg"))
	nested := writeFile(t, filepath.Join(outbox, "sub", "doc.pdf"))
	outside := writeFile(t, filepath.Join(base, "secret.key"))

	g := newGuard(t, Config{AllowSend: true, FileRoots: []string{outbox}})

	for _, p := range []string{inside, nested} {
		if _, err := g.CheckFile(p); err != nil {
			t.Errorf("%s is inside the send directory and should pass: %v", p, err)
		}
	}

	for _, p := range []string{
		outside,
		filepath.Join(outbox, "..", "secret.key"),
		"relative/path.jpg",
		outbox, // a directory, not a file
		filepath.Join(outbox, "missing.jpg"),
	} {
		if _, err := g.CheckFile(p); err == nil {
			t.Errorf("%s must be refused", p)
		}
	}
}

func TestCheckFileRefusesWithoutAnyDirectory(t *testing.T) {
	f := writeFile(t, filepath.Join(t.TempDir(), "a.jpg"))
	g := newGuard(t, Config{AllowSend: true})

	_, err := g.CheckFile(f)
	if err == nil || !strings.Contains(err.Error(), "--send-dir") {
		t.Fatalf("no send directory means no file can be sent, and the error should say how to fix it, got %v", err)
	}
}

// A link inside the send directory must not reach outside it.
func TestCheckFileFollowsSymlinksBeforeDeciding(t *testing.T) {
	base := t.TempDir()
	outbox := filepath.Join(base, "outbox")
	if err := os.MkdirAll(outbox, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := writeFile(t, filepath.Join(base, "id_ed25519"))
	link := filepath.Join(outbox, "innocent.jpg")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}

	g := newGuard(t, Config{AllowSend: true, FileRoots: []string{outbox}})
	if _, err := g.CheckFile(link); err == nil {
		t.Fatal("a symlink pointing outside the send directory must be refused")
	}
}

// The data directory holds the live session and the whole inbox. Allowing a
// folder that contains it, such as the home folder, must not unlock it.
func TestCheckFileProtectsTheDataDirectory(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, ".whatsapp-mcp")
	session := writeFile(t, filepath.Join(dataDir, "session.db"))
	media := writeFile(t, filepath.Join(dataDir, "media", "chat", "photo.jpg"))
	queued := writeFile(t, filepath.Join(dataDir, "outbox", "reply.jpg"))
	doc := writeFile(t, filepath.Join(home, "Documents", "cv.pdf"))

	g := newGuard(t, Config{
		AllowSend: true,
		FileRoots: []string{home, filepath.Join(dataDir, "outbox")},
		DataDir:   dataDir,
	})

	for _, p := range []string{session, media} {
		if _, err := g.CheckFile(p); err == nil {
			t.Errorf("%s is in the data directory and must be refused", p)
		}
	}
	for _, p := range []string{queued, doc} {
		if _, err := g.CheckFile(p); err != nil {
			t.Errorf("%s should be allowed: %v", p, err)
		}
	}

	// Naming the data directory itself as a root does not unlock it either.
	g2 := newGuard(t, Config{AllowSend: true, FileRoots: []string{dataDir}, DataDir: dataDir})
	if _, err := g2.CheckFile(session); err == nil {
		t.Error("the session must be refused even when the data directory is a root")
	}
}

func TestNewRefusesAMissingSendDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	if _, err := New(Config{AllowSend: true, FileRoots: []string{missing}}); err == nil {
		t.Error("a send directory that does not exist should be caught at startup")
	}
	// A read-only server never reads it, so it should not refuse to start.
	g, err := New(Config{FileRoots: []string{missing}})
	if err != nil {
		t.Errorf("read-only should ignore send directories, got %v", err)
	} else {
		g.Close()
	}
}
