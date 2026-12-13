package extract

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"golang.org/x/text/unicode/norm"
)

// Evidence verification statuses (spec.md §10.4).
// Automatic checks never exceed CheckValueInQuote; CheckConfirmed is user-only.
const (
	CheckNoQuote      = "no_quote"
	CheckQuoteFound   = "quote_found"
	CheckValueInQuote = "value_in_quote"
	CheckConfirmed    = "confirmed"
)

// Evidence records the supporting quote, PDF locator, and verification status
// for one extracted field or array item (spec.md §5.3, §10.4).
type Evidence struct {
	Path    string         `json:"path"`
	Quote   string         `json:"quote"`
	Locator *model.Locator `json:"locator,omitempty"`
	Check   string         `json:"check"`
}

// RawEvidence is the unverified evidence pair produced by the LLM.
type RawEvidence struct {
	Path  string `json:"path"`
	Quote string `json:"quote"`
}

// PageRect matches the [{page, rect}] structure stored in chunks.rects.
type PageRect = docjson.PageRect

// ChunkInput holds one paper chunk and its attachment SHA-256 for extraction
// and quote anchoring.
type ChunkInput struct {
	ID               int64
	PaperID          string
	AttachmentID     string
	AttachmentSHA256 string
	DocID            string
	Kind             string
	SectionPath      string
	Ordinal          int
	Text             string
	PageStart        *int
	PageEnd          *int
	Rects            []PageRect
	TokenCount       int
}

func locateQuoteMatch(quote string, chunks []ChunkInput) (*model.Locator, int, [2]int, bool, bool) {
	trimmed := strings.TrimSpace(quote)
	if trimmed == "" || !hasAlphaNumOrCJK(trimmed) {
		return nil, -1, [2]int{}, false, false
	}

	normQuote := normalizeMatchText(trimmed)
	if normQuote == "" {
		return nil, -1, [2]int{}, false, false
	}
	dehypQuote := foldLetterHyphens(normQuote)

	chunkSpanFor := func(chText string) [2]int {
		dehypChunk := foldLetterHyphens(normalizeMatchText(chText))
		if dehypQuote != "" {
			if idx := strings.Index(dehypChunk, dehypQuote); idx >= 0 {
				return [2]int{idx, idx + len(dehypQuote)}
			}
		}
		return [2]int{}
	}

	// Pass 1: exact substring match inside a single chunk.
	for i, ch := range chunks {
		if strings.Contains(ch.Text, trimmed) {
			return buildChunkLocator(ch, trimmed), i, chunkSpanFor(ch.Text), true, true
		}
	}

	// Pass 2: normalized match inside a single chunk (line breaks, letter-only hyphenation, quotes, case).
	for i, ch := range chunks {
		normChunk := normalizeMatchText(ch.Text)
		if strings.Contains(normChunk, normQuote) {
			return buildChunkLocator(ch, trimmed), i, chunkSpanFor(ch.Text), true, true
		}
		if hasSoftOrLetterHyphen(ch.Text, normQuote) {
			dehypChunk := foldLetterHyphens(normChunk)
			if dehypQuote != "" && strings.Contains(dehypChunk, dehypQuote) {
				return buildChunkLocator(ch, trimmed), i, chunkSpanFor(ch.Text), true, true
			}
		}
	}

	// Pass 3: match spanning adjacent chunks from the same attachment (or abstract).
	for i := 0; i+1 < len(chunks); i++ {
		if chunks[i].AttachmentID != chunks[i+1].AttachmentID {
			continue
		}
		combined := normalizeMatchText(chunks[i].Text + " " + chunks[i+1].Text)
		if strings.Contains(combined, normQuote) {
			return buildChunkLocator(chunks[i], trimmed), i, [2]int{}, false, true
		}
		if hasSoftOrLetterHyphen(chunks[i].Text, normQuote) || hasSoftOrLetterHyphen(chunks[i+1].Text, normQuote) {
			if strings.Contains(foldLetterHyphens(combined), dehypQuote) {
				return buildChunkLocator(chunks[i], trimmed), i, [2]int{}, false, true
			}
		}
	}

	return nil, -1, [2]int{}, false, false
}

func hasSoftOrLetterHyphen(chunkText, normQuote string) bool {
	return strings.Contains(normQuote, "-") ||
		strings.Contains(chunkText, "\ufffe") ||
		strings.Contains(chunkText, "\u00ad") ||
		strings.Contains(chunkText, "-\n") ||
		strings.Contains(chunkText, "- ")
}

