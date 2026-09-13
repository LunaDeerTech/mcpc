package luna

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

type textLine struct {
	text   string
	ending string
}

// splitTextLines separates content from its terminators without inventing an
// extra empty line after the final newline. A lone CR remains part of the text.
func splitTextLines(content string) []textLine {
	var lines []textLine
	for content != "" {
		text, rest, terminated := strings.Cut(content, "\n")
		line := textLine{text: text}
		if terminated {
			line.ending = "\n"
			if strings.HasSuffix(text, "\r") {
				line.text = strings.TrimSuffix(text, "\r")
				line.ending = "\r\n"
			}
		}
		lines = append(lines, line)
		content = rest
	}
	return lines
}

type patchLine struct {
	kind byte
	text string
}

type patchHunk struct {
	lines  []patchLine
	anchor string
	atEOF  bool
}

var unifiedHunkHeader = regexp.MustCompile(`^@@ -[0-9]+(,[0-9]+)? \+[0-9]+(,[0-9]+)? @@( .*)?$`)

func parsePatch(patch string) (string, []patchHunk, error) {
	if !utf8.ValidString(patch) || strings.ContainsRune(patch, 0) {
		return "", nil, errors.New("invalid patch: expected UTF-8 text without NUL bytes")
	}
	lines := splitTextLines(patch)
	if len(lines) > 0 && lines[0].text == "*** Begin Patch" {
		if len(lines) < 2 || lines[len(lines)-1].text != "*** End Patch" {
			return "", nil, errors.New("invalid patch: missing *** End Patch or unexpected trailing content")
		}
		lines = lines[1 : len(lines)-1]
	}
	if len(lines) == 0 || !strings.HasPrefix(lines[0].text, "*** Update File: ") {
		return "", nil, errors.New("invalid patch: expected one *** Update File")
	}
	path := strings.TrimSpace(strings.TrimPrefix(lines[0].text, "*** Update File: "))
	rel, err := cleanRelative(path)
	if err != nil {
		return "", nil, err
	}
	if rel == "." {
		return "", nil, errors.New("invalid patch: expected a non-empty file path")
	}
	var hunks []patchHunk
	var current *patchHunk
	for _, line := range lines[1:] {
		text := line.text
		if current != nil && current.atEOF {
			return "", nil, errors.New("invalid patch: *** End of File must end the final hunk")
		}
		switch {
		case strings.HasPrefix(text, "*** Update File:"):
			return "", nil, errors.New("invalid patch: only one *** Update File is supported; patch each file separately")
		case unifiedHunkHeader.MatchString(text):
			return "", nil, errors.New("invalid patch: unified-diff line-number headers are unsupported; use @@ or @@ followed by an exact source line")
		case text == "@@" || strings.HasPrefix(text, "@@ "):
			hunk := patchHunk{}
			if text != "@@" {
				hunk.anchor = strings.TrimPrefix(text, "@@ ")
				if hunk.anchor == "" {
					return "", nil, errors.New("invalid patch: empty @@ anchor; use @@ alone or an exact source line")
				}
			}
			hunks = append(hunks, hunk)
			current = &hunks[len(hunks)-1]
		case text == "*** End of File" && current != nil:
			current.atEOF = true
		case strings.HasPrefix(text, "***"):
			return "", nil, fmt.Errorf("invalid patch: unsupported control line %q; only single-file updates are supported", text)
		case current != nil && len(text) > 0 && (text[0] == ' ' || text[0] == '+' || text[0] == '-'):
			current.lines = append(current.lines, patchLine{kind: text[0], text: text[1:]})
		default:
			return "", nil, errors.New("invalid patch: expected @@ followed by lines prefixed with space, + or -; blank lines also need a prefix")
		}
	}
	if len(hunks) == 0 {
		return "", nil, errors.New("invalid patch: expected at least one hunk")
	}
	for i, hunk := range hunks {
		changed := false
		for _, line := range hunk.lines {
			changed = changed || line.kind == '+' || line.kind == '-'
		}
		if !changed {
			return "", nil, fmt.Errorf("invalid patch: hunk %d must add or remove at least one line", i+1)
		}
	}
	return path, hunks, nil
}

func applyHunks(content string, hunks []patchHunk) (string, error) {
	lines := splitTextLines(content)
	ending := "\n"
	for _, line := range lines {
		if line.ending != "" {
			ending = line.ending
			break
		}
	}
	finalNewline := content == "" || strings.HasSuffix(content, "\n")
	var out []textLine
	cursor := 0
	for i, hunk := range hunks {
		start, err := findHunk(lines, hunk, cursor)
		if err != nil {
			return "", fmt.Errorf("hunk %d: %w", i+1, err)
		}
		out = append(out, lines[cursor:start]...)
		cursor = start
		for _, line := range hunk.lines {
			switch line.kind {
			case ' ':
				// Keep the original line ending even in mixed LF/CRLF files.
				out = append(out, lines[cursor])
				cursor++
			case '-':
				cursor++
			case '+':
				out = append(out, textLine{text: line.text, ending: ending})
			}
		}
	}
	out = append(out, lines[cursor:]...)
	var result strings.Builder
	for i, line := range out {
		result.WriteString(line.text)
		if i == len(out)-1 && !finalNewline {
			continue
		}
		if line.ending == "" {
			// Appending after a previously unterminated last line requires a
			// separator; the final-newline policy applies to the new last line.
			result.WriteString(ending)
		} else {
			result.WriteString(line.ending)
		}
	}
	return result.String(), nil
}

func findHunk(lines []textLine, hunk patchHunk, cursor int) (int, error) {
	var expected []string
	for _, line := range hunk.lines {
		if line.kind != '+' {
			expected = append(expected, line.text)
		}
	}
	if hunk.anchor != "" {
		for cursor < len(lines) && lines[cursor].text != hunk.anchor {
			cursor++
		}
		if cursor == len(lines) {
			return 0, errors.New("conflict: patch anchor does not match")
		}
		if len(expected) == 0 {
			cursor++
		}
	}
	if len(expected) == 0 {
		if hunk.atEOF {
			return len(lines), nil
		}
		if len(lines) != 0 && hunk.anchor == "" {
			return 0, errors.New("conflict: insertion into a non-empty file needs context, an @@ anchor or *** End of File")
		}
		return cursor, nil
	}
	// Match against the original file in order, so a later hunk cannot match
	// text introduced by an earlier one or silently edit an earlier occurrence.
	for start := cursor; start+len(expected) <= len(lines); start++ {
		if hunk.atEOF && start+len(expected) != len(lines) {
			continue
		}
		match := true
		for i, text := range expected {
			if lines[start+i].text != text {
				match = false
				break
			}
		}
		if match {
			return start, nil
		}
	}
	return 0, errors.New("conflict: patch context does not match")
}
