package pdftext

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	arxivLineRe = regexp.MustCompile(`(?i)\barxiv\s*:`)
	doiLineRe   = regexp.MustCompile(`(?i)\b(?:https?://(?:dx\.)?doi\.org/|doi:\s*|10\.[1-9]\d{3,}/)`)
	urlLineRe   = regexp.MustCompile(`(?i)\bhttps?://`)
	yearRe      = regexp.MustCompile(`\b(?:19|20)\d{2}\b`)

	// Explicit conference/journal/preprint header phrases.
	headerPhraseRe = regexp.MustCompile(`(?i)^(?:published as a conference paper|under review as|preprint\b|accepted (?:at|to|for)\b|to appear in\b|proceedings of\b|advances in neural information processing|ieee/cvf conference|ieee transactions on|acm transactions on|acm reference format|copyright\b|workshop on\b|journal of machine learning)`)

	// Standalone venue badges or journal metadata lines (usually short).
	venueBadgeRe = regexp.MustCompile(`(?i)^(?:iclr|icml|neurips|nips|cvpr|iccv|eccv|aaai|ijcai|acl|emnlp|naacl|eacl|coling|sigir|kdd|www|icde|vldb|sigmod|osdi|sosp|nsdi|eurosys|usenix|isca|micro|hpca|chi|uist|icra|iros|rss|corl|aistats|uai|colt|alt)\b`)

	// Journal/article type badges often rendered in a large display font above the title.
	articleBadgeRe = regexp.MustCompile(`(?i)^(?:research\s+article|original\s+article|review\s+article|brief\s+communication|technical\s+report|letter|article|review|perspective|commentary|editorial|open\s+access|preprint|accepted\s+manuscript|camera\s+ready)$`)

	// Standard section headings that should never be mistaken for the paper title.
	sectionHeadingRe = regexp.MustCompile(`(?i)^(?:abstract|keywords|index terms|(?:\d+\.?\s+)?introduction|acknowledg?ments?|references|bibliography)$`)

	// Running-header volume/issue/page strings.
	volIssueRe = regexp.MustCompile(`(?i)\b(?:vol\.|no\.|pp\.|issn|isbn)\b`)
)

// GuessTitle guesses the paper title from the first page by finding the
// first contiguous sequence of lines rendered at the largest font size,
// excluding running headers, conference/journal banners, and arXiv watermarks.
func GuessTitle(page Page) string {
	if len(page.Lines) == 0 {
		return ""
	}

	candidates := collectTitleCandidates(page, true)
	if len(candidates) == 0 {
		// Fall back to the full page if the top-region filter left nothing.
		candidates = collectTitleCandidates(page, false)
	}
	if len(candidates) == 0 {
		return ""
	}

	// Sort top-to-bottom (PDF bottom-up Y: larger Top comes first).
	hasCoords := hasYCoordinates(candidates)
	if hasCoords {
		sort.SliceStable(candidates, func(i, j int) bool {
			if math.Abs(candidates[i].Rect.Top-candidates[j].Rect.Top) > 1.5 {
				return candidates[i].Rect.Top > candidates[j].Rect.Top
			}
			return candidates[i].Rect.Left < candidates[j].Rect.Left
		})
	}

	// Locate the maximum font size among valid candidates.
	maxSize := 0.0
	for _, c := range candidates {
		if c.FontSize > maxSize {
			maxSize = c.FontSize
		}
	}
	if maxSize <= 0 {
		return ""
	}

	sizeTol := math.Max(0.8, maxSize*0.05)
	minTitleSize := maxSize - sizeTol

	// Find the first line matching maxSize and extend across consecutive lines
	// of the same size and tight vertical spacing.
	startIdx := -1
	for i, c := range candidates {
		if c.FontSize >= minTitleSize {
			startIdx = i
			break
		}
	}
	if startIdx < 0 {
		return ""
	}

	var selected []Line
	selected = append(selected, candidates[startIdx])
	prev := candidates[startIdx]

	for i := startIdx + 1; i < len(candidates); i++ {
		cur := candidates[i]
		if cur.FontSize < minTitleSize {
			// Stop as soon as font size drops cleanly below the title band.
			break
		}
		if hasCoords {
			// Check vertical gap between previous title line and current line.
			prevBottom := prev.Rect.Bottom
			if prevBottom == 0 {
				prevBottom = prev.Rect.Top - prev.FontSize
			}
			gap := prevBottom - cur.Rect.Top
			// Allow up to ~2.2x fontSize line spacing; larger gaps separate title from headings.
			if gap > math.Max(24.0, maxSize*2.2) {
				break
			}
		}
		if looksLikeAuthorOrAffiliation(cur.Text) {
			break
		}
		selected = append(selected, cur)
		prev = cur
		if len(selected) >= 6 {
			break
		}
	}

	title := joinTitleLines(selected)
	return NormalizeTitleText(title)
}