func foldLetterHyphens(norm string) string {
	for {
		next := letterHyphenRE.ReplaceAllString(norm, "$1$2")
		if next == norm {
			return next
		}
		norm = next
	}
}

func buildChunkLocator(ch ChunkInput, quote string) *model.Locator {
	return docjson.BuildChunkLocator(docjson.ChunkLocatorOptions{
		AttachmentID:     ch.AttachmentID,
		SHA256:           ch.AttachmentSHA256,
		PageStart:        ch.PageStart,
		Rects:            ch.Rects,
		Quote:            quote,
		FallbackAllRects: true,
	})
}

// VerifyEvidence anchors every evidence quote against chunks and computes automatic
// check levels (no_quote, quote_found, value_in_quote). It never assigns confirmed.
// For results items without any LLM-provided evidence, a no_quote entry is synthesized.
func VerifyEvidence(data map[string]any, rawEvidence []RawEvidence, chunks []ChunkInput) []Evidence {
	resultByKey := indexResultObjects(data)
	seenResultKeys := make(map[string]bool)
	hasValueInQuote := make(map[string]bool)
	hasAnyNoQuote := make(map[string]bool)
	valueEntryByKey := make(map[string]int)

	type verifiedSubEntry struct {
		subField  string
		quote     string
		chunkIdx  int
		attID     string
		span      [2]int
		sameChunk bool
	}
	subEntriesByKey := make(map[string][]verifiedSubEntry)

	out := make([]Evidence, 0, len(rawEvidence))
	for _, raw := range rawEvidence {
		path := strings.TrimSpace(raw.Path)
		quote := strings.TrimSpace(raw.Quote)
		if path == "" {
			continue
		}

		loc, chunkIdx, span, sameChunk, found := locateQuoteMatch(quote, chunks)
		check := CheckNoQuote
		resKey, subField, isResult := parseResultEvidencePath(path)

		if found {
			check = CheckQuoteFound
			if isResult {
				if resObj, ok := resultByKey[resKey]; ok {
					if ResultMatchesQuote(resObj, quote) {
						check = CheckValueInQuote
						hasValueInQuote[resKey] = true
					} else {
						attID := ""
						if chunkIdx >= 0 && chunkIdx < len(chunks) {
							attID = chunks[chunkIdx].AttachmentID
						}
						subEntriesByKey[resKey] = append(subEntriesByKey[resKey], verifiedSubEntry{
							subField:  subField,
							quote:     quote,
							chunkIdx:  chunkIdx,
							attID:     attID,
							span:      span,
							sameChunk: sameChunk,
						})
						if subField == "value" {
							if _, exists := valueEntryByKey[resKey]; !exists {
								valueEntryByKey[resKey] = len(out)
							}
						}
					}
				}
			}
		} else if isResult {
			hasAnyNoQuote[resKey] = true
		}

		if isResult {
			seenResultKeys[resKey] = true
		}

		out = append(out, Evidence{
			Path:    path,
			Quote:   quote,
			Locator: loc,
			Check:   check,
		})
	}

	// When an LLM splits evidence across sub-fields (e.g. results[k=...].value,
	// .metric, .dataset), promote ONLY the verified .value entry if:
	//  1. Every quote entry for this key succeeded LocateQuote (no no_quote entries),
	//  2. The value+unit holds directly inside the .value quote itself,
	//  3. All combined sub-field quotes anchor within the SAME chunk and quote the
	//     SAME contiguous span (overlapping offsets, never stitching separate chunks
	//     or disjoint sentences/headers).
	for resKey, valIdx := range valueEntryByKey {
		if hasValueInQuote[resKey] || hasAnyNoQuote[resKey] {
			continue
		}
		resObj, ok := resultByKey[resKey]
		if !ok {
			continue
		}
		subs := subEntriesByKey[resKey]
		var valEntry verifiedSubEntry
		var hasValEntry bool
		for _, se := range subs {
			if se.subField == "value" {
				valEntry = se
				hasValEntry = true
				break
			}
		}
		if !hasValEntry || !valEntry.sameChunk || valEntry.chunkIdx < 0 || valEntry.span[1] <= valEntry.span[0] {
			continue
		}

		valStr, _ := resObj["value"].(string)
		unitStr, _ := resObj["unit"].(string)
		metricStr, _ := resObj["metric"].(string)
		datasetStr, _ := resObj["dataset"].(string)
		if strings.TrimSpace(valStr) == "" || strings.TrimSpace(metricStr) == "" || strings.TrimSpace(datasetStr) == "" {
			continue
		}
		if !containsResultValue(normalizeMatchText(valEntry.quote), valStr, unitStr) {
			continue
		}

		metricOK := false
		datasetOK := false
		overlapStart, overlapEnd := valEntry.span[0], valEntry.span[1]
		for _, se := range subs {
			if !se.sameChunk || se.chunkIdx != valEntry.chunkIdx || se.attID != valEntry.attID || se.span[1] <= se.span[0] {
				continue
			}
			// Require overlapping span with valEntry (never stitch disjoint quotes).
			if se.span[0] >= valEntry.span[1] || valEntry.span[0] >= se.span[1] {
				continue
			}
			candStart := max(overlapStart, se.span[0])
			candEnd := min(overlapEnd, se.span[1])
			if candStart >= candEnd {
				continue
			}
			nq := normalizeMatchText(se.quote)
			used := false
			if containsResultPhrase(nq, metricStr) {
				metricOK = true
				used = true
			}
			if containsResultPhrase(nq, datasetStr) {
				datasetOK = true
				used = true
			}
			if used {
				overlapStart, overlapEnd = candStart, candEnd
			}
		}

		if metricOK && datasetOK && overlapStart < overlapEnd {
			out[valIdx].Check = CheckValueInQuote
			hasValueInQuote[resKey] = true
		}
	}

	// Ensure every extracted results item has an explicit verification status.
	if rawResults, ok := data["results"].([]any); ok {
		for _, elem := range rawResults {
			obj, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			k, _ := obj["k"].(string)
			if k == "" || seenResultKeys[k] {
				continue
			}
			seenResultKeys[k] = true
			out = append(out, Evidence{
				Path:  FormatKeyPath("results", k, ""),
				Quote: "",
				Check: CheckNoQuote,
			})
		}
	}

	return out
}

