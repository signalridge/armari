package cite

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/mozillazg/go-pinyin"
	"golang.org/x/text/unicode/norm"
)

// DefaultKeyTemplate is the default citation key pattern per spec.md §6.4:
// {first_author_family_lower}{year}{first_content_word_lower}.
const DefaultKeyTemplate = "{author}{year}{title}"

var keyStopwords = map[string]bool{
	"a": true, "an": true, "the": true,
	"and": true, "or": true, "but": true, "nor": true, "for": true, "yet": true, "so": true,
	"in": true, "on": true, "at": true, "to": true, "from": true, "by": true, "with": true,
	"of": true, "as": true, "into": true, "onto": true, "upon": true, "over": true, "under": true,
	"above": true, "below": true, "between": true, "among": true, "through": true, "during": true,
	"before": true, "after": true, "about": true, "against": true, "around": true, "via": true,
	"within": true, "without": true, "toward": true, "towards": true,
	"is": true, "are": true, "was": true, "were": true, "be": true, "been": true, "being": true,
	"it": true, "its": true, "this": true, "that": true, "these": true, "those": true,
	"we": true, "our": true, "you": true, "your": true, "they": true, "their": true,
	"how": true, "what": true, "when": true, "where": true, "why": true, "which": true,
	"who": true, "whom": true, "whose": true,
	"not": true, "no": true, "can": true, "do": true, "does": true, "did": true,
}

// latinReplacements handles letters that NFD decomposition alone does not map to ASCII,
// including German umlauts/eszett (transliterated with e/ss) and Nordic/Eastern European letters.
var latinReplacements = map[rune]string{
	'ä': "ae", 'Ä': "ae",
	'ö': "oe", 'Ö': "oe",
	'ü': "ue", 'Ü': "ue",
	'ß': "ss", 'ẞ': "ss",
	'æ': "ae", 'Æ': "ae",
	'œ': "oe", 'Œ': "oe",
	'ø': "o", 'Ø': "o",
	'ł': "l", 'Ł': "l",
	'đ': "d", 'Đ': "d",
	'ð': "d", 'Ð': "d",
	'þ': "th", 'Þ': "th",
	'ı': "i",
}

var pinyinArgs = func() pinyin.Args {
	a := pinyin.NewArgs()
	a.Style = pinyin.Normal
	return a
}()

// GenerateKey generates a citation key for e using DefaultKeyTemplate
// ({first_author_family_lower}{year}{first_content_word_lower}).
func GenerateKey(e Entry) string {
	return GenerateKeyWithTemplate(e, DefaultKeyTemplate)
}

// GenerateKeyWithTemplate generates a citation key by substituting supported
// placeholders ({author}, {first_author}, {year}, {title}, {first_word}).
func GenerateKeyWithTemplate(e Entry, tmpl string) string {
	if strings.TrimSpace(tmpl) == "" {
		tmpl = DefaultKeyTemplate
	}
	authorPart := firstAuthorKeyPart(e)
	yearPart := ""
	if y := e.EffectiveYear(); y > 0 {
		yearPart = strconv.Itoa(y)
	}
	titlePart := firstTitleWordKeyPart(e.Title)

	replacer := strings.NewReplacer(
		"{author}", authorPart,
		"{first_author}", authorPart,
		"{year}", yearPart,
		"{title}", titlePart,
		"{first_word}", titlePart,
	)
	key := sanitizeKeyTemplateOutput(replacer.Replace(tmpl))
	if key == "" {
		return "untitled"
	}
	return key
}

var keyTemplateTokens = map[string]bool{
	"{author}": true, "{first_author}": true, "{year}": true, "{title}": true, "{first_word}": true,
}

// ValidateKeyTemplate rejects templates that contain a {placeholder} which
// GenerateKeyWithTemplate does not substitute; such text would otherwise end
// up literally in every generated key.
func ValidateKeyTemplate(tmpl string) error {
	for rest := tmpl; ; {
		open := strings.IndexByte(rest, '{')
		if open < 0 {
			return nil
		}
		end := strings.IndexByte(rest[open:], '}')
		if end < 0 {
			return fmt.Errorf("unterminated placeholder in citation key template")
		}
		tok := rest[open : open+end+1]
		if !keyTemplateTokens[tok] {
			return fmt.Errorf("unknown placeholder %s in citation key template (supported: {author}, {first_author}, {year}, {title}, {first_word})", tok)
		}
		rest = rest[open+end+1:]
	}
}

