package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const before = `# Changelog

| Component | Version | Last Updated |
|-----------|---------|--------------|
| whatsapp-mcp | 1.0.0 | 2026-12-11 |

---

## Unreleased

### Fixed

- Edits replace the original.

---

## 1.0.0

First release.
`

func TestCutMovesUnreleasedUnderTheVersion(t *testing.T) {
	got, notes, err := cut(before, "1.1.0", "2026-12-12")
	if err != nil {
		t.Fatal(err)
	}
	want := `# Changelog

| Component | Version | Last Updated |
|-----------|---------|--------------|
| whatsapp-mcp | 1.1.0 | 2026-12-12 |

---

## Unreleased

---

## 1.1.0

Released 2026-12-12.

### Fixed

- Edits replace the original.

---

## 1.0.0

First release.
`
	if got != want {
		t.Errorf("changelog:\n%s\nwant:\n%s", got, want)
	}
	if notes != "### Fixed\n\n- Edits replace the original.\n" {
		t.Errorf("notes: %q", notes)
	}

	// The next release starts from an empty Unreleased section.
	again, notes, err := cut(got, "1.2.0", "2026-12-13")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(again, "## Unreleased\n\n---\n\n## 1.2.0\n\nReleased 2026-12-13.\n\n---\n\n## 1.1.0\n") {
		t.Errorf("a release with nothing recorded:\n%s", again)
	}
	if !strings.HasPrefix(notes, "Nothing was recorded") {
		t.Errorf("want notes saying nothing was recorded, got %q", notes)
	}
}

// Unreleased right above a version heading, with no separator between them.
func TestCutKeepsTheSeparator(t *testing.T) {
	got, _, err := cut("## Unreleased\n\n- x\n\n## 1.0.0\n", "1.1.0", "2026-12-12")
	if err != nil {
		t.Fatal(err)
	}
	if want := "## Unreleased\n\n---\n\n## 1.1.0\n\nReleased 2026-12-12.\n\n- x\n\n---\n\n## 1.0.0\n"; got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestCutRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ src, version, date string }{
		"no unreleased section": {"## 1.0.0\n", "1.1.0", "2026-12-12"},
		"version already there": {before, "1.0.0", "2026-12-12"},
		"not a version":         {before, "v1.1.0", "2026-12-12"},
		"not a date":            {before, "1.1.0", "12/12/2026"},
	} {
		if _, _, err := cut(tc.src, tc.version, tc.date); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// The real changelog must stay in a shape the release can cut.
func TestTheChangelogCanBeCut(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := cut(string(src), "99.0.0", "2026-12-12")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "\n## Unreleased\n\n---\n\n## 99.0.0\n\nReleased 2026-12-12.") {
		t.Errorf("the release section is not where it belongs")
	}
	if !strings.Contains(got, "| whatsapp-mcp | 99.0.0 | 2026-12-12 |") {
		t.Errorf("the version table was not updated")
	}
	if strings.Count(got, "\n## 1.0.0\n") != 1 {
		t.Errorf("earlier releases must be kept once each")
	}
}
