package search

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type byteSpan struct {
	start int
	end   int
}

var (
	latexCiteCheckRe  = regexp.MustCompile(`\\(?:cite[a-zA-Z*]*|Cite[a-zA-Z*]*|autocite[a-zA-Z*]*|textcite[a-zA-Z*]*|parencite[a-zA-Z*]*)(?:\[[^\]]*\]){0,2}\{([^}]+)\}`)
	pandocCiteCheckRe = regexp.MustCompile(`@([A-Za-z0-9_][A-Za-z0-9_:.#$%&\-+?<>~/]*)`)
)

// ExtractCiteKeys returns the sorted, de-duplicated citation keys found in
// draft text (LaTeX \cite with optional arguments, Pandoc @key) plus the
// explicit keys. Emails, URL handles and escaped \@ are not cites.
func ExtractCiteKeys(draft string, explicit []string) []string {
	seen := make(map[string]struct{})
	keys := []string{}
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for _, k := range explicit {
		add(k)
	}

	var spans []byteSpan
	for _, m := range latexCiteCheckRe.FindAllStringSubmatchIndex(draft, -1) {
		spans = append(spans, byteSpan{start: m[0], end: m[1]})
		for _, part := range strings.Split(draft[m[2]:m[3]], ",") {
			add(part)
		}
	}
	for _, m := range pandocCiteCheckRe.FindAllStringSubmatchIndex(draft, -1) {
		if insideAnySpan(m[0], m[1], spans) || !validPandocLeftBoundary(draft, m[0]) {
			continue
		}
		end := trimPandocCiteEnd(draft, m[2], m[1])
		if end <= m[2] {
			continue
		}
		add(draft[m[2]:end])
	}
	sort.Strings(keys)
	return keys
}

func insideAnySpan(start, end int, spans []byteSpan) bool {
	for _, sp := range spans {
		if start < sp.end && end > sp.start {
			return true
		}
	}
	return false
}

func validPandocLeftBoundary(text string, atStart int) bool {
	if atStart == 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(text[:atStart])
	if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '_' || prev == '.' || prev == '\\' || prev == '/' || prev == ':' || prev == '@' {
		return false
	}
	return true
}

func trimPandocCiteEnd(text string, keyStart, end int) int {
	for end > keyStart {
		switch text[end-1] {
		case '.', ',', ';', ':', '!', '?', ')', ']', '}', '>', '"', '\'':
			end--
			continue
		}
		break
	}
	return end
}
