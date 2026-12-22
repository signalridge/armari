// Package ident finds and normalizes paper identifiers: DOI, arXiv ID (spec.md §5.1, §6.2).
package ident

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DOIMatch represents a single DOI occurrence found in text along with its
// normalized value and byte span in the source text.
type DOIMatch struct {
	DOI   string // Normalized DOI (lowercase, without URL or "doi:" prefix).
	Raw   string // Exact substring matched in the source text.
	Start int    // Starting byte offset in the input text.
	End   int    // Ending byte offset in the input text.
}

// ArXivID represents an arXiv identifier occurrence found in text or filenames.
type ArXivID struct {
	ID       string // Normalized arXiv ID without version (e.g. "2106.15147", "hep-th/9901001").
	Version  string // Version suffix if present (e.g. "v2"), otherwise empty.
	Category string // Primary category if present in a watermark (e.g. "cs.LG").
	Date     string // Date string if present in a watermark (e.g. "15 Jun 2021").
	Raw      string // Exact substring matched in the source text.
	Start    int    // Starting byte offset in the input text.
	End      int    // Ending byte offset in the input text.
}

var (
	// doiPrefixRe matches optional DOI URL or scheme prefixes at the start of a match.
	doiPrefixRe = regexp.MustCompile(`(?i)^(?:https?://(?:dx\.|www\.)?doi\.org/|(?:dx\.)?doi\.org/|doi:\s*)`)

	// doiStartRe locates candidate DOI starts (with optional URL/scheme prefix).
	// Registrant must be 10.[1-9]\d{3,} (at least 4 digits, not starting with 0)
	// with optional dotted subdivisions.
	doiStartRe = regexp.MustCompile(`(?i)(?:https?://(?:dx\.|www\.)?doi\.org/|(?:dx\.)?doi\.org/|doi:\s*)?(?:10\.[1-9]\d{3,}(?:\.\d+)*/)`)

	// doiValidRe validates a normalized DOI.
	doiValidRe = regexp.MustCompile(`^10\.[1-9]\d{3,}(?:\.\d+)*/\S+$`)

	// arxivWatermarkTailRe matches optional "[cat] DD Mon YYYY" following an arXiv ID.
	arxivWatermarkTailRe = regexp.MustCompile(`^[ \t]*(?:\r?\n[ \t]*)?\[([a-zA-Z-]+(?:\.[a-zA-Z-]+)?)\](?:[ \t]*(?:\r?\n[ \t]*)?(\d{1,2}\s+[A-Z][a-z]{2}\s+\d{4}))?`)

	// arxivNewRe matches new-style arXiv IDs (with optional prefix/URL and version).
	arxivNewRe = regexp.MustCompile(`(?i)(?:https?://(?:export\.)?arxiv\.org/(?:abs|pdf|html)/|arxiv:\s*|arxiv\.)?(\d{4}\.\d{4,5})(v[1-9]\d*)?(?:\.pdf)?`)

	// arxivOldRe matches old-style arXiv IDs (<archive>[.<subject>]/YYMMNNN[vN]).
	arxivOldRe = regexp.MustCompile(`(?i)(?:https?://(?:export\.)?arxiv\.org/(?:abs|pdf|html)/|arxiv:\s*)?([a-z-]+(?:\.[a-z-]+)?)/(\d{7})(v[1-9]\d*)?(?:\.pdf)?`)

	// refHeadingRe detects common "References" / "Bibliography" section headings.
	refHeadingRe = regexp.MustCompile(`(?im)^[ \t]*(?:\d+\.?\s+|I+\.?\s+)?(?:references|bibliography|works\s+cited|literature\s+cited)[ \t]*$`)
)