// ResultMatchesQuote reports whether quote contains the result's value, metric,
// and dataset (spec.md §10.4). Even when true, automatic checks cap at value_in_quote.
func ResultMatchesQuote(result map[string]any, quote string) bool {
	if result == nil || strings.TrimSpace(quote) == "" {
		return false
	}
	val, _ := result["value"].(string)
	metric, _ := result["metric"].(string)
	dataset, _ := result["dataset"].(string)
	unit, _ := result["unit"].(string)

	val = strings.TrimSpace(val)
	metric = strings.TrimSpace(metric)
	dataset = strings.TrimSpace(dataset)
	unit = strings.TrimSpace(unit)
	if val == "" || metric == "" || dataset == "" {
		return false
	}

	normQuote := normalizeMatchText(quote)
	if !containsResultValue(normQuote, val, unit) {
		return false
	}
	if !containsResultPhrase(normQuote, metric) {
		return false
	}
	if !containsResultPhrase(normQuote, dataset) {
		return false
	}
	return true
}

func indexResultObjects(data map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any)
	rawResults, ok := data["results"].([]any)
	if !ok {
		return out
	}
	for _, elem := range rawResults {
		obj, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if k, ok := obj["k"].(string); ok && k != "" {
			out[k] = obj
		}
	}
	return out
}

func parseResultEvidencePath(path string) (key, subField string, ok bool) {
	pp, err := ParsePath(path)
	if err != nil {
		return "", "", false
	}
	if pp.Field == "results" && pp.HasKey && pp.Key != "" {
		return pp.Key, pp.SubField, true
	}
	return "", "", false
}

var (
	hyphenNewlineRE     = regexp.MustCompile(`(\p{L})-\r?\n\s*(\p{L})`)
	letterSoftHyphenRE  = regexp.MustCompile(`(\p{L})[\x{fffe}\x{00ad}\x{200b}]+(\p{L})`)
	letterHyphenRE      = regexp.MustCompile(`(\p{L})-(?:\s*)(\p{L})`)
	spacePercentRE      = regexp.MustCompile(`\s+%`)
	commaThousandsRE    = regexp.MustCompile(`(\d),(\d{3})\b`)
	parenGroupRE        = regexp.MustCompile(`\([^)]*\)`)
	numericUnitRE       = regexp.MustCompile(`^[~≈]?\s*([+-]?(?:\d+(?:\.\d+)?|\.\d+)(?:[eE][+-]?\d+)?)\s*(.*)$`)
	sciMultiplierTailRE = regexp.MustCompile(`^\s*[\x{00d7}x*]\s*10(?:\s*\^\s*[+-]?\d+|\s+[+-]\d+)`)
)

