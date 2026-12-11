package wa

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// writeCalls are the whatsmeow calls that put something into WhatsApp under
// the user's name: a message, an upload for one, an edit, a revoke, a
// reaction, a read receipt or a typing indicator.
var writeCalls = regexp.MustCompile(`\.(SendMessage|SendFBMessage|Upload\w*|SendChatPresence|SendPresence|MarkRead|RevokeMessage|BuildRevoke|BuildEdit|BuildReaction|BuildPollCreation|BuildPollVote|SetStatusMessage|SetGroup\w*|CreateGroup|LeaveGroup|JoinGroup\w*|UpdateGroupParticipants)\(`)

// This server reads. Sending was removed rather than switched off, and this
// keeps it removed: a write call anywhere in the source fails the build's
// tests, whatever flag or tool it hides behind.
func TestNoCodePathWritesToWhatsApp(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "npm", "npm-platform", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if m := writeCalls.FindString(line); m != "" {
				t.Errorf("%s:%d calls %s, which writes to WhatsApp. This server is read-only", path, i+1, strings.TrimSuffix(m, "("))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
}