// Official arXiv old-style archive names (1991–2007).
var arxivArchives = map[string]bool{
	"acc-phys": true,
	"adap-org": true,
	"alg-geom": true,
	"ao-sci":   true,
	"astro-ph": true,
	"atom-ph":  true,
	"bayes-an": true,
	"chao-dyn": true,
	"chem-ph":  true,
	"cmp-lg":   true,
	"comp-gas": true,
	"cond-mat": true,
	"cs":       true,
	"dg-ga":    true,
	"funct-an": true,
	"gr-qc":    true,
	"hep-ex":   true,
	"hep-lat":  true,
	"hep-ph":   true,
	"hep-th":   true,
	"math":     true,
	"math-ph":  true,
	"mtrl-th":  true,
	"nlin":     true,
	"nucl-ex":  true,
	"nucl-th":  true,
	"patt-sol": true,
	"physics":  true,
	"plasm-ph": true,
	"q-alg":    true,
	"q-bio":    true,
	"q-fin":    true,
	"quant-ph": true,
	"solv-int": true,
	"stat":     true,
	"supr-con": true,
}

// FindDOIs returns the unique normalized DOIs found in text in order of first
// appearance. Use FindDOIMatches when source offsets are needed (for example,
// to distinguish body text from a references section).
func FindDOIs(text string) []string {
	matches := FindDOIMatches(text)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m.DOI]; ok {
			continue
		}
		seen[m.DOI] = struct{}{}
		out = append(out, m.DOI)
	}
	return out
}

// FindDOIMatches returns every DOI occurrence found in text with its normalized
// form and byte offsets [Start, End) in text.
//
// It handles URL prefixes (https://doi.org/, dx.doi.org/, doi:), trailing
// punctuation, unbalanced enclosing brackets/parentheses, and cross-line wraps
// after "/", "-", "_", or "." where the next line continues the identifier.
func FindDOIMatches(text string) []DOIMatch {
	if text == "" {
		return nil
	}

	var matches []DOIMatch
	pos := 0
	for pos < len(text) {
		loc := doiStartRe.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		prefixEnd := pos + loc[1]

		// Check left boundary: avoid matching inside another token (e.g. "210.1000/a" or "xdoi:10.1000/a").
		if !validLeftBoundary(text, start) {
			pos = start + 1
			continue
		}

		// Handle a wrap right after the URL/scheme prefix (e.g. "https://doi.org/\n10.1000/abc").
		// Note: doiStartRe already matched "10.xxxx/", so handle the case where prefix had no "10."?
		// Wait: doiStartRe requires "10.xxxx/" immediately, so check wrapped URL prefixes separately below.

		end := scanDOISuffix(text, prefixEnd)
		raw := text[start:end]
		norm, ok := normalizeDOISpan(raw)
		if !ok {
			pos = start + 1
			continue
		}

		// Trim trailing characters from raw/end that normalizeDOISpan stripped
		// (like trailing '.', ',', ')', ']') so Raw and End match cleanly.
		end = trimMatchEnd(text, start, end)
		raw = text[start:end]
		norm, ok = normalizeDOISpan(raw)
		if !ok {
			pos = start + 1
			continue
		}

		matches = append(matches, DOIMatch{
			DOI:   norm,
			Raw:   raw,
			Start: start,
			End:   end,
		})
		pos = end
	}

	// Also catch URL prefixes broken across a line right before "10.xxxx/..."
	// (e.g. "https://doi.org/\n10.1145/3442188.3445922").
	matches = mergeWrappedURLDOIs(text, matches)
	return matches
}

var wrappedURLPrefixRe = regexp.MustCompile(`(?i)(?:https?://(?:dx\.|www\.)?doi\.org/|(?:dx\.)?doi\.org/|doi:[ \t]*)(?:\r?\n[ \t]*)(10\.[1-9]\d{3,}(?:\.\d+)*/)`)

func mergeWrappedURLDOIs(text string, existing []DOIMatch) []DOIMatch {
	locs := wrappedURLPrefixRe.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return existing
	}

	for _, loc := range locs {
		start := loc[0]
		prefixEnd := loc[1]
		innerStart := loc[2]
		if !validLeftBoundary(text, start) {
			continue
		}
		end := scanDOISuffix(text, prefixEnd)
		end = trimMatchEnd(text, start, end)
		raw := text[start:end]
		norm, ok := normalizeDOISpan(raw)
		if !ok {
			continue
		}

		// Replace an existing match that started at innerStart (without the URL prefix).
		replaced := false
		for i := range existing {
			if existing[i].Start == innerStart && existing[i].End <= end {
				existing[i] = DOIMatch{
					DOI:   norm,
					Raw:   raw,
					Start: start,
					End:   end,
				}
				replaced = true
				break
			}
		}
		if !replaced {
			existing = append(existing, DOIMatch{
				DOI:   norm,
				Raw:   raw,
				Start: start,
				End:   end,
			})
		}
	}

	// Sort by Start offset if any were appended.
	for i := 1; i < len(existing); i++ {
		for j := i; j > 0 && existing[j].Start < existing[j-1].Start; j-- {
			existing[j], existing[j-1] = existing[j-1], existing[j]
		}
	}
	return existing
}