func normalizeMatchText(s string) string {
	s = norm.NFKC.String(s)
	for {
		next := hyphenNewlineRE.ReplaceAllString(s, "$1$2")
		if next == s {
			break
		}
		s = next
	}
	for {
		next := letterSoftHyphenRE.ReplaceAllString(s, "$1$2")
		if next == s {
			break
		}
		s = next
	}
	s = strings.NewReplacer(
		"\ufffe", " ",
		"\u00ad", " ",
		"\u200b", " ",
		"\u2018", "'",
		"\u2019", "'",
		"\u201a", "'",
		"\u201c", `"`,
		"\u201d", `"`,
		"\u201e", `"`,
		"\u2013", "-",
		"\u2014", "-",
		"\u2212", "-",
		"\u00a0", " ",
	).Replace(s)
	s = strings.ToLower(s)
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

func normalizeNumericText(s string) string {
	s = normalizeMatchText(s)
	s = spacePercentRE.ReplaceAllString(s, "%")
	for commaThousandsRE.MatchString(s) {
		s = commaThousandsRE.ReplaceAllString(s, "$1$2")
	}
	return s
}

func containsResultValue(normQuote, rawVal, rawUnit string) bool {
	numQuote := normalizeNumericText(normQuote)
	numVal := normalizeNumericText(rawVal)

	m := numericUnitRE.FindStringSubmatch(numVal)
	if len(m) != 3 {
		// Non-numeric literal fallback: still check unit if provided.
		if !containsNumericBounded(normQuote, normalizeMatchText(rawVal)) {
			return false
		}
		normUnit := canonicalEvidenceUnit(normalizeNumericText(rawUnit))
		return normUnit == "" || containsTokenBounded(normQuote, normUnit)
	}

	rawNumToken := m[1]
	coreNum := strings.TrimPrefix(rawNumToken, "+")
	parsedNum, numErr := strconv.ParseFloat(coreNum, 64)

	inlineUnit := canonicalEvidenceUnit(strings.TrimSpace(m[2]))
	explicitUnit := canonicalEvidenceUnit(normalizeNumericText(rawUnit))
	if inlineUnit != "" && explicitUnit != "" && inlineUnit != explicitUnit {
		return false
	}
	valUnit := inlineUnit
	if valUnit == "" {
		valUnit = explicitUnit
	}

	candidates := []string{coreNum}
	if strings.HasPrefix(coreNum, ".") {
		candidates = append(candidates, "0"+coreNum)
	}
	if trimmedZero := trimTrailingDecimalZero(coreNum); trimmedZero != coreNum {
		candidates = append(candidates, trimmedZero)
	}

	for _, cand := range candidates {
		spans := findNumericBoundedSpans(numQuote, cand)
		for _, sp := range spans {
			if hasImmediateNegation(numQuote, sp[0]) {
				continue
			}
			if matchQuoteUnit(numQuote, sp[1], valUnit, parsedNum, numErr == nil) {
				return true
			}
		}
	}
	return false
}

func matchQuoteUnit(numQuote string, numEnd int, valUnit string, parsedNum float64, hasParsedNum bool) bool {
	immUnit := extractImmediateUnit(numQuote[numEnd:])
	if valUnit == "" {
		// When the extracted result claims to be unitless, reject if the quote
		// attaches "%" or "%pt" (percent and ratio are never interchangeable).
		return immUnit != "%" && immUnit != "%pt"
	}
	if immUnit != "" {
		return immUnit == valUnit
	}
	if valUnit == "%" {
		// A bare decimal in (0, 1) without an attached '%' is a ratio, never a percent.
		if hasParsedNum && parsedNum > 0 && parsedNum < 1.0 {
			return false
		}
		return hasUnattachedUnitQualifier(numQuote, "%")
	}
	if valUnit == "%pt" {
		return hasUnattachedUnitQualifier(numQuote, "%pt")
	}
	return hasUnattachedUnitQualifier(numQuote, valUnit)
}

func hasUnattachedUnitQualifier(normText, valUnit string) bool {
	switch valUnit {
	case "%":
		return strings.Contains(normText, "(%)") ||
			containsTokenBounded(normText, "in %") ||
			containsTokenBounded(normText, "in percent") ||
			containsTokenBounded(normText, "in percentage") ||
			strings.Contains(normText, "(percent)") ||
			strings.Contains(normText, "(pct)")
	case "%pt":
		return strings.Contains(normText, "(%pt)") ||
			strings.Contains(normText, "(%pts)") ||
			strings.Contains(normText, "(pp)") ||
			containsTokenBounded(normText, "in %pt") ||
			containsTokenBounded(normText, "in percentage point") ||
			containsTokenBounded(normText, "in percentage points")
	default:
		if strings.HasPrefix(valUnit, "x") && len(valUnit) > 1 {
			factor := strings.TrimPrefix(valUnit, "x")
			if isDigitsOnly(factor) {
				return containsTokenBounded(normText, "multiplied by "+factor) ||
					containsTokenBounded(normText, "times "+factor) ||
					strings.Contains(normText, "("+valUnit+")")
			}
		}
		return strings.Contains(normText, "("+valUnit+")") ||
			containsTokenBounded(normText, "in "+valUnit)
	}
}

func extractImmediateUnit(rest string) string {
	s := strings.TrimLeft(rest, " \t")
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "%pt") {
		return "%pt"
	}
	if strings.HasPrefix(s, "%") {
		return "%"
	}
	if strings.HasPrefix(s, "out of ") || strings.HasPrefix(s, "out of\t") {
		return "out of"
	}
	// Read a unit token like "ms", "s", "tokens/s", "tflops/s", "tokens", "thousand", "million", "pct", "percent".
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '/' || r == '-' {
			b.WriteRune(r)
			continue
		}
		break
	}
	tok := canonicalEvidenceUnit(b.String())
	switch tok {
	case "", "in", "on", "of", "for", "and", "or", "with", "by", "from", "to", "at", "the", "a", "an", "is", "are", "accuracy", "top-1", "bleu", "f1", "error", "loss", "score", "recall":
		return ""
	default:
		return tok
	}
}

