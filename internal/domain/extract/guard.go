package extract

import (
	"net/url"
	"strings"
	"unicode"
)

// Drop reasons reported by GuardCodeURL.
const (
	DropNotURL       = "not_http_url"
	DropNotInPaper   = "not_in_paper_text"
	pathCodeURLField = "code_url"
)

// GuardDrop records one field value removed by ApplyOutputGuards.
type GuardDrop struct {
	Path   string
	Value  string
	Reason string
}

// GuardCodeURL keeps raw only when it is a syntactically valid http(s) URL
// whose host and path (normalised: case-insensitive, no "www.", no trailing
// slash or ".git") occur in the paper text. Models invent repositories,
// local file paths and even the paper title for papers without released code
// (docs/perf/2026-12-11-extract-baseline-real.md), so an unsupported value is
// dropped. It returns the kept URL (trimmed) or "" with a drop reason.
func GuardCodeURL(raw string, chunks []ChunkInput) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	key, ok := normalizeCodeURL(raw)
	if !ok && !strings.Contains(raw, "://") {
		// Papers often print "github.com/org/repo" without a scheme.
		if k, ok2 := normalizeCodeURL("https://" + raw); ok2 {
			key, ok, raw = k, true, "https://"+raw
		}
	}
	if !ok {
		return "", DropNotURL
	}
	var b strings.Builder
	for _, ch := range chunks {
		b.WriteString(ch.Text)
		b.WriteByte('\n')
	}
	text := compactURLText(b.String())
	// The second copy has all whitespace removed: URL packages break lines in
	// the middle of a word ("github.com/deep\nseek-ai/repo"). The key never
	// contains whitespace, so this cannot match a different URL by accident.
	if !containsURLKey(text, key) && !containsURLKeyAcrossSpaces(text, key) {
		return "", DropNotInPaper
	}
	return raw, ""
}

// normalizeCodeURL returns the lower-cased "host/path" match key of a valid
// http(s) URL with a dotted host.
func normalizeCodeURL(raw string) (string, bool) {
	if strings.ContainsFunc(raw, unicode.IsSpace) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" || !strings.Contains(host, ".") {
		return "", false
	}
	p := strings.ToLower(u.EscapedPath())
	p = strings.TrimRight(p, "/")
	p = strings.TrimSuffix(p, ".git")
	p = strings.TrimRight(p, "/.,;:)")
	return host + p, true
}

// compactURLText lower-cases text, drops soft hyphens, maps tilde and hyphen glyph variants to ASCII and joins whitespace
// that sits next to URL punctuation, so URLs broken across PDF lines still
// match. Other whitespace collapses to one space, which keeps the word
// boundary after a URL intact.
func compactURLText(s string) string {
	const joiners = "/-_.:"
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	var last rune
	for _, r := range strings.ToLower(s) {
		switch {
		case r == '\u00ad', r == '\ufffe', r == '\u200b':
			continue
		case r == '\u223c', r == '\u02dc': // LaTeX renders "~" as a tilde operator
			r = '~'
		case r == '\u2010', r == '\u2011', r == '\u2013': // hyphen variants
			r = '-'
		case unicode.IsSpace(r):
			pendingSpace = b.Len() > 0
			continue
		}
		if pendingSpace {
			if !strings.ContainsRune(joiners, last) && r != '/' && r != '_' && r != '.' {
				b.WriteByte(' ')
			}
			pendingSpace = false
		}
		b.WriteRune(r)
		last = r
	}
	return strings.ReplaceAll(b.String(), "www.", "")
}

// containsURLKey reports whether text contains key not followed by a
// path-continuing character (so ".../a/b" does not match ".../a/bc").
func containsURLKey(text, key string) bool {
	for start := 0; ; {
		i := strings.Index(text[start:], key)
		if i < 0 {
			return false
		}
		end := start + i + len(key)
		if end >= len(text) {
			return true
		}
		switch c := text[end]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return true
		}
		start += i + 1
	}
}

// containsURLKeyAcrossSpaces is containsURLKey on text with every space
// removed, so a URL broken mid-word still matches. A space in the original
// text counts as the end of the URL when checking what follows the key.
func containsURLKeyAcrossSpaces(text, key string) bool {
	stripped := make([]byte, 0, len(text))
	spaceBefore := make([]bool, 0, len(text))
	pending := false
	for i := 0; i < len(text); i++ {
		if text[i] == ' ' {
			pending = true
			continue
		}
		stripped = append(stripped, text[i])
		spaceBefore = append(spaceBefore, pending)
		pending = false
	}
	for start := 0; ; {
		i := strings.Index(string(stripped[start:]), key)
		if i < 0 {
			return false
		}
		end := start + i + len(key)
		if end >= len(stripped) || spaceBefore[end] {
			return true
		}
		switch c := stripped[end]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return true
		}
		start += i + 1
	}
}

// ApplyOutputGuards removes unsupported values from merged extraction data in
// place and returns the evidence entries that still apply plus what was
// dropped. Only code_url is guarded: results rows without a quote are kept
// and flagged no_quote, as spec.md §10.4 requires.
func ApplyOutputGuards(data map[string]any, rawEv []RawEvidence, chunks []ChunkInput) ([]RawEvidence, []GuardDrop) {
	val, _ := data[pathCodeURLField].(string)
	if strings.TrimSpace(val) == "" {
		return rawEv, nil
	}
	kept, reason := GuardCodeURL(val, chunks)
	if reason == "" {
		data[pathCodeURLField] = kept
		return rawEv, nil
	}
	delete(data, pathCodeURLField)
	out := make([]RawEvidence, 0, len(rawEv))
	for _, ev := range rawEv {
		if strings.TrimSpace(ev.Path) != pathCodeURLField {
			out = append(out, ev)
		}
	}
	return out, []GuardDrop{{Path: pathCodeURLField, Value: val, Reason: reason}}
}
