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

func TestMediaFileNameBoundsLengthAndStripsControlChars(t *testing.T) {
	longName := strings.Repeat("á", 180) + ".pdf"
	got := mediaFileName("MSG1", longName, "document")
	if len(got) > maxMediaNameBytes {
		t.Fatalf("filename exceeded %d bytes: len=%d (%q)", maxMediaNameBytes, len(got), got)
	}
	if !strings.HasPrefix(got, "MSG1_") || !strings.HasSuffix(got, ".pdf") {
		t.Errorf("expected prefix MSG1_ and suffix .pdf, got %q", got)
	}

	ctrl := mediaFileName("MSG2", "bad\x00name\r\n.txt", "document")
	if strings.ContainsAny(ctrl, "\x00\r\n") {
		t.Errorf("control characters remained in filename: %q", ctrl)
	}

	dotDownload := mediaFileName(".download-abc", "", "image")
	if strings.HasPrefix(dotDownload, ".download-") {
		t.Errorf("cached filename must not start with .download-: %q", dotDownload)
	}
}