var immediateNegationPhrases = []string{
	"does not ",
	"do not ",
	"did not ",
	"doesn't ",
	"didn't ",
	"cannot ",
	"can not ",
	"can't ",
	"could not ",
	"couldn't ",
	"will not ",
	"won't ",
	"would not ",
	"wouldn't ",
	"is not ",
	"are not ",
	"was not ",
	"were not ",
	"never ",
	"fails to ",
	"failed to ",
	"fail to ",
	"unable to ",
	"without ",
	"rather than ",
	"instead of ",
	"unlike ",
	"compared to baseline",
	"compared with baseline",
	"compared to the baseline",
}

func hasImmediateNegation(haystack string, numStart int) bool {
	if numStart <= 0 {
		return false
	}
	prefix := haystack[:numStart]
	// Limit scan to current clause after sentence/clause punctuation.
	for _, sep := range []string{".", ";", ",", "!", "?"} {
		if idx := strings.LastIndex(prefix, sep); idx >= 0 {
			prefix = prefix[idx+1:]
		}
	}
	if len(prefix) > 96 {
		prefix = prefix[len(prefix)-96:]
	}
	for _, neg := range immediateNegationPhrases {
		if strings.Contains(prefix, neg) {
			return true
		}
	}
	words := strings.Fields(prefix)
	for i, w := range words {
		switch w {
		case "not":
			if i+1 < len(words) && words[i+1] == "only" {
				continue
			}
			return true
		case "without", "unlike", "never", "cannot", "can't":
			return true
		}
	}
	return false
}

func canonicalEvidenceUnit(u string) string {
	u = strings.TrimSpace(strings.ToLower(u))
	u = strings.ReplaceAll(u, "\u00d7", "x")
	switch u {
	case "%", "pct", "percent", "percentage":
		return "%"
	case "%pt", "%pts", "pt", "pts", "pp":
		return "%pt"
	case "sec", "second", "seconds":
		return "s"
	case "msec", "millisecond", "milliseconds":
		return "ms"
	default:
		return u
	}
}

