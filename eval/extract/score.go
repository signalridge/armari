package main

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/signalridge/armari/internal/domain/extract"
)

func scorePaperCard(gold, got extract.PaperCard) map[string]float64 {
	scores := make(map[string]float64, len(fieldOrder))

	scores["tldr"] = tokenF1(gold.TLDR, got.TLDR)
	if strings.EqualFold(strings.TrimSpace(gold.PaperType), strings.TrimSpace(got.PaperType)) {
		scores["paper_type"] = 1.0
	} else {
		scores["paper_type"] = 0.0
	}
	scores["research_problem"] = tokenF1(gold.ResearchProblem, got.ResearchProblem)

	goldContrib := make([]string, len(gold.Contributions))
	for i, c := range gold.Contributions {
		goldContrib[i] = c.Text
	}
	gotContrib := make([]string, len(got.Contributions))
	for i, c := range got.Contributions {
		gotContrib[i] = c.Text
	}
	scores["contributions"] = fuzzySetF1(goldContrib, gotContrib, 0.30)
	scores["methods"] = scoreMethods(gold.Methods, got.Methods)
	scores["datasets"] = scoreDatasets(gold.Datasets, got.Datasets)
	scores["results"] = scoreResults(gold.Results, got.Results)

	goldLim := make([]string, len(gold.Limitations))
	for i, l := range gold.Limitations {
		goldLim[i] = l.Text
	}
	gotLim := make([]string, len(got.Limitations))
	for i, l := range got.Limitations {
		gotLim[i] = l.Text
	}
	scores["limitations"] = fuzzySetF1(goldLim, gotLim, 0.30)

	goldFW := make([]string, len(gold.FutureWork))
	for i, fw := range gold.FutureWork {
		goldFW[i] = fw.Text
	}
	gotFW := make([]string, len(got.FutureWork))
	for i, fw := range got.FutureWork {
		gotFW[i] = fw.Text
	}
	scores["future_work"] = fuzzySetF1(goldFW, gotFW, 0.30)

	if normalizeURL(gold.CodeURL) == normalizeURL(got.CodeURL) {
		scores["code_url"] = 1.0
	} else {
		scores["code_url"] = 0.0
	}

	scores["keywords"] = scoreKeywords(gold.Keywords, got.Keywords)

	return scores
}

var evalNumUnitRE = regexp.MustCompile(`^[~≈+]?\s*(-?(?:\d+(?:\.\d+)?|\.\d+))\s*(.*)$`)

func scoreResults(gold, got []extract.ResultItem) float64 {
	if len(gold) == 0 && len(got) == 0 {
		return 1.0
	}
	if len(gold) == 0 || len(got) == 0 {
		return 0.0
	}

	type pair struct {
		gi, pi int
		sim    float64
	}
	var cands []pair
	for gi, g := range gold {
		for pi, p := range got {
			if sim := resultItemSimilarity(g, p); sim > 0 {
				cands = append(cands, pair{gi: gi, pi: pi, sim: sim})
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].sim != cands[j].sim {
			return cands[i].sim > cands[j].sim
		}
		if cands[i].gi != cands[j].gi {
			return cands[i].gi < cands[j].gi
		}
		return cands[i].pi < cands[j].pi
	})

	usedG := make([]bool, len(gold))
	usedP := make([]bool, len(got))
	matched := 0
	for _, c := range cands {
		if !usedG[c.gi] && !usedP[c.pi] {
			usedG[c.gi] = true
			usedP[c.pi] = true
			matched++
		}
	}
	if matched == 0 {
		return 0.0
	}
	prec := float64(matched) / float64(len(got))
	rec := float64(matched) / float64(len(gold))
	return 2 * prec * rec / (prec + rec)
}

func resultItemSimilarity(g, p extract.ResultItem) float64 {
	if g.IsProposed != p.IsProposed {
		return 0.0
	}
	if !resultValuesMatch(g.Value, g.Unit, p.Value, p.Unit) {
		return 0.0
	}

	metricSim := resultIdentifierSim(g.Metric, p.Metric)
	if metricSim < 0.45 {
		return 0.0
	}

	datasetSim := resultIdentifierSim(g.Dataset, p.Dataset)
	systemSim := 1.0
	if strings.TrimSpace(g.System) != "" || strings.TrimSpace(p.System) != "" {
		systemSim = resultIdentifierSim(g.System, p.System)
	}

	if (strings.TrimSpace(g.Dataset) != "" || strings.TrimSpace(p.Dataset) != "") && datasetSim < 0.40 {
		return 0.0
	}
	if strings.TrimSpace(g.System) != "" && strings.TrimSpace(p.System) != "" && systemSim < 0.35 {
		return 0.0
	}
	avg := (metricSim + datasetSim + systemSim) / 3.0
	if avg < 0.45 {
		return 0.0
	}
	return avg
}

