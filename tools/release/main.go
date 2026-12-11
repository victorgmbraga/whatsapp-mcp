// Command release cuts a release in the changelog. It moves what is under
// "## Unreleased" to a heading for the new version, updates the version
// table, and writes that section out as the release notes.
//
// The release workflow runs it for every release. Nobody runs it by hand.
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

func main() {
	version := flag.String("version", "", "the version being released, such as 1.2.0")
	date := flag.String("date", time.Now().UTC().Format(time.DateOnly), "the release date, YYYY-MM-DD")
	path := flag.String("changelog", "CHANGELOG.md", "the changelog to update in place")
	notes := flag.String("notes", "", "where to write the release notes")
	flag.Parse()

	if err := run(*path, *notes, *version, *date); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(path, notesPath, version, date string) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	changelog, notes, err := cut(string(src), version, date)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(changelog), 0o644); err != nil {
		return err
	}
	if notesPath == "" {
		return nil
	}
	return os.WriteFile(notesPath, []byte(notes), 0o644)
}

const unreleased = "## Unreleased"

var (
	semver   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	tableRow = regexp.MustCompile(`(?m)^\| whatsapp-mcp \|[^|\n]*\|[^|\n]*\|$`)
)

// cut returns the changelog with the Unreleased section released as version,
// and that section's text for the release notes.
func cut(src, version, date string) (changelog, notes string, err error) {
	if !semver.MatchString(version) {
		return "", "", fmt.Errorf("version %q is not MAJOR.MINOR.PATCH", version)
	}
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return "", "", fmt.Errorf("date %q is not YYYY-MM-DD", date)
	}

	lines := strings.Split(src, "\n")
	start := -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case unreleased:
			if start < 0 {
				start = i
			}
		case "## " + version:
			return "", "", fmt.Errorf("the changelog already has a section for %s", version)
		}
	}
	if start < 0 {
		return "", "", fmt.Errorf("the changelog has no %q section", unreleased)
	}

	// The section runs to the separator or heading before the previous
	// version, or to the end of the file.
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if t := strings.TrimSpace(lines[i]); t == "---" || strings.HasPrefix(t, "## ") {
			end = i
			break
		}
	}
	body := strings.TrimSpace(strings.Join(lines[start+1:end], "\n"))

	section := []string{unreleased, "", "---", "", "## " + version, "", "Released " + date + "."}
	if body != "" {
		section = append(section, "", body)
	}
	section = append(section, "")
	rest := lines[end:]
	if len(rest) > 0 && strings.HasPrefix(strings.TrimSpace(rest[0]), "## ") {
		section = append(section, "---", "")
	}

	out := make([]string, 0, len(lines)+len(section))
	out = append(out, lines[:start]...)
	out = append(out, section...)
	out = append(out, rest...)
	changelog = tableRow.ReplaceAllLiteralString(strings.Join(out, "\n"),
		fmt.Sprintf("| whatsapp-mcp | %s | %s |", version, date))

	notes = body
	if notes == "" {
		notes = "Nothing was recorded in the changelog for this release."
	}
	return changelog, notes + "\n", nil
}