func collectTitleCandidates(page Page, upperOnly bool) []Line {
	var out []Line
	for _, l := range page.Lines {
		text := strings.TrimSpace(l.Text)
		if text == "" || l.FontSize <= 0 {
			continue
		}
		if isVerticalSpan(l.Rect, l.FontSize, text) {
			continue
		}
		if page.Height > 0 {
			// Exclude bottom 20% (footnotes, copyright, page numbers).
			if l.Rect.Top > 0 && l.Rect.Top < page.Height*0.20 {
				continue
			}
			// Prefer top 65% of page when searching for the title.
			if upperOnly && l.Rect.Top > 0 && l.Rect.Top < page.Height*0.35 {
				continue
			}
		}
		if isExcludedTitleLine(text, l, page) {
			continue
		}
		if countAlnumRunes(text) < 4 {
			continue
		}
		out = append(out, Line{
			Text:     text,
			FontSize: l.FontSize,
			FontName: l.FontName,
			Rect:     l.Rect,
		})
	}
	return out
}

func hasYCoordinates(lines []Line) bool {
	for _, l := range lines {
		if l.Rect.Top != 0 || l.Rect.Bottom != 0 {
			return true
		}
	}
	return false
}

func isExcludedTitleLine(text string, line Line, page Page) bool {
	if arxivLineRe.MatchString(text) || doiLineRe.MatchString(text) || urlLineRe.MatchString(text) {
		return true
	}
	if headerPhraseRe.MatchString(text) || articleBadgeRe.MatchString(text) || sectionHeadingRe.MatchString(text) {
		return true
	}
	if volIssueRe.MatchString(text) {
		return true
	}
	if strings.Contains(text, "@") {
		return true
	}
	if strings.Contains(text, "©") {
		return true
	}

	words := strings.Fields(text)
	if len(words) <= 6 && venueBadgeRe.MatchString(text) && (yearRe.MatchString(text) || len(words) <= 3) {
		return true
	}

	// Lines in the top 8% margin strip that look like running headers.
	if page.Height > 0 && line.Rect.Top > page.Height*0.92 {
		lower := strings.ToLower(text)
		if yearRe.MatchString(text) ||
			strings.Contains(lower, "proceedings") ||
			strings.Contains(lower, "conference") ||
			strings.Contains(lower, "transactions") ||
			strings.Contains(lower, "workshop") ||
			strings.Contains(lower, "preprint") ||
			strings.Contains(lower, "journal") ||
			venueBadgeRe.MatchString(text) {
			return true
		}
	}

	return false
}

func looksLikeAuthorOrAffiliation(text string) bool {
	if strings.Contains(text, "@") {
		return true
	}
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "department of ") ||
		strings.HasPrefix(lower, "school of ") ||
		strings.Contains(lower, "university") && strings.Contains(text, ",") {
		return true
	}
	return false
}

func countAlnumRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func joinTitleLines(lines []Line) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, l := range lines {
		part := strings.TrimSpace(l.Text)
		if part == "" {
			continue
		}
		if b.Len() == 0 {
			b.WriteString(part)
			continue
		}
		cur := b.String()
		// Join hyphenated word breaks without inserting an extra space,
		// unless the hyphen is surrounded by spaces (e.g. "Foo - \nBar").
		if strings.HasSuffix(cur, "-") && !strings.HasSuffix(cur, " -") && !strings.HasSuffix(cur, "--") {
			b.WriteString(part)
		} else {
			b.WriteByte(' ')
			b.WriteString(part)
		}
		_ = i
	}
	title := strings.TrimSpace(b.String())
	title = strings.TrimRight(title, "*†‡§¶∗⋆⋄")
	return strings.TrimSpace(title)
}