func validLeftBoundary(text string, start int) bool {
	if start == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:start])
	if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' {
		return false
	}
	return true
}

// scanDOISuffix scans forward from the position right after "10.xxxx/",
// allowing cross-line continuations after '/', '-', '_', or '.' (and soft hyphen \u00ad).
func scanDOISuffix(text string, i int) int {
	for i < len(text) {
		b := text[i]
		// Soft hyphen followed by newline: join across line break.
		if b == 0xc2 && i+1 < len(text) && text[i+1] == 0xad {
			if nlLen := lineBreakLen(text, i+2); nlLen > 0 {
				i += 2 + nlLen
				continue
			}
		}
		if b == '\r' || b == '\n' {
			nlLen := lineBreakLen(text, i)
			if nlLen > 0 && i > 0 && shouldJoinDOILine(text, i, i+nlLen) {
				i += nlLen
				continue
			}
			break
		}
		if isDOISuffixByte(b) {
			i++
			continue
		}
		break
	}
	return i
}

func isDOISuffixByte(b byte) bool {
	// Printable ASCII except whitespace, quotes, angle brackets? Wait: SICI DOIs can contain '<' and '>'.
	// Exclude whitespace, control chars, '"', and non-ASCII bytes.
	if b <= 0x20 || b >= 0x7f {
		return false
	}
	switch b {
	case '"', '\'', '`', '\\':
		return false
	}
	return true
}

func lineBreakLen(text string, i int) int {
	j := i
	if j < len(text) && text[j] == '\r' {
		j++
	}
	if j >= len(text) || text[j] != '\n' {
		return 0
	}
	j++
	// Do not cross blank lines.
	if j < len(text) && (text[j] == '\r' || text[j] == '\n') {
		return 0
	}
	for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
		j++
	}
	if j >= len(text) {
		return 0
	}
	return j - i
}

// shouldJoinDOILine decides whether a line break at breakPos inside a DOI
// should be bridged to nextPos (the first non-space byte on the next line).
func shouldJoinDOILine(text string, breakPos, nextPos int) bool {
	if nextPos >= len(text) || !isDOISuffixByte(text[nextPos]) {
		return false
	}
	prev := text[breakPos-1]
	switch prev {
	case '/', '-', '_', ':':
		// A DOI cannot validly end with '/', '-', '_', or ':'; if a line
		// breaks right after one of these, the next token continues it,
		// provided the next token is not clearly a prose label or empty.
		return true
	case '.':
		// Distinguish "10.1109/CVPR.\n2021.00123" from "10.1145/3442188.\nIn this paper".
		// Continue if the next token starts with a digit, is lowercase, or
		// contains identifier punctuation ('.', '-', '_', '/') before whitespace.
		return looksLikeDOIContinuation(text[nextPos:])
	default:
		return false
	}
}

func looksLikeDOIContinuation(rest string) bool {
	// Read the next whitespace-delimited token.
	end := 0
	for end < len(rest) && rest[end] > ' ' && rest[end] < 0x7f {
		end++
	}
	if end == 0 {
		return false
	}
	tok := rest[:end]
	if tok[0] >= '0' && tok[0] <= '9' {
		return true
	}
	for i := 0; i < len(tok); i++ {
		switch tok[i] {
		case '.', '-', '_', '/':
			// Avoid matching a single word followed by a sentence period like "Introduction."
			if i == len(tok)-1 && tok[i] == '.' {
				continue
			}
			return true
		}
	}
	return false
}