type parsedEvalValue struct {
	num     float64
	hasNum  bool
	unit    string
	rawNorm string
}

func parseEvalValue(rawVal, rawUnit string) parsedEvalValue {
	clean := normalizeValueText(rawVal)
	clean = strings.ReplaceAll(clean, ",", "")
	clean = strings.NewReplacer("\u2212", "-", "\u2013", "-", "\u2014", "-").Replace(clean)

	out := parsedEvalValue{rawNorm: clean}
	m := evalNumUnitRE.FindStringSubmatch(clean)
	if len(m) != 3 {
		return out
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return out
	}
	out.num = f
	out.hasNum = true

	u := strings.TrimSpace(m[2])
	if u == "" {
		u = strings.TrimSpace(rawUnit)
	}
	out.unit = canonicalEvalUnit(u)
	return out
}

func canonicalEvalUnit(u string) string {
	u = strings.ToLower(strings.TrimSpace(u))
	u = strings.ReplaceAll(u, " ", "")
	u = strings.ReplaceAll(u, "\u00d7", "x")
	switch u {
	case "%", "pct", "percent", "percentage", "%pt", "%pts":
		return "%"
	case "sec", "second", "seconds":
		return "s"
	case "msec", "millisecond", "milliseconds":
		return "ms"
	case "times", "speedup":
		return "x"
	case "tflops", "tflops/s", "tflop/s":
		return "tflops/s"
	case "tok/s", "tokens/s", "tokens/sec":
		return "tok/s"
	default:
		return u
	}
}

func resultValuesMatch(gVal, gUnit, pVal, pUnit string) bool {
	gv := parseEvalValue(gVal, gUnit)
	pv := parseEvalValue(pVal, pUnit)
	if !gv.hasNum || !pv.hasNum {
		return gv.rawNorm != "" && gv.rawNorm == pv.rawNorm
	}

	if gv.unit == pv.unit {
		return evalFloatEqual(gv.num, pv.num)
	}

	if (gv.unit == "%" && pv.unit == "") || (pv.unit == "%" && gv.unit == "") {
		pctVal, plainVal := gv, pv
		if pv.unit == "%" {
			pctVal, plainVal = pv, gv
		}
		if plainVal.num > 0 && plainVal.num <= 1.0 && evalFloatEqual(pctVal.num, plainVal.num*100.0) {
			return true
		}
		// Allow plain > 1.0 when the model omitted '%' (e.g. "74.8%" vs "74.8"),
		// but never equate a 0..1 ratio like "0.4265" with "0.4265%".
		if plainVal.num > 1.0 && evalFloatEqual(pctVal.num, plainVal.num) {
			return true
		}
		return false
	}

	// Support ms <-> s time conversion.
	if gv.unit == "ms" && pv.unit == "s" {
		return evalFloatEqual(gv.num, pv.num*1000.0)
	}
	if gv.unit == "s" && pv.unit == "ms" {
		return evalFloatEqual(gv.num*1000.0, pv.num)
	}
	return false
}

func evalFloatEqual(a, b float64) bool {
	tol := 1e-4 * math.Max(1.0, math.Max(math.Abs(a), math.Abs(b)))
	return math.Abs(a-b) <= tol
}

var evalParenRE = regexp.MustCompile(`\([^)]*\)`)

func resultIdentifierSim(a, b string) float64 {
	na := normalizeKeyText(a)
	nb := normalizeKeyText(b)
	if na == "" && nb == "" {
		return 1.0
	}
	if na == "" || nb == "" {
		return 0.0
	}
	if na == nb {
		return 1.0
	}

	allA := tokenizeResultIdentifier(na)
	allB := tokenizeResultIdentifier(nb)
	if hasConflictingEvalNumbers(allA, allB) {
		return 0.0
	}

	simAll := tokenSliceF1(allA, allB)

	baseA := normalizeKeyText(evalParenRE.ReplaceAllString(na, " "))
	baseB := normalizeKeyText(evalParenRE.ReplaceAllString(nb, " "))
	simBase := 0.0
	if baseA != "" && baseB != "" {
		tokBaseA := tokenizeResultIdentifier(baseA)
		tokBaseB := tokenizeResultIdentifier(baseB)
		if !hasConflictingEvalNumbers(tokBaseA, tokBaseB) {
			simBase = tokenSliceF1(tokBaseA, tokBaseB)
		}
	}

	if simBase > simAll {
		return simBase
	}
	return simAll
}