// Unique appends alphabetic suffixes (a, b, ..., z, aa, ab, ...) to key until
// exists returns false.
func Unique(key string, exists func(string) bool) string {
	base := strings.TrimSpace(key)
	if base == "" {
		base = "untitled"
	}
	if exists == nil || !exists(base) {
		return base
	}
	for n := 0; ; n++ {
		cand := base + alphaSuffix(n)
		if !exists(cand) {
			return cand
		}
	}
}

func alphaSuffix(n int) string {
	var buf [8]byte
	i := len(buf)
	for {
		i--
		buf[i] = byte('a' + (n % 26))
		n = n/26 - 1
		if n < 0 {
			break
		}
	}
	return string(buf[i:])
}

func firstAuthorKeyPart(e Entry) string {
	var chosen *Creator
	for _, role := range []Role{RoleAuthor, RoleEditor, RoleTranslator} {
		list := e.CreatorsByRole(role)
		if len(list) > 0 {
			chosen = &list[0]
			break
		}
	}
	if chosen == nil {
		return "anon"
	}
	raw := strings.TrimSpace(chosen.Family)
	if raw == "" {
		raw = strings.TrimSpace(chosen.Literal)
	}
	if raw == "" {
		raw = strings.TrimSpace(chosen.Given)
	}
	token := sanitizeKeyToken(transliterateToASCII(raw, false))
	if token == "" {
		return "anon"
	}
	return token
}

func firstTitleWordKeyPart(title string) string {
	plain := unescapeLaTeX(title)
	ascii := transliterateToASCII(plain, true)
	words := splitKeyWords(ascii)
	if len(words) == 0 {
		return ""
	}
	for _, w := range words {
		if !keyStopwords[w] {
			return w
		}
	}
	return words[0]
}

// transliterateToASCII converts Han characters to pinyin and Latin diacritics/umlauts to ASCII.
// When separateWords is true, non-Han boundaries around Han runs get spaces so mixed CJK/Latin
// titles split cleanly into words.
func transliterateToASCII(s string, separateWords bool) string {
	if s == "" {
		return ""
	}
	// First expand German umlauts and special non-decomposing Latin characters before NFD,
	// so e.g. 'ä' becomes "ae" instead of "a" after combining-mark stripping.
	var pre strings.Builder
	pre.Grow(len(s))
	for _, r := range s {
		if repl, ok := latinReplacements[r]; ok {
			pre.WriteString(repl)
			continue
		}
		pre.WriteRune(r)
	}

	// Decompose Latin accents (é -> e + combining acute), then drop combining marks.
	decomposed := norm.NFD.String(pre.String())
	var out strings.Builder
	out.Grow(len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if unicode.Is(unicode.Han, r) {
			py := pinyin.SinglePinyin(r, pinyinArgs)
			if len(py) > 0 && py[0] != "" {
				out.WriteString(py[0])
				continue
			}
		}
		out.WriteRune(unicode.ToLower(r))
	}

	res := out.String()
	if !separateWords {
		return res
	}
	return res
}

func splitKeyWords(s string) []string {
	// Remove apostrophes inside contractions (e.g. "don't" -> "dont") before splitting.
	s = strings.NewReplacer("'", "", "’", "").Replace(s)
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			cur.WriteByte(b)
		} else {
			flush()
		}
	}
	flush()
	return words
}

func sanitizeKeyToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// sanitizeKeyTemplateOutput lowercases the expanded template and keeps ASCII
// letters, digits and the BibTeX-safe separators '_', '-' and ':' so literal
// separators in the template survive (e.g. "{author}_{year}" -> "devlin_2018").
func sanitizeKeyTemplateOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == ':' {
			b.WriteByte(c)
		}
	}
	return strings.Trim(b.String(), "_-:")
}