// trimMatchEnd strips trailing sentence punctuation and unbalanced closing
// brackets/parentheses from text[start:end], returning the adjusted end offset.
func trimMatchEnd(text string, start, end int) int {
	for end > start {
		// Trim trailing whitespace/newlines if any.
		b := text[end-1]
		if b <= ' ' {
			end--
			continue
		}
		if b == '.' || b == ',' || b == ';' || b == ':' || b == '!' || b == '?' || b == '/' || b == '-' {
			end--
			continue
		}
		if b == ')' || b == ']' || b == '}' || b == '>' {
			openCh := matchingOpen(b)
			sub := text[start:end]
			// Count open vs close inside the DOI part (after doiPrefixRe).
			if loc := doiPrefixRe.FindStringIndex(sub); loc != nil {
				sub = sub[loc[1]:]
			}
			if strings.Count(sub, string(b)) > strings.Count(sub, string(openCh)) {
				end--
				continue
			}
		}
		break
	}
	return end
}

func matchingOpen(closeCh byte) byte {
	switch closeCh {
	case ')':
		return '('
	case ']':
		return '['
	case '}':
		return '{'
	case '>':
		return '<'
	default:
		return 0
	}
}

// NormalizeDOI normalizes a DOI string according to spec.md §5.1:
// removes URL prefixes ("https://doi.org/", "http://dx.doi.org/", "doi:"),
// removes embedded whitespace/line-breaks, trims trailing punctuation, and
// lowercases the identifier. Returns ("", false) if raw is not a valid DOI.
func NormalizeDOI(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	return normalizeDOISpan(s)
}

func normalizeDOISpan(raw string) (string, bool) {
	// Strip soft hyphens and cross-line whitespace breaks.
	s := strings.ReplaceAll(raw, "\u00ad", "")
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	// Strip URL/scheme prefix; note spaces after "doi:" are handled by doiPrefixRe.
	s = doiPrefixRe.ReplaceAllString(s, "")
	// Spaces around the first slash come from wrapped lines. Any other space means
	// raw is prose that starts with a DOI, which doiValidRe rejects below.
	if prefix, suffix, ok := strings.Cut(s, "/"); ok {
		s = strings.TrimSpace(prefix) + "/" + strings.TrimSpace(suffix)
	}

	s = trimSuffixPunct(s)
	s = strings.ToLower(s)
	if !doiValidRe.MatchString(s) {
		return "", false
	}
	// Suffix after "10.xxxx/" must contain at least one alphanumeric character.
	slash := strings.IndexByte(s, '/')
	if slash < 0 || slash == len(s)-1 {
		return "", false
	}
	suffix := s[slash+1:]
	hasAlnum := false
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			hasAlnum = true
			break
		}
	}
	if !hasAlnum {
		return "", false
	}
	return s, true
}

func trimSuffixPunct(s string) string {
	for len(s) > 0 {
		b := s[len(s)-1]
		if b == '.' || b == ',' || b == ';' || b == ':' || b == '!' || b == '?' || b == '/' || b == '-' {
			s = s[:len(s)-1]
			continue
		}
		if b == ')' || b == ']' || b == '}' || b == '>' {
			openCh := matchingOpen(b)
			if strings.Count(s, string(b)) > strings.Count(s, string(openCh)) {
				s = s[:len(s)-1]
				continue
			}
		}
		break
	}
	return s
}