func trimTrailingDecimalZero(num string) string {
	if !strings.Contains(num, ".") {
		return num
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return num
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func containsResultPhrase(normQuote, rawField string) bool {
	normField := normalizeMatchText(rawField)
	if normField == "" {
		return false
	}
	if containsTokenBounded(normQuote, normField) {
		return true
	}

	stripped := stripNonDistinguishingParens(normField)
	if stripped != "" && stripped != normField && containsTokenBounded(normQuote, stripped) {
		return true
	}
	if stripped == "" {
		stripped = normField
	}

	if expanded, ok := expandMetricAbbrev(stripped); ok && containsTokenBounded(normQuote, expanded) {
		return true
	}
	if short, ok := contractMetricAbbrev(stripped); ok && containsTokenBounded(normQuote, short) {
		return true
	}

	tokens := tokenizePhraseTokens(stripped)
	if len(tokens) == 0 {
		return false
	}

	// Preserve @k coupled metrics (e.g. "recall@10" must NEVER degrade into "recall" + "10").
	// Every content token must be satisfied via token-bounded matching.
	requiredMatched := 0
	for _, tok := range tokens {
		if containsPhraseToken(normQuote, tok) {
			requiredMatched++
			continue
		}
		// Allow only truly generic filler suffixes ("average"/"avg" in metric names)
		// if at least 1 other distinguishing token already matched and we are not left empty.
		if isOptionalGenericMetricDescriptor(tok) && len(tokens) >= 2 {
			continue
		}
		return false
	}
	return requiredMatched > 0
}

func isOptionalGenericMetricDescriptor(tok string) bool {
	switch tok {
	case "average", "avg", "ave":
		return true
	default:
		return false
	}
}

// stripNonDistinguishingParens drops parenthetical qualifiers ONLY when they contain no digits,
// '@', or percentage symbols and when a substantive base precedes them (preserving "(R@100)",
// "(OPT-13B)", "(100% labeled)", "(HARD)", etc.).
func stripNonDistinguishingParens(normField string) string {
	cleaned := parenGroupRE.ReplaceAllStringFunc(normField, func(grp string) string {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(grp, "("), ")"))
		if inner == "" {
			return " "
		}
		for _, r := range inner {
			if isASCIIDigit(r) || r == '@' || r == '%' {
				return grp
			}
		}
		return " "
	})
	res := strings.Join(strings.Fields(cleaned), " ")
	// Never strip parens if it collapses down to a lone generic metric family word like "recall" or "precision".
	switch res {
	case "recall", "precision", "accuracy", "f1", "score", "loss", "error":
		if strings.Contains(normField, "(") && res != normField {
			return normField
		}
	}
	return res
}

func expandMetricAbbrev(s string) (string, bool) {
	switch {
	case strings.HasPrefix(s, "r@"):
		return "recall@" + strings.TrimPrefix(s, "r@"), true
	case strings.HasPrefix(s, "p@"):
		return "precision@" + strings.TrimPrefix(s, "p@"), true
	default:
		return "", false
	}
}

func contractMetricAbbrev(s string) (string, bool) {
	switch {
	case strings.HasPrefix(s, "recall@"):
		return "r@" + strings.TrimPrefix(s, "recall@"), true
	case strings.HasPrefix(s, "precision@"):
		return "p@" + strings.TrimPrefix(s, "precision@"), true
	default:
		return "", false
	}
}

// phraseStopwords ignores only purely grammatical prepositions/conjunctions;
// split/benchmark suffixes like "a", "all", "test", "dev", "val" are deliberately preserved.
var phraseStopwords = map[string]bool{
	"of": true, "on": true, "in": true, "the": true,
	"for": true, "and": true, "to": true, "with": true, "by": true,
}

func tokenizePhraseTokens(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		if r == '@' {
			return false
		}
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out []string
	var rawAll []string
	for _, p := range parts {
		if p == "" {
			continue
		}
		canon := canonicalPhraseToken(p)
		rawAll = append(rawAll, canon)
		if !phraseStopwords[canon] {
			out = append(out, canon)
		}
	}
	if len(out) == 0 {
		return rawAll
	}
	return out
}

func canonicalPhraseToken(tok string) string {
	if exp, ok := expandMetricAbbrev(tok); ok {
		return exp
	}
	switch tok {
	case "acc":
		return "accuracy"
	case "avg", "ave":
		return "average"
	case "corr":
		return "correlation"
	case "perf":
		return "performance"
	case "five":
		return "5"
	case "ten":
		return "10"
	default:
		return tok
	}
}

