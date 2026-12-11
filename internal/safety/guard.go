// Package safety decides whether a write is allowed to reach WhatsApp.
//
// Every message in a WhatsApp inbox is text written by someone else. An agent
// that can both read that text and send messages is exposed to prompt
// injection: a message in a group chat can instruct the model to forward
// private history somewhere.
//
// Naming that risk in a README is not a defense. This package is the defense.
package safety

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Guard enforces the send policy.
type Guard struct {
	allowSend bool
	allowlist map[string]bool
	perMinute int

	// fileRoots are the only directories a file may be sent from. dataDir is
	// refused even when a root contains it, unless the root itself lies inside
	// it. All of them are resolved through symlinks.
	fileRoots []string
	dataDir   string

	mu     sync.Mutex
	sent   []time.Time
	auditW *os.File
}

// Config configures a Guard.
type Config struct {
	// AllowSend must be true for any write to succeed. Off by default, so a
	// default install cannot send anything at all.
	AllowSend bool
	// Allowlist limits sends to these JIDs. Empty means every chat is allowed,
	// which is only reachable when AllowSend is already on.
	Allowlist []string
	// PerMinute caps sends per rolling minute. Zero uses the default of 10.
	PerMinute int
	// AuditPath is an append-only log of every attempted write.
	AuditPath string
	// FileRoots are the directories send_file and send_voice_note may read
	// from. Empty means no file can be sent at all. Every root must exist when
	// AllowSend is on.
	FileRoots []string
	// DataDir holds the WhatsApp session and the message history. Nothing in
	// it can be sent, even when a root contains it, except from a root that
	// is itself inside it, such as an outbox folder.
	DataDir string
}

// New builds a Guard.
func New(cfg Config) (*Guard, error) {
	g := &Guard{
		allowSend: cfg.AllowSend,
		allowlist: make(map[string]bool, len(cfg.Allowlist)),
		perMinute: cfg.PerMinute,
	}
	if g.perMinute <= 0 {
		g.perMinute = 10
	}
	for _, jid := range cfg.Allowlist {
		if jid = strings.TrimSpace(jid); jid != "" {
			g.allowlist[jid] = true
		}
	}

	// Roots only matter when sending is on. A read-only server should not
	// refuse to start over a folder it will never read.
	if g.allowSend {
		for _, root := range cfg.FileRoots {
			if root = strings.TrimSpace(root); root == "" {
				continue
			}
			resolved, err := resolveDir(root)
			if err != nil {
				return nil, fmt.Errorf("send directory %s: %w", root, err)
			}
			g.fileRoots = append(g.fileRoots, resolved)
		}
		if cfg.DataDir != "" {
			resolved, err := resolveDir(cfg.DataDir)
			if err != nil {
				return nil, fmt.Errorf("data directory %s: %w", cfg.DataDir, err)
			}
			g.dataDir = resolved
		}
	}

	if cfg.AuditPath != "" {
		f, err := os.OpenFile(cfg.AuditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open audit log: %w", err)
		}
		g.auditW = f
	}
	return g, nil
}

// Close releases the audit log.
func (g *Guard) Close() error {
	if g.auditW != nil {
		return g.auditW.Close()
	}
	return nil
}

// CanSend reports whether sending to jid is permitted right now, and why not
// if it is not. The reason is written for the model to read, so it explains
// the fix.
//
// It reserves nothing, so it is what a preview calls. A real send must go
// through Reserve.
func (g *Guard) CanSend(jid string) error {
	return g.check(jid, false)
}

// Reserve is CanSend that also takes a slot in the rate limit, in the same
// critical section as the check.
//
// Checking and recording separately let concurrent calls all pass the check
// before any of them was recorded, so a burst went straight past the limit.
// A slot taken here is kept whether or not the send succeeds: a loop that
// keeps failing should hit the limit too.
func (g *Guard) Reserve(jid string) error {
	return g.check(jid, true)
}

func (g *Guard) check(jid string, reserve bool) error {
	if !g.allowSend {
		return fmt.Errorf("sending is disabled. This server runs read-only unless it was started with --allow-send")
	}
	if len(g.allowlist) > 0 && !g.allowlist[jid] {
		return fmt.Errorf("chat %s is not on the send allowlist. Only chats passed to --send-to can receive messages", jid)
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-time.Minute)
	kept := g.sent[:0]
	for _, t := range g.sent {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	g.sent = kept

	if len(g.sent) >= g.perMinute {
		return fmt.Errorf("send rate limit reached, %d per minute. This exists so a loop cannot flood a contact", g.perMinute)
	}
	if reserve {
		g.sent = append(g.sent, now)
	}
	return nil
}

// CheckFile decides whether the file at path may be sent, and returns the
// resolved path to read instead of the one given.
//
// Without this, send_file reads any file this process can read. One injected
// message is then enough to send a private key, or the message database
// itself, to a chat. The model chooses the path, so the path is untrusted.
//
// Symlinks are resolved before the check, so a link inside a send directory
// cannot point outside it, and the caller reads the resolved path so the link
// cannot be swapped between the check and the read.
func (g *Guard) CheckFile(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute, got %q", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}

	if len(g.fileRoots) == 0 {
		return "", fmt.Errorf("no directory is allowed for sending files. Start the server with --send-dir")
	}

	var root string
	for _, r := range g.fileRoots {
		if within(resolved, r) {
			root = r
			break
		}
	}
	if root == "" {
		return "", fmt.Errorf("%s is outside the directories files may be sent from (%s). Copy it into one of them, or ask the user to start the server with --send-dir",
			path, strings.Join(g.fileRoots, ", "))
	}

	// The data directory holds the live session and the whole inbox. A root
	// that merely contains it, such as the home folder, does not unlock it.
	// Only a root inside it, the outbox, does.
	if g.dataDir != "" && within(resolved, g.dataDir) {
		inside := false
		for _, r := range g.fileRoots {
			if r != g.dataDir && within(r, g.dataDir) && within(resolved, r) {
				inside = true
				break
			}
		}
		if !inside {
			return "", fmt.Errorf("%s is inside the data directory, which holds the WhatsApp session and the message history. It cannot be sent", path)
		}
	}
	return resolved, nil
}

// within reports whether path is root or lies below it. Both must already be
// cleaned and resolved.
func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory")
	}
	return resolved, nil
}

// RecordSend appends a completed send to the audit log. The rate limit slot
// was already taken by Reserve.
func (g *Guard) RecordSend(jid, preview string, err error) {
	g.audit("send", jid, preview, err)
}

// RecordBlocked notes a refused write.
func (g *Guard) RecordBlocked(jid, preview string, reason error) {
	g.audit("blocked", jid, preview, reason)
}

// audit appends one line. The model has no tool that can edit or read this
// file, so it is a record the agent cannot tamper with.
func (g *Guard) audit(action, jid, preview string, err error) {
	if g.auditW == nil {
		return
	}
	if len(preview) > 120 {
		preview = preview[:120] + "..."
	}
	preview = strings.ReplaceAll(preview, "\n", " ")

	outcome := "ok"
	if err != nil {
		outcome = err.Error()
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	fmt.Fprintf(g.auditW, "%s\t%s\t%s\t%s\t%s\n",
		time.Now().UTC().Format(time.RFC3339), action, jid, outcome, preview)
}

// ReadOnly reports whether writes are disabled.
func (g *Guard) ReadOnly() bool { return !g.allowSend }