// FindArXivIDs returns all arXiv identifier occurrences found in text (including
// URLs, watermarks like "arXiv:2106.15147v2 [cs.LG] 15 Jun 2021", filenames,
// new-style IDs, and old-style IDs) with their byte offsets [Start, End).
func FindArXivIDs(text string) []ArXivID {
	if text == "" {
		return nil
	}

	doiMatches := FindDOIMatches(text)
	var out []ArXivID

	// 1. Old-style arXiv IDs (e.g. hep-th/9901001v1, math.AG/0601001).
	for _, m := range arxivOldRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if !validLeftBoundary(text, start) || !validArXivRightBoundary(text, end) {
			continue
		}
		if start > 0 && text[start-1] == '/' {
			continue
		}
		archiveFull := text[m[2]:m[3]]
		digits := text[m[4]:m[5]]
		version := ""
		if m[6] >= 0 && m[7] >= 0 {
			version = strings.ToLower(text[m[6]:m[7]])
		}
		if !validOldArXiv(archiveFull, digits) {
			continue
		}
		if insideNonArXivDOI(text, start, end, doiMatches) {
			continue
		}

		id := canonicalOldArchive(archiveFull) + "/" + digits
		item := ArXivID{
			ID:      id,
			Version: version,
			Raw:     text[start:end],
			Start:   start,
			End:     end,
		}
		attachWatermarkTail(text, &item)
		out = append(out, item)
	}

	// 2. New-style arXiv IDs (e.g. 2106.15147, 2106.15147v2).
	for _, m := range arxivNewRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if !validLeftBoundary(text, start) || !validArXivRightBoundary(text, end) {
			continue
		}
		numPart := text[m[2]:m[3]]
		version := ""
		if m[4] >= 0 && m[5] >= 0 {
			version = strings.ToLower(text[m[4]:m[5]])
		}
		if !validNewArXiv(numPart) {
			continue
		}
		if insideNonArXivDOI(text, start, end, doiMatches) {
			continue
		}
		// Skip if already covered by an old-style match (e.g. overlapping spans).
		if overlapsExisting(start, end, out) {
			continue
		}

		item := ArXivID{
			ID:      numPart,
			Version: version,
			Raw:     text[start:end],
			Start:   start,
			End:     end,
		}
		attachWatermarkTail(text, &item)
		out = append(out, item)
	}

	// Sort by Start offset.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Start < out[j-1].Start; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func attachWatermarkTail(text string, item *ArXivID) {
	// Only look for "[cat] DD Mon YYYY" if the match began with "arXiv:" (case-insensitive)
	// or is immediately followed by "[cat]".
	tail := arxivWatermarkTailRe.FindStringSubmatchIndex(text[item.End:])
	if tail == nil {
		return
	}
	if tail[2] >= 0 && tail[3] >= 0 {
		item.Category = text[item.End+tail[2] : item.End+tail[3]]
	}
	if tail[4] >= 0 && tail[5] >= 0 {
		item.Date = strings.Join(strings.Fields(text[item.End+tail[4]:item.End+tail[5]]), " ")
	}
	item.End += tail[1]
	item.Raw = text[item.Start:item.End]
}

func validArXivRightBoundary(text string, end int) bool {
	if end >= len(text) {
		return true
	}
	r := rune(text[end])
	if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
		return false
	}
	// Reject decimal extensions like "2106.15147.3" or "2106.15147/foo".
	if r == '.' && end+1 < len(text) && text[end+1] >= '0' && text[end+1] <= '9' {
		return false
	}
	if r == '/' {
		return false
	}
	return true
}

func validNewArXiv(num string) bool {
	dot := strings.IndexByte(num, '.')
	if dot != 4 {
		return false
	}
	yy, err1 := strconv.Atoi(num[:2])
	mm, err2 := strconv.Atoi(num[2:4])
	if err1 != nil || err2 != nil {
		return false
	}
	if mm < 1 || mm > 12 {
		return false
	}
	// New-style IDs began in April 2007 (0704). Cap YY at 35 to avoid
	// matching arbitrary four-digit numbers like "9901.1234" or "5012.1234".
	if yy < 7 || yy > 35 {
		return false
	}
	if yy == 7 && mm < 4 {
		return false
	}
	seqLen := len(num) - 5
	// 2007-04 .. 2014-12 used 4 digits; 2015-01 onwards uses 5 digits.
	if yy <= 14 {
		return seqLen == 4
	}
	return seqLen == 5
}

func validOldArXiv(archiveFull, digits string) bool {
	if len(digits) != 7 {
		return false
	}
	yy, err1 := strconv.Atoi(digits[:2])
	mm, err2 := strconv.Atoi(digits[2:4])
	if err1 != nil || err2 != nil {
		return false
	}
	if mm < 1 || mm > 12 {
		return false
	}
	// Old-style IDs ran from 1991-08 to 2007-03, sequence 001..999.
	if (yy < 91 && yy > 7) || (yy == 7 && mm > 3) || digits[4:] == "000" {
		return false
	}
	archive := archiveFull
	if dot := strings.IndexByte(archive, '.'); dot >= 0 {
		archive = archive[:dot]
	}
	return arxivArchives[strings.ToLower(archive)]
}