func tokenizeResultIdentifier(s string) []string {
	s = strings.NewReplacer(
		"\u2013", "-",
		"\u2014", "-",
		"\u2212", "-",
		"r@", "recall@",
		"p@", "precision@",
	).Replace(strings.ToLower(s))

	var raw []string
	var cur strings.Builder
	var curKind int // 0=none, 1=alpha, 2=digit, 3=cjk
	flush := func() {
		if cur.Len() > 0 {
			raw = append(raw, cur.String())
			cur.Reset()
		}
		curKind = 0
	}

	for _, r := range s {
		switch {
		case isCJKRune(r):
			flush()
			raw = append(raw, string(r))
		case unicode.IsLetter(r):
			if curKind != 0 && curKind != 1 {
				flush()
			}
			cur.WriteRune(r)
			curKind = 1
		case unicode.IsDigit(r):
			if curKind != 0 && curKind != 2 {
				flush()
			}
			cur.WriteRune(r)
			curKind = 2
		default:
			flush()
		}
	}
	flush()

	stopwords := map[string]bool{
		"of": true, "on": true, "in": true, "the": true, "a": true, "an": true,
		"and": true, "for": true, "with": true, "to": true, "all": true,
	}
	filtered := make([]string, 0, len(raw))
	allCanon := make([]string, 0, len(raw))
	for _, tok := range raw {
		switch tok {
		case "acc":
			tok = "accuracy"
		case "avg", "ave":
			tok = "average"
		case "corr":
			tok = "correlation"
		case "sup":
			tok = "supervised"
		case "unsup":
			tok = "unsupervised"
		case "five":
			tok = "5"
		case "ten":
			tok = "10"
		case "our", "ours":
			continue
		}
		allCanon = append(allCanon, tok)
		if !stopwords[tok] {
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) > 0 {
		return filtered
	}
	return allCanon
}

func hasConflictingEvalNumbers(a, b []string) bool {
	numsA := map[string]bool{}
	numsB := map[string]bool{}
	isDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for _, r := range s {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	for _, t := range a {
		if isDigits(t) {
			numsA[t] = true
		}
	}
	for _, t := range b {
		if isDigits(t) {
			numsB[t] = true
		}
	}
	if len(numsA) == 0 || len(numsB) == 0 {
		return false
	}
	if len(numsA) != len(numsB) {
		return true
	}
	for n := range numsA {
		if !numsB[n] {
			return true
		}
	}
	return false
}

func tokenSliceF1(gt, pt []string) float64 {
	if len(gt) == 0 && len(pt) == 0 {
		return 1.0
	}
	if len(gt) == 0 || len(pt) == 0 {
		return 0.0
	}
	gCounts := make(map[string]int, len(gt))
	for _, t := range gt {
		gCounts[t]++
	}
	var overlap int
	for _, t := range pt {
		if gCounts[t] > 0 {
			overlap++
			gCounts[t]--
		}
	}
	if overlap == 0 {
		return 0.0
	}
	prec := float64(overlap) / float64(len(pt))
	rec := float64(overlap) / float64(len(gt))
	return 2 * prec * rec / (prec + rec)
}

func normalizeURL(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimRight(s, "/")
	return s
}

func normalizeKeyText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

func normalizeValueText(s string) string {
	s = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "")
	return s
}

func isCJKRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

func tokenizeWords(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if isCJKRune(r) {
			flush()
			tokens = append(tokens, string(r))
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func tokenF1(gold, got string) float64 {
	gt := tokenizeWords(gold)
	pt := tokenizeWords(got)
	if len(gt) == 0 && len(pt) == 0 {
		return 1.0
	}
	if len(gt) == 0 || len(pt) == 0 {
		return 0.0
	}
	gCounts := make(map[string]int, len(gt))
	for _, t := range gt {
		gCounts[t]++
	}
	var overlap int
	for _, t := range pt {
		if gCounts[t] > 0 {
			overlap++
			gCounts[t]--
		}
	}
	if overlap == 0 {
		return 0.0
	}
	prec := float64(overlap) / float64(len(pt))
	rec := float64(overlap) / float64(len(gt))
	return 2 * prec * rec / (prec + rec)
}

func softBipartiteF1[T any](gold, got []T, minSim float64, simFn func(T, T) float64) float64 {
	if len(gold) == 0 && len(got) == 0 {
		return 1.0
	}
	if len(gold) == 0 || len(got) == 0 {
		return 0.0
	}

	type pair struct {
		gi, pi int
		sim    float64
	}
	var cands []pair
	for gi, g := range gold {
		for pi, p := range got {
			sim := simFn(g, p)
			if sim >= minSim {
				cands = append(cands, pair{gi: gi, pi: pi, sim: sim})
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].sim != cands[j].sim {
			return cands[i].sim > cands[j].sim
		}
		if cands[i].gi != cands[j].gi {
			return cands[i].gi < cands[j].gi
		}
		return cands[i].pi < cands[j].pi
	})

	usedG := make([]bool, len(gold))
	usedP := make([]bool, len(got))
	var matchedWeight float64
	for _, c := range cands {
		if !usedG[c.gi] && !usedP[c.pi] {
			usedG[c.gi] = true
			usedP[c.pi] = true
			matchedWeight += c.sim
		}
	}
	if matchedWeight <= 0 {
		return 0.0
	}
	prec := matchedWeight / float64(len(got))
	rec := matchedWeight / float64(len(gold))
	return 2 * prec * rec / (prec + rec)
}

func scoreMethods(gold, got []extract.MethodItem) float64 {
	return softBipartiteF1(gold, got, 0.30, methodItemSimilarity)
}

func methodItemSimilarity(g, p extract.MethodItem) float64 {
	nameSim := resultIdentifierSim(g.Name, p.Name)
	if nameSim >= 0.45 {
		return nameSim
	}
	if strings.TrimSpace(g.Description) == "" || strings.TrimSpace(p.Description) == "" {
		return nameSim
	}
	descSim := contentTokenF1(g.Name+" "+g.Description, p.Name+" "+p.Description)
	scaledDesc := 0.6 * descSim
	if scaledDesc > nameSim {
		return scaledDesc
	}
	return nameSim
}

func scoreDatasets(gold, got []extract.DatasetItem) float64 {
	return softBipartiteF1(gold, got, 0.35, datasetItemSimilarity)
}

func datasetItemSimilarity(g, p extract.DatasetItem) float64 {
	gName := canonicalDatasetAlias(g.Name)
	pName := canonicalDatasetAlias(p.Name)
	nameSim := resultIdentifierSim(gName, pName)
	if nameSim < 0.50 {
		return 0.0
	}
	gRole := normalizeKeyText(g.Role)
	pRole := normalizeKeyText(p.Role)
	roleWeight := 1.0
	switch {
	case gRole == pRole || gRole == "" || pRole == "":
		roleWeight = 1.0
	case gRole == "both" || pRole == "both":
		roleWeight = 0.75
	default:
		roleWeight = 0.25
	}
	return nameSim * roleWeight
}

func canonicalDatasetAlias(raw string) string {
	low := normalizeKeyText(raw)
	switch low {
	case "mldr":
		return "multilongdoc"
	case "msmarco":
		return "ms-marco"
	default:
		return raw
	}
}

func scoreKeywords(gold, got []string) float64 {
	return softBipartiteF1(gold, got, 0.30, resultIdentifierSim)
}

func contentTokenF1(gold, got string) float64 {
	gt := filterStopwords(tokenizeWords(gold))
	pt := filterStopwords(tokenizeWords(got))
	return tokenSliceF1(gt, pt)
}

func filterStopwords(tokens []string) []string {
	sw := map[string]bool{
		"a": true, "an": true, "the": true, "and": true, "or": true,
		"of": true, "in": true, "on": true, "for": true, "to": true,
		"with": true, "by": true, "is": true, "are": true, "that": true,
		"we": true, "our": true, "using": true,
	}
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if !sw[t] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return tokens
	}
	return out
}

func fuzzySetF1(gold, got []string, threshold float64) float64 {
	return softBipartiteF1(gold, got, threshold, contentTokenF1)
}