var (
	spaceBeforePunctRe = regexp.MustCompile(`\s+([:;,?!])`)
	multiSpaceRe       = regexp.MustCompile(`\s+`)
	dimTimesRe         = regexp.MustCompile(`^(\d+)X(\d+[A-Z]*)$`)
)

var titleMinorWords = map[string]bool{
	"a": true, "an": true, "and": true, "as": true, "at": true,
	"but": true, "by": true, "for": true, "from": true, "in": true,
	"into": true, "nor": true, "of": true, "on": true, "onto": true,
	"or": true, "over": true, "per": true, "the": true, "to": true,
	"up": true, "via": true, "vs": true, "with": true,
}

var titleAcronymCanonical = map[string]string{
	"AI": "AI", "ML": "ML", "DL": "DL", "RL": "RL", "NLP": "NLP", "CV": "CV",
	"LLM": "LLM", "LLMS": "LLMs", "VLM": "VLM", "VLMS": "VLMs",
	"VIT": "ViT", "VITS": "ViTs", "CLIP": "CLIP", "MAE": "MAE", "RAG": "RAG",
	"BERT": "BERT", "GPT": "GPT", "T5": "T5", "PALM": "PaLM",
	"ROBERTA": "RoBERTa", "DEBERTA": "DeBERTa", "LLAMA": "LLaMA",
	"CNN": "CNN", "CNNS": "CNNs", "RNN": "RNN", "RNNS": "RNNs",
	"LSTM": "LSTM", "GRU": "GRU", "GAN": "GAN", "GANS": "GANs",
	"VAE": "VAE", "VAES": "VAEs", "GNN": "GNN", "GNNS": "GNNs",
	"GCN": "GCN", "MLP": "MLP", "SGD": "SGD", "ADAM": "Adam",
	"NER": "NER", "QA": "QA", "VQA": "VQA", "OCR": "OCR", "ASR": "ASR", "TTS": "TTS",
	"MT": "MT", "NMT": "NMT", "SMT": "SMT", "BLEU": "BLEU", "ROUGE": "ROUGE",
	"GPU": "GPU", "GPUS": "GPUs", "CPU": "CPU", "CPUS": "CPUs",
	"TPU": "TPU", "TPUS": "TPUs", "CUDA": "CUDA",
	"API": "API", "APIS": "APIs", "HTTP": "HTTP", "HTTPS": "HTTPS",
	"URL": "URL", "SQL": "SQL", "JSON": "JSON", "XML": "XML", "HTML": "HTML",
	"CSS": "CSS", "PDF": "PDF", "XMP": "XMP", "DOI": "DOI", "WASM": "WASM",
	"RGB": "RGB", "RGBD": "RGBD", "IOU": "IoU", "MAP": "mAP", "FID": "FID",
	"AUC": "AUC", "ROC": "ROC", "KL": "KL", "ELBO": "ELBO", "MCMC": "MCMC",
	"PCA": "PCA", "SVM": "SVM", "KNN": "KNN", "CRF": "CRF", "HMM": "HMM",
	"MDP": "MDP", "PPO": "PPO", "DPO": "DPO", "RLHF": "RLHF", "SFT": "SFT",
	"LORA": "LoRA", "QLORA": "QLoRA", "MOE": "MoE", "SMOE": "SMoE",
	"FP16": "FP16", "BF16": "BF16", "INT8": "INT8", "INT4": "INT4",
	"ICLR": "ICLR", "ICML": "ICML", "NEURIPS": "NeurIPS", "NIPS": "NIPS",
	"CVPR": "CVPR", "ICCV": "ICCV", "ECCV": "ECCV", "ACL": "ACL",
	"EMNLP": "EMNLP", "NAACL": "NAACL", "AAAI": "AAAI", "IJCAI": "IJCAI",
	"IEEE": "IEEE", "ACM": "ACM", "SIAM": "SIAM",
	"DNA": "DNA", "RNA": "RNA", "MRNA": "mRNA", "MRI": "MRI", "CT": "CT",
	"PET": "PET", "EEG": "EEG", "ECG": "ECG", "COVID": "COVID",
	"USA": "USA", "UK": "UK", "EU": "EU", "MIT": "MIT", "FAIR": "FAIR",
	"CIFAR": "CIFAR", "MNIST": "MNIST", "GLUE": "GLUE", "SQUAD": "SQuAD",
	"WMT": "WMT", "YOLO": "YOLO", "IMAGENET": "ImageNet",
	"RESNET": "ResNet", "MOBILENET": "MobileNet", "MOBILENETV2": "MobileNetV2",
	"DENSENET": "DenseNet", "SEQ2SEQ": "Seq2Seq",
	"ARXIV": "arXiv", "BIORXIV": "bioRxiv", "MEDRXIV": "medRxiv",
	"GITHUB": "GitHub", "PYTORCH": "PyTorch", "TENSORFLOW": "TensorFlow",
	"OPENAI": "OpenAI", "DEEPMIND": "DeepMind", "OPENREVIEW": "OpenReview",
	"II": "II", "III": "III", "IV": "IV", "VI": "VI", "VII": "VII", "VIII": "VIII", "IX": "IX",
}

