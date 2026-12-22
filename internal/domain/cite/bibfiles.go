package cite

import "strings"

// parseBibFileField returns the PDF paths named by a BibTeX "file" field. JabRef,
// Better BibTeX, Zotero and Mendeley write "description:path:type" entries joined
// by ";", with ":" and ";" escaped by a backslash; other tools write plain paths.
func parseBibFileField(raw string) []string {
	var out []string
	for _, item := range splitUnescaped(raw, ';') {
		if p := bibFilePath(splitUnescaped(item, ':')); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func bibFilePath(parts []string) string {
	for i, part := range parts {
		p := unescapeBibFilePart(part)
		if !strings.HasSuffix(strings.ToLower(p), ".pdf") {
			continue
		}
		// A one-letter part before a rooted path is an unescaped Windows drive.
		if i > 0 && (strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/")) {
			if drive := strings.TrimSpace(parts[i-1]); len(drive) == 1 && drive[0]|0x20 >= 'a' && drive[0]|0x20 <= 'z' {
				p = drive + ":" + p
			}
		}
		// "description.pdf:path.pdf:type" repeats the name before the path.
		if i+1 < len(parts) {
			if next := unescapeBibFilePart(parts[i+1]); strings.HasSuffix(strings.ToLower(next), ".pdf") {
				continue
			}
		}
		return p
	}
	return ""
}

// splitUnescaped splits s at sep unless sep follows a backslash.
func splitUnescaped(s string, sep byte) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case sep:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// unescapeBibFilePart removes the backslash before the characters the exporters
// escape. Other backslashes are Windows path separators and stay.
func unescapeBibFilePart(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte(`\:;_&%$#{}`, s[i+1]) >= 0 {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
