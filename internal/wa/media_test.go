package wa

import (
	"strings"
	"testing"
)

// Two attachments with the same name in one chat must not share a path, or
// the second download overwrites the first.
func TestMediaFileNameIsUniquePerMessage(t *testing.T) {
	a := mediaFileName("MSG1", "invoice.pdf", "document")
	b := mediaFileName("MSG2", "invoice.pdf", "document")
	if a == b {
		t.Fatalf("two messages produced the same file name %q", a)
	}
	if !strings.HasSuffix(a, "invoice.pdf") {
		t.Errorf("the original name should be kept, got %q", a)
	}
}

func TestMediaFileNameWithoutAName(t *testing.T) {
	if got := mediaFileName("MSG1", "", "image"); got != "MSG1.jpg" {
		t.Errorf("want MSG1.jpg, got %q", got)
	}
}

func TestMediaFileNameCannotEscapeTheFolder(t *testing.T) {
	got := mediaFileName("MSG1", "../../.ssh/authorized_keys", "document")
	if strings.Contains(got, "/") || strings.Contains(got, "..") {
		t.Errorf("a sender-chosen name must not carry a path, got %q", got)
	}
}
