package cite

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// escapeLaTeX escapes LaTeX special characters in plain text fields.
func escapeLaTeX(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\textbackslash{}`)
		case '{':
			b.WriteString(`\{`)
		case '}':
			b.WriteString(`\}`)
		case '&':
			b.WriteString(`\&`)
		case '%':
			b.WriteString(`\%`)
		case '$':
			b.WriteString(`\$`)
		case '#':
			b.WriteString(`\#`)
		case '_':
			b.WriteString(`\_`)
		case '~':
			b.WriteString(`\textasciitilde{}`)
		case '^':
			b.WriteString(`\textasciicircum{}`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// protectTitleCase escapes LaTeX special characters in a title and wraps acronyms,
// mixed-case identifiers, and sentence-case proper nouns in braces so BibTeX styles
// preserve their capitalization.
func protectTitleCase(title string) string {
	if title == "" {
		return ""
	}
	sentenceCase := isSentenceCaseTitle(title)
	tokens := splitTitleTokens(title)
	var b strings.Builder
	b.Grow(len(title) + 16)

	atClauseStart := true
	for _, tok := range tokens {
		if tok.isSep {
			b.WriteString(escapeLaTeX(tok.text))
			trimmed := strings.TrimSpace(tok.text)
			if trimmed == ":" || trimmed == "?" || trimmed == "!" || strings.HasSuffix(trimmed, ":") {
				atClauseStart = true
			}
			continue
		}

		// Split sub-parts on hyphens/slashes so e.g. "BERT-based" becomes "{BERT}-based".
		subParts := splitSubWords(tok.text)
		for _, part := range subParts {
			if part.isSep {
				b.WriteString(escapeLaTeX(part.text))
				continue
			}
			lead, core, trail := splitOuterPunct(part.text)
			b.WriteString(escapeLaTeX(lead))
			escapedCore := escapeLaTeX(core)
			if shouldProtectWord(core, sentenceCase, atClauseStart) {
				b.WriteByte('{')
				b.WriteString(escapedCore)
				b.WriteByte('}')
			} else {
				b.WriteString(escapedCore)
			}
			b.WriteString(escapeLaTeX(trail))
			if core != "" {
				atClauseStart = false
			}
		}
	}
	return b.String()
}

type titleToken struct {
	text  string
	isSep bool
}

func splitTitleTokens(s string) []titleToken {
	var tokens []titleToken
	var cur strings.Builder
	var curIsSep bool
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, titleToken{text: cur.String(), isSep: curIsSep})
			cur.Reset()
		}
	}
	for _, r := range s {
		isSpace := unicode.IsSpace(r)
		if cur.Len() == 0 {
			curIsSep = isSpace
			cur.WriteRune(r)
			continue
		}
		if isSpace == curIsSep {
			cur.WriteRune(r)
		} else {
			flush()
			curIsSep = isSpace
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}

func splitSubWords(s string) []titleToken {
	var parts []titleToken
	var cur strings.Builder
	flush := func(isSep bool) {
		if cur.Len() > 0 {
			parts = append(parts, titleToken{text: cur.String(), isSep: isSep})
			cur.Reset()
		}
	}
	for _, r := range s {
		if r == '-' || r == '/' || r == '–' || r == '—' {
			flush(false)
			parts = append(parts, titleToken{text: string(r), isSep: true})
		} else {
			cur.WriteRune(r)
		}
	}
	flush(false)
	return parts
}

func splitOuterPunct(s string) (lead, core, trail string) {
	runes := []rune(s)
	start := 0
	for start < len(runes) && isOuterPunct(runes[start]) {
		start++
	}
	end := len(runes)
	for end > start && isOuterPunct(runes[end-1]) {
		end--
	}
	return string(runes[:start]), string(runes[start:end]), string(runes[end:])
}

func isOuterPunct(r rune) bool {
	switch r {
	case '(', ')', '[', ']', '"', '\'', '“', '”', '‘', '’', ',', '.', ':', ';', '?', '!':
		return true
	}
	return false
}

// isSentenceCaseTitle returns true when the title contains at least one lowercase
// non-stopword outside clause-initial positions (e.g. "A Bayesian approach to Markov chains").
func isSentenceCaseTitle(title string) bool {
	tokens := splitTitleTokens(title)
	atClauseStart := true
	lowerContentWords := 0
	for _, tok := range tokens {
		if tok.isSep {
			if strings.ContainsAny(tok.text, ":?!") {
				atClauseStart = true
			}
			continue
		}
		_, core, _ := splitOuterPunct(tok.text)
		if core == "" {
			continue
		}
		if atClauseStart {
			atClauseStart = false
			continue
		}
		if isLowerAlphaWord(core) && !keyStopwords[core] {
			lowerContentWords++
		}
	}
	return lowerContentWords >= 1
}

func isLowerAlphaWord(s string) bool {
	hasLetter := false
	for _, r := range s {
		if unicode.IsLetter(r) {
			hasLetter = true
			if unicode.IsUpper(r) {
				return false
			}
		}
	}
	return hasLetter
}

func shouldProtectWord(word string, sentenceCase, atClauseStart bool) bool {
	if word == "" {
		return false
	}
	upperCount := 0
	hasInternalUpper := false
	hasNonUpper := false
	for i, r := range word {
		if unicode.IsUpper(r) {
			upperCount++
			if i > 0 {
				hasInternalUpper = true
			}
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasNonUpper = true
		}
	}
	// Acronyms (LLM, NLP, AI) and mixed-case names (PyTorch, ImageNet, 3D, GPT-4, macOS).
	if upperCount >= 2 || hasInternalUpper {
		return true
	}
	// Single uppercase letter mid-title (e.g., "System A", "The C Programming Language").
	if upperCount == 1 && !hasNonUpper && !atClauseStart {
		return true
	}
	// In sentence-case titles, any capitalized word after clause start is a proper noun.
	if sentenceCase && !atClauseStart && upperCount == 1 {
		return true
	}
	return false
}

// formatBibTeXPages converts hyphen ranges (e.g. "770-778" or "770–778") to BibTeX "--".
func formatBibTeXPages(pages string) string {
	s := strings.TrimSpace(pages)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "--") {
		return s
	}
	s = strings.ReplaceAll(s, "–", "--")
	s = strings.ReplaceAll(s, "—", "--")
	// Replace single '-' between digits/page labels with "--".
	var b strings.Builder
	b.Grow(len(s) + 2)
	for i := 0; i < len(s); i++ {
		if s[i] == '-' && (i == 0 || s[i-1] != '-') && (i+1 == len(s) || s[i+1] != '-') {
			b.WriteString("--")
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

var latexCommandSymbols = map[string]string{
	"textbackslash":     `\`,
	"textasciitilde":    "~",
	"textasciicircum":   "^",
	"textemdash":        "—",
	"textendash":        "–",
	"textquoteleft":     "‘",
	"textquoteright":    "’",
	"textquotedblleft":  "“",
	"textquotedblright": "”",
	"ss":                "ß",
	"ae":                "æ",
	"AE":                "Æ",
	"oe":                "œ",
	"OE":                "Œ",
	"o":                 "ø",
	"O":                 "Ø",
	"l":                 "ł",
	"L":                 "Ł",
	"aa":                "å",
	"AA":                "Å",
	"i":                 "i",
	"j":                 "j",
	"dh":                "ð",
	"DH":                "Ð",
	"ng":                "ŋ",
	"NG":                "Ŋ",
	"th":                "þ",
	"TH":                "Þ",
}

var latexAccents = map[byte]rune{
	'"':  '\u0308', // diaeresis
	'\'': '\u0301', // acute
	'`':  '\u0300', // grave
	'^':  '\u0302', // circumflex
	'~':  '\u0303', // tilde
	'=':  '\u0304', // macron
	'.':  '\u0307', // dot above
}

var latexLetterAccents = map[string]rune{
	"c": '\u0327', // cedilla
	"v": '\u030C', // caron
	"H": '\u030B', // double acute
	"r": '\u030A', // ring above
	"k": '\u0328', // ogonek
	"u": '\u0306', // breve
	"b": '\u0331', // macron below
	"d": '\u0323', // dot below
}

// unescapeLaTeX resolves common LaTeX escapes, accent macros, dashes, and strips
// BibTeX case-protection braces while preserving literal escaped braces.
func unescapeLaTeX(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		ch := s[i]
		switch ch {
		case '{', '}':
			// Unescaped BibTeX grouping braces are stripped.
			i++
		case '\\':
			if i+1 >= len(s) {
				b.WriteByte('\\')
				i++
				continue
			}
			next := s[i+1]
			// Escaped literal punctuation/special characters.
			if strings.ContainsRune(`{}$&#%_\ `, rune(next)) {
				if next == ' ' {
					b.WriteByte(' ')
				} else {
					b.WriteByte(next)
				}
				i += 2
				continue
			}
			// Symbolic accent command like \"u, \"{u}, \'e, \^o, \~n.
			if comb, ok := latexAccents[next]; ok {
				consumed, arg := readLaTeXArg(s, i+2)
				if arg != "" {
					base := unescapeLaTeX(arg)
					if base == `\i` || base == "i" {
						base = "i"
					}
					b.WriteString(norm.NFC.String(applyCombiningMark(base, comb)))
					i = consumed
					continue
				}
				// Bare \~ or \^ with empty braces: ignore brace if present.
				if i+3 < len(s) && s[i+2] == '{' && s[i+3] == '}' {
					b.WriteByte(next)
					i += 4
					continue
				}
			}
			// Alphabetic command: \cmd or \cmd{arg}.
			if isASCIIAlpha(next) {
				j := i + 1
				for j < len(s) && isASCIIAlpha(s[j]) {
					j++
				}
				cmd := s[i+1 : j]
				if comb, ok := latexLetterAccents[cmd]; ok {
					consumed, arg := readLaTeXArg(s, j)
					if arg != "" {
						base := unescapeLaTeX(arg)
						b.WriteString(norm.NFC.String(applyCombiningMark(base, comb)))
						i = consumed
						continue
					}
				}
				if sym, ok := latexCommandSymbols[cmd]; ok {
					b.WriteString(sym)
					// Consume optional empty braces {} or trailing whitespace after command.
					if j+1 < len(s) && s[j] == '{' && s[j+1] == '}' {
						j += 2
					} else if j < len(s) && s[j] == ' ' {
						j++
					}
					i = j
					continue
				}
				// Unknown command: drop backslash and keep command name (and let braces strip).
				b.WriteString(cmd)
				i = j
				continue
			}
			// Fallback: drop backslash and keep next byte.
			b.WriteByte(next)
			i += 2
		case '-':
			if i+2 < len(s) && s[i+1] == '-' && s[i+2] == '-' {
				b.WriteString("—")
				i += 3
			} else if i+1 < len(s) && s[i+1] == '-' {
				b.WriteString("–")
				i += 2
			} else {
				b.WriteByte('-')
				i++
			}
		case '`':
			if i+1 < len(s) && s[i+1] == '`' {
				b.WriteString("“")
				i += 2
			} else {
				b.WriteByte('`')
				i++
			}
		case '\'':
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteString("”")
				i += 2
			} else {
				b.WriteByte('\'')
				i++
			}
		case '~':
			b.WriteByte(' ')
			i++
		default:
			b.WriteByte(ch)
			i++
		}
	}
	return collapseSpaces(b.String())
}

func readLaTeXArg(s string, pos int) (nextPos int, arg string) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	if pos >= len(s) {
		return pos, ""
	}
	if s[pos] == '{' {
		depth := 1
		start := pos + 1
		j := start
		for j < len(s) && depth > 0 {
			if s[j] == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if s[j] == '{' {
				depth++
			} else if s[j] == '}' {
				depth--
				if depth == 0 {
					return j + 1, s[start:j]
				}
			}
			j++
		}
		return pos, ""
	}
	// Single character argument or \i / \j.
	if s[pos] == '\\' && pos+1 < len(s) && isASCIIAlpha(s[pos+1]) {
		j := pos + 1
		for j < len(s) && isASCIIAlpha(s[j]) {
			j++
		}
		return j, s[pos:j]
	}
	// Read one UTF-8 rune.
	r := []rune(s[pos:])[0]
	return pos + len(string(r)), string(r)
}

func applyCombiningMark(base string, comb rune) string {
	runes := []rune(base)
	if len(runes) == 0 {
		return string(comb)
	}
	return string(runes[0]) + string(comb) + string(runes[1:])
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func collapseSpaces(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}