// NormalizeTitleText cleans PDF extraction artifacts in paper titles (ligatures,
// space before colon/punctuation, letter-spaced runs, and ALL-CAPS casing while
// preserving technical acronyms).
func NormalizeTitleText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Replace Unicode presentation-form ligatures.
	s = strings.NewReplacer(
		"\ufb00", "ff",
		"\ufb01", "fi",
		"\ufb02", "fl",
		"\ufb03", "ffi",
		"\ufb04", "ffl",
	).Replace(s)

	s = multiSpaceRe.ReplaceAllString(s, " ")
	s = repairLetterSpacedTokens(s)
	s = spaceBeforePunctRe.ReplaceAllString(s, "$1")
	if isAllCapsTitle(s) {
		s = normalizeAllCapsTitle(s)
	}
	return strings.TrimSpace(s)
}

func repairLetterSpacedTokens(s string) string {
	tokens := strings.Fields(s)
	if len(tokens) < 3 {
		return s
	}
	isSingleUpper := func(tok string) bool {
		return len(tok) == 1 && tok[0] >= 'A' && tok[0] <= 'Z'
	}
	isSingleUpperWithPunct := func(tok string) bool {
		return len(tok) == 2 && tok[0] >= 'A' && tok[0] <= 'Z' && strings.ContainsRune(":;,?!", rune(tok[1]))
	}
	var out []string
	i := 0
	for i < len(tokens) {
		if isSingleUpper(tokens[i]) {
			j := i + 1
			for j < len(tokens) && isSingleUpper(tokens[j]) {
				j++
			}
			if j < len(tokens) && j-i >= 2 && isSingleUpperWithPunct(tokens[j]) {
				j++
			}
			if j-i >= 3 {
				out = append(out, strings.Join(tokens[i:j], ""))
				i = j
				continue
			}
		}
		out = append(out, tokens[i])
		i++
	}
	return strings.Join(out, " ")
}

func isAllCapsTitle(s string) bool {
	upper, lower, caseless, alphaWords := 0, 0, 0, 0
	for _, w := range strings.Fields(s) {
		hasAlpha := false
		for _, r := range w {
			if unicode.IsLetter(r) {
				hasAlpha = true
				if unicode.IsUpper(r) {
					upper++
				} else if unicode.IsLower(r) {
					lower++
				} else {
					caseless++
				}
			}
		}
		if hasAlpha {
			alphaWords++
		}
	}
	if caseless > 0 {
		return false
	}
	if upper < 8 {
		return false
	}
	if lower > 1 || upper < lower*10 {
		return false
	}
	return alphaWords >= 3 || (alphaWords >= 2 && upper >= 10)
}