func canonicalOldArchive(archiveFull string) string {
	if dot := strings.IndexByte(archiveFull, '.'); dot >= 0 {
		return strings.ToLower(archiveFull[:dot]) + archiveFull[dot:]
	}
	return strings.ToLower(archiveFull)
}

func insideNonArXivDOI(text string, start, end int, dois []DOIMatch) bool {
	for _, d := range dois {
		if start >= d.Start && end <= d.End {
			// Allow arXiv's official DOI prefix 10.48550/arXiv.<id>.
			if IsArXivDOI(d.DOI) {
				return false
			}
			// Also allow if explicitly prefixed by "arXiv." inside the span.
			if strings.Contains(strings.ToLower(text[start:end]), "arxiv") {
				return false
			}
			return true
		}
	}
	return false
}

func overlapsExisting(start, end int, existing []ArXivID) bool {
	for _, e := range existing {
		if start < e.End && end > e.Start {
			return true
		}
	}
	return false
}

// NormalizeArXiv normalizes an arXiv identifier according to spec.md §5.1:
// strips URL / "arXiv:" prefixes, watermark metadata, and ".pdf" suffix, and
// returns the version-less ID and version suffix separately.
// For example, "arXiv:2106.15147v2" returns ("2106.15147", "v2", true).
func NormalizeArXiv(raw string) (id string, version string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	matches := FindArXivIDs(s)
	if len(matches) != 1 {
		return "", "", false
	}
	m := matches[0]
	// Ensure the entire trimmed input was the identifier (and optional watermark/URL).
	if m.Start != 0 || m.End != len(s) {
		return "", "", false
	}
	return m.ID, m.Version, true
}

// ReferencesOffset returns the byte offset of the first "References" /
// "Bibliography" heading in text, or -1 if none is found. Callers can compare
// DOIMatch.Start or ArXivID.Start against this offset to distinguish main-text
// identifiers from cited references.
func ReferencesOffset(text string) int {
	loc := refHeadingRe.FindStringIndex(text)
	if loc == nil {
		return -1
	}
	return loc[0]
}

// IsArXivDOI reports whether doi uses arXiv's official 10.48550/arxiv.* prefix.
func IsArXivDOI(doi string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(doi)), "10.48550/arxiv.")
}

// IsPreprintDOI reports whether doi identifies a preprint server record
// (such as arXiv 10.48550/arxiv.* or bioRxiv/medRxiv 10.1101/*).
func IsPreprintDOI(doi string) bool {
	norm, ok := NormalizeDOI(doi)
	if !ok {
		return false
	}
	switch {
	case IsArXivDOI(norm):
		return true
	case strings.HasPrefix(norm, "10.1101/"):
		return true
	case strings.HasPrefix(norm, "10.21203/rs."):
		return true
	case strings.HasPrefix(norm, "10.26434/chemrxiv"):
		return true
	case strings.HasPrefix(norm, "10.36227/techrxiv"):
		return true
	case strings.HasPrefix(norm, "10.31219/osf.io"):
		return true
	case strings.HasPrefix(norm, "10.2139/ssrn"):
		return true
	default:
		return false
	}
}

// IsPreprintVenue reports whether a venue/journal name denotes a preprint server.
func IsPreprintVenue(venue string) bool {
	lower := strings.ToLower(strings.TrimSpace(venue))
	if lower == "" {
		return false
	}
	if lower == "corr" || strings.HasPrefix(lower, "corr ") || strings.HasPrefix(lower, "corr(") || strings.Contains(lower, "(corr)") {
		return true
	}
	for _, token := range []string{
		"arxiv",
		"arxiv.org",
		"biorxiv",
		"medrxiv",
		"ssrn",
		"research square",
		"chemrxiv",
		"techrxiv",
		"osf preprints",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