func containsPhraseToken(normQuote, tok string) bool {
	if containsTokenBounded(normQuote, tok) {
		return true
	}
	if short, ok := contractMetricAbbrev(tok); ok && containsTokenBounded(normQuote, short) {
		return true
	}
	switch tok {
	case "5":
		return containsTokenBounded(normQuote, "five")
	case "10":
		return containsTokenBounded(normQuote, "ten")
	case "average":
		return containsTokenBounded(normQuote, "avg") || containsTokenBounded(normQuote, "ave")
	case "accuracy":
		return containsTokenBounded(normQuote, "acc")
	case "ao":
		return containsTokenBounded(normQuote, "answer-only") || containsTokenBounded(normQuote, "answer only")
	}
	return false
}

func containsNumericBounded(haystack, needle string) bool {
	return len(findNumericBoundedSpans(haystack, needle)) > 0
}

func findNumericBoundedSpans(haystack, needle string) [][2]int {
	if needle == "" {
		return nil
	}
	firstRune, _ := utf8.DecodeRuneInString(needle)
	lastRune, _ := utf8.DecodeLastRuneInString(needle)
	isNegNeedle := firstRune == '-'
	checkLeftNum := !isNegNeedle && (isASCIIDigit(firstRune) || firstRune == '.')
	endsDigit := isASCIIDigit(lastRune)

	var spans [][2]int
	start := 0
	for {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return spans
		}
		absStart := start + idx
		absEnd := absStart + len(needle)

		okLeft := true
		if checkLeftNum && absStart > 0 {
			prev, _ := utf8.DecodeLastRuneInString(haystack[:absStart])
			if isASCIIDigit(prev) || prev == '.' || prev == '-' || unicode.IsLetter(prev) {
				okLeft = false
			}
		} else if isNegNeedle && absStart > 0 {
			prev, _ := utf8.DecodeLastRuneInString(haystack[:absStart])
			if isASCIIDigit(prev) || prev == '.' || prev == '-' || unicode.IsLetter(prev) {
				okLeft = false
			}
		}

		okRight := true
		if endsDigit && absEnd < len(haystack) {
			tail := haystack[absEnd:]
			next, nextSize := utf8.DecodeRuneInString(tail)
			if isASCIIDigit(next) {
				okRight = false
			} else if next == '.' && len(tail) > nextSize {
				afterDot, _ := utf8.DecodeRuneInString(tail[nextSize:])
				if isASCIIDigit(afterDot) {
					okRight = false
				}
			} else if (next == 'e' || next == 'E') && isSciExponentPrefix(tail[nextSize:]) {
				okRight = false
			} else if sciMultiplierTailRE.MatchString(tail) {
				okRight = false
			}
		}

		if okLeft && okRight {
			spans = append(spans, [2]int{absStart, absEnd})
		}
		start = absStart + 1
	}
}

func isSciExponentPrefix(rest string) bool {
	if rest == "" {
		return false
	}
	r, sz := utf8.DecodeRuneInString(rest)
	if r == '+' || r == '-' {
		if sz >= len(rest) {
			return false
		}
		r, _ = utf8.DecodeRuneInString(rest[sz:])
	}
	return isASCIIDigit(r)
}

func containsTokenBounded(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(needle)
	lastRune, _ := utf8.DecodeLastRuneInString(needle)
	checkLeft := isASCIIAlphaNum(firstRune)
	checkRight := isASCIIAlphaNum(lastRune)

	start := 0
	for {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		absStart := start + idx
		absEnd := absStart + len(needle)

		okLeft := true
		if checkLeft && absStart > 0 {
			prev, _ := utf8.DecodeLastRuneInString(haystack[:absStart])
			if isASCIIAlphaNum(prev) {
				okLeft = false
			}
		}
		okRight := true
		if checkRight && absEnd < len(haystack) {
			next, _ := utf8.DecodeRuneInString(haystack[absEnd:])
			if isASCIIAlphaNum(next) {
				okRight = false
			}
		}
		if okLeft && okRight {
			return true
		}
		start = absStart + 1
	}
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !isASCIIDigit(r) {
			return false
		}
	}
	return true
}

func isASCIIDigit(r rune) bool {
	return r >= '0' && r <= '9'
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func hasAlphaNumOrCJK(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// ParseChunkRects parses the JSON stored in chunks.rects ("[{page, rect}]").
func ParseChunkRects(raw string) []PageRect {
	entries, err := docjson.ParseChunkRects(raw)
	if err != nil {
		return nil
	}
	return entries
}