func normalizeAllCapsTitle(s string) string {
	words := strings.Fields(s)
	out := make([]string, len(words))
	afterColonOrDash := true

	for i, w := range words {
		isLast := i == len(words)-1
		lead, core, trail := splitWordPunct(w)
		if core == "" {
			out[i] = w
			afterColonOrDash = w == "-" || w == "–" || w == "—" || strings.HasSuffix(w, ":")
			continue
		}
		out[i] = lead + titleCaseCoreToken(core, i == 0 || afterColonOrDash, isLast) + trail
		afterColonOrDash = strings.HasSuffix(trail, ":") || strings.HasSuffix(trail, "—") || strings.HasSuffix(trail, "–")
	}
	return strings.Join(out, " ")
}

func splitWordPunct(w string) (lead, core, trail string) {
	runes := []rune(w)
	start := 0
	for start < len(runes) && !unicode.IsLetter(runes[start]) && !unicode.IsDigit(runes[start]) {
		start++
	}
	end := len(runes)
	for end > start && !unicode.IsLetter(runes[end-1]) && !unicode.IsDigit(runes[end-1]) {
		end--
	}
	return string(runes[:start]), string(runes[start:end]), string(runes[end:])
}

func titleCaseCoreToken(core string, forceCap, isLast bool) string {
	upper := strings.ToUpper(core)
	if canon, ok := titleAcronymCanonical[upper]; ok {
		return canon
	}
	if m := dimTimesRe.FindStringSubmatch(upper); m != nil {
		return m[1] + "x" + m[2]
	}
	if strings.Contains(core, "-") {
		parts := strings.Split(core, "-")
		res := make([]string, len(parts))
		for idx, p := range parts {
			if p == "" {
				continue
			}
			// Keep lowercase in patterns like "1-BIT" -> "1-bit".
			if idx > 0 && isAllDigits(parts[idx-1]) && strings.EqualFold(p, "BIT") {
				res[idx] = "bit"
				continue
			}
			partForceCap := (idx == 0 && forceCap) || (idx == len(parts)-1 && isLast)
			res[idx] = titleCaseSimplePart(p, partForceCap || (idx > 0 && !titleMinorWords[strings.ToLower(p)]))
		}
		return strings.Join(res, "-")
	}
	if strings.Contains(core, "/") {
		parts := strings.Split(core, "/")
		for idx, p := range parts {
			parts[idx] = titleCaseSimplePart(p, true)
		}
		return strings.Join(parts, "/")
	}
	return titleCaseSimplePart(core, forceCap || isLast)
}

func titleCaseSimplePart(part string, forceCap bool) string {
	for _, r := range part {
		if unicode.IsLetter(r) && !unicode.IsUpper(r) && !unicode.IsLower(r) {
			return part
		}
	}
	upper := strings.ToUpper(part)
	if canon, ok := titleAcronymCanonical[upper]; ok {
		return canon
	}
	if m := dimTimesRe.FindStringSubmatch(upper); m != nil {
		return m[1] + "x" + m[2]
	}
	if isLikelyAcronymToken(upper) {
		return upper
	}
	lower := strings.ToLower(part)
	if !forceCap && titleMinorWords[lower] {
		return lower
	}
	runes := []rune(lower)
	for idx, r := range runes {
		if unicode.IsLetter(r) {
			runes[idx] = unicode.ToUpper(r)
			break
		}
	}
	return string(runes)
}

func isLikelyAcronymToken(upper string) bool {
	if len(upper) < 2 || len(upper) > 5 {
		return false
	}
	hasDigit := false
	hasLetter := false
	hasVowel := false
	for _, r := range upper {
		if r >= '0' && r <= '9' {
			hasDigit = true
			continue
		}
		if r < 'A' || r > 'Z' {
			return false
		}
		hasLetter = true
		switch r {
		case 'A', 'E', 'I', 'O', 'U', 'Y':
			hasVowel = true
		}
	}
	if !hasLetter {
		return false
	}
	if hasDigit {
		return true
	}
	if hasVowel {
		return false
	}
	switch upper {
	case "VS", "MR", "MS", "DR", "ST", "ND", "RD", "TH", "PH":
		return false
	}
	return true
}

func isAllDigits(s string) bool {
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
