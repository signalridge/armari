package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	// DefaultPaperTimeout is the default per-paper extraction timeout.
	DefaultPaperTimeout = 300 * time.Second

	// DefaultRetryBackoff is the backoff before retrying a paper on a transient error.
	DefaultRetryBackoff = 5 * time.Second
)

// EvalOptions controls how the extraction baseline harness executes.
type EvalOptions struct {
	Provider         string // "replay" (default, offline httptest), "opencodego", "ollama", "openai", "openai-compatible", "anthropic", "gemini"
	Preset           string // optional openai-compatible preset (e.g. "opencodego")
	BaseURL          string
	Model            string
	APIKey           string
	Limit            int
	PaperTimeout     time.Duration // per-paper extraction timeout (<= 0 defaults to DefaultPaperTimeout)
	RetryBackoff     time.Duration // wait before single transient-error retry (<= 0 defaults to DefaultRetryBackoff)
	AllowNonLoopback bool          // permit non-loopback endpoints for ollama/openai-compatible
	JSONOutPath      string        // optional path to flush incremental partial results after each paper
	Resume           bool          // skip papers already succeeded in JSONOutPath
}

func (o EvalOptions) effectivePaperTimeout() time.Duration {
	if o.PaperTimeout > 0 {
		return o.PaperTimeout
	}
	return DefaultPaperTimeout
}

func (o EvalOptions) effectiveRetryBackoff() time.Duration {
	if o.RetryBackoff > 0 {
		return o.RetryBackoff
	}
	return DefaultRetryBackoff
}

// FieldMetrics holds average accuracy/F1 for a single paper_card field across papers.
type FieldMetrics struct {
	Field     string  `json:"field"`
	Evaluated int     `json:"evaluated"`
	Score     float64 `json:"score"` // [0, 1] accuracy or F1
}

// EvidenceDistribution reports counts and proportions of the four §10.4 check levels.
type EvidenceDistribution struct {
	Total           int     `json:"total"`
	NoQuote         int     `json:"noQuote"`
	QuoteFound      int     `json:"quoteFound"`
	ValueInQuote    int     `json:"valueInQuote"`
	Confirmed       int     `json:"confirmed"`
	NoQuotePct      float64 `json:"noQuotePct"`
	QuoteFoundPct   float64 `json:"quoteFoundPct"`
	ValueInQuotePct float64 `json:"valueInQuotePct"`
	ConfirmedPct    float64 `json:"confirmedPct"`
}

// PaperEvalResult summarizes extraction accuracy and evidence counts for one paper.
type PaperEvalResult struct {
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Error         string             `json:"error,omitempty"`
	FieldScores   map[string]float64 `json:"fieldScores,omitempty"`
	MeanScore     float64            `json:"meanScore"`
	EvidenceCount int                `json:"evidenceCount"`
	ResultChecks  map[string]int     `json:"resultChecks,omitempty"`
	AllChecks     map[string]int     `json:"allChecks,omitempty"`
	DurationMS    int64              `json:"durationMs"`
	ExtractedCard *extract.PaperCard `json:"extractedCard,omitempty"`
	Evidence      []extract.Evidence `json:"evidence,omitempty"`
}

// EvalReport is the §10.7 baseline report across all annotated papers.
type EvalReport struct {
	TimestampUTC    string               `json:"timestampUtc"`
	Provider        string               `json:"provider"`
	Model           string               `json:"model"`
	Papers          int                  `json:"papers"`
	SucceededPapers int                  `json:"succeededPapers"`
	FailedPapers    int                  `json:"failedPapers"`
	MacroAccuracy   float64              `json:"macroAccuracy"`
	TotalDurationMS int64                `json:"totalDurationMs"`
	MeanDurationMS  float64              `json:"meanDurationMs"`
	Fields          []FieldMetrics       `json:"fields"`
	EvidenceAll     EvidenceDistribution `json:"evidenceAll"`
	EvidenceResults EvidenceDistribution `json:"evidenceResults"`
	Results         []PaperEvalResult    `json:"results"`
}

var fieldOrder = []string{
	"tldr",
	"paper_type",
	"research_problem",
	"contributions",
	"methods",
	"datasets",
	"results",
	"limitations",
	"future_work",
	"code_url",
	"keywords",
}

// EvaluateDataset runs all papers in ds through extract.Service and scores
// field-level accuracy plus evidence check distributions (§10.7).
func EvaluateDataset(ctx context.Context, ds *Dataset, opts EvalOptions) (*EvalReport, error) {
	if ds == nil || len(ds.Papers) == 0 {
		return nil, fmt.Errorf("eval/extract: dataset is empty")
	}

	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider == "" {
		provider = "replay"
	}

	jsonOutPath := strings.TrimSpace(opts.JSONOutPath)
	if opts.Resume && jsonOutPath == "" {
		return nil, fmt.Errorf("eval/extract: -resume requires -json-out")
	}

	paperTimeout := opts.effectivePaperTimeout()
	retryBackoff := opts.effectiveRetryBackoff()

	tmpDir, err := os.MkdirTemp("", "armari-eval-extract-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	db, err := store.Open(ctx, tmpDir, store.Options{})
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer db.Close()

	svc, err := extract.NewService(db, extract.ServiceConfig{
		ContextWithPaper: func(c context.Context, paperID string, isPrivate bool) context.Context {
			return privacy.WithRequestMeta(c, privacy.RequestMeta{
				Kind:    privacy.KindLLM,
				PaperID: paperID,
				Private: isPrivate,
				Source:  "eval-extract",
			})
		},
	})
	if err != nil {
		return nil, fmt.Errorf("new extract service: %w", err)
	}
	if err := svc.EnsureBuiltinSchemas(ctx); err != nil {
		return nil, fmt.Errorf("ensure builtin schemas: %w", err)
	}

	papers := ds.Papers
	if opts.Limit > 0 && opts.Limit < len(papers) {
		papers = papers[:opts.Limit]
	}

	var currentPayload atomic.Value
	var replaySrv *httptest.Server
	if provider == "replay" {
		replaySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"model": defaultReplayModel(opts.Model),
				"message": map[string]string{
					"role":    "assistant",
					"content": currentPayload.Load().(string),
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer replaySrv.Close()
	}

	client, modelName, err := buildLLMClient(provider, opts, replaySrv)
	if err != nil {
		return nil, err
	}

	byID := make(map[string]PaperEvalResult, len(papers))
	if opts.Resume {
		if err := loadResumableResults(jsonOutPath, provider, modelName, byID); err != nil {
			return nil, err
		}
	}

	for i, p := range papers {
		if opts.Resume {
			if prev, ok := byID[p.ID]; ok && strings.TrimSpace(prev.Error) == "" {
				if provider != "replay" {
					fmt.Fprintf(os.Stderr, "[extract %d/%d] %s: skipped (already succeeded in %s)\n", i+1, len(papers), p.ID, jsonOutPath)
				}
				continue
			}
		}

		if ctx.Err() != nil {
			rep := buildEvalReport(provider, modelName, papers, byID)
			if jsonOutPath != "" {
				_ = writeEvalReportAtomic(jsonOutPath, rep)
			}
			return rep, ctx.Err()
		}

		res := evaluateSinglePaper(ctx, db, svc, client, provider, &currentPayload, i, len(papers), p, paperTimeout, retryBackoff)
		byID[p.ID] = res

		if jsonOutPath != "" {
			partial := buildEvalReport(provider, modelName, papers, byID)
			if wErr := writeEvalReportAtomic(jsonOutPath, partial); wErr != nil {
				return nil, fmt.Errorf("eval/extract: write partial json %s: %w", jsonOutPath, wErr)
			}
		}
	}

	rep := buildEvalReport(provider, modelName, papers, byID)
	if jsonOutPath != "" {
		if err := writeEvalReportAtomic(jsonOutPath, rep); err != nil {
			return nil, fmt.Errorf("eval/extract: write json %s: %w", jsonOutPath, err)
		}
	}
	return rep, nil
}

func loadResumableResults(path, provider, modelName string, dst map[string]PaperEvalResult) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("eval/extract: read resume json %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var existing EvalReport
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("eval/extract: parse resume json %s: %w", path, err)
	}
	if existing.Provider != "" && !strings.EqualFold(existing.Provider, provider) {
		return fmt.Errorf("eval/extract: resume file %s has provider %q, want %q", path, existing.Provider, provider)
	}
	if existing.Model != "" && existing.Model != modelName {
		return fmt.Errorf("eval/extract: resume file %s has model %q, want %q", path, existing.Model, modelName)
	}
	for _, r := range existing.Results {
		if strings.TrimSpace(r.ID) != "" {
			dst[r.ID] = r
		}
	}
	return nil
}

func writeEvalReportAtomic(path string, rep *EvalReport) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".eval-extract-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func evaluateSinglePaper(
	ctx context.Context,
	db *store.DB,
	svc *extract.Service,
	client llm.LLM,
	provider string,
	currentPayload *atomic.Value,
	idx, total int,
	p AnnotatedPaper,
	paperTimeout, retryBackoff time.Duration,
) PaperEvalResult {
	paperID, err := SeedPaperIntoStore(ctx, db, int64(idx+1), p)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[extract %d/%d] %s: seed error: %v\n", idx+1, total, p.ID, err)
		return PaperEvalResult{
			ID:    p.ID,
			Title: p.Title,
			Error: err.Error(),
		}
	}

	if provider == "replay" {
		payload := p.OfflineLLMResponse
		if len(payload) == 0 {
			oracle, oErr := OracleResponse(p)
			if oErr != nil {
				return PaperEvalResult{
					ID:    p.ID,
					Title: p.Title,
					Error: fmt.Sprintf("replay mode: %v", oErr),
				}
			}
			payload = oracle
		}
		currentPayload.Store(string(payload))
	}

	view, durMS, err := extractPaperWithRetry(ctx, svc, paperID, client, paperTimeout, retryBackoff, idx, total, p.ID, provider != "replay")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[extract %d/%d] %s: FAILED (%d ms): %v\n", idx+1, total, p.ID, durMS, err)
		return PaperEvalResult{
			ID:         p.ID,
			Title:      p.Title,
			Error:      err.Error(),
			DurationMS: durMS,
		}
	}
	if provider != "replay" {
		fmt.Fprintf(os.Stderr, "[extract %d/%d] %s: %d ms\n", idx+1, total, p.ID, durMS)
	}

	gotCard := extract.PaperCard{}
	if view.Card != nil {
		gotCard = *view.Card
	}
	scores := scorePaperCard(p.Gold, gotCard)

	var paperSum float64
	for _, f := range fieldOrder {
		paperSum += scores[f]
	}

	allChecks, resultChecks := summarizeEvidenceChecks(view.Evidence)

	evCopy := append([]extract.Evidence(nil), view.Evidence...)
	return PaperEvalResult{
		ID:            p.ID,
		Title:         p.Title,
		FieldScores:   scores,
		MeanScore:     paperSum / float64(len(fieldOrder)),
		EvidenceCount: len(view.Evidence),
		ResultChecks:  resultChecks,
		AllChecks:     allChecks,
		DurationMS:    durMS,
		ExtractedCard: &gotCard,
		Evidence:      evCopy,
	}
}

// RescoreReport re-evaluates a previously saved EvalReport JSON offline against ds
// using the current card scorer and VerifyEvidence rules (with zero LLM calls).
func RescoreReport(ds *Dataset, savedPath, jsonOutPath string) (*EvalReport, error) {
	if ds == nil || len(ds.Papers) == 0 {
		return nil, fmt.Errorf("eval/extract: dataset is empty")
	}
	raw, err := os.ReadFile(strings.TrimSpace(savedPath))
	if err != nil {
		return nil, fmt.Errorf("eval/extract: read saved report %s: %w", savedPath, err)
	}
	var saved EvalReport
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, fmt.Errorf("eval/extract: parse saved report %s: %w", savedPath, err)
	}

	paperByID := make(map[string]AnnotatedPaper, len(ds.Papers))
	for _, p := range ds.Papers {
		paperByID[p.ID] = p
	}

	byID := make(map[string]PaperEvalResult, len(saved.Results))
	orderedPapers := make([]AnnotatedPaper, 0, len(saved.Results))
	var succeededWithoutCard, hasRescorable int

	for _, prev := range saved.Results {
		p, ok := paperByID[prev.ID]
		if !ok {
			p = AnnotatedPaper{ID: prev.ID, Title: prev.Title}
		}
		orderedPapers = append(orderedPapers, p)

		if strings.TrimSpace(prev.Error) != "" {
			byID[prev.ID] = prev
			continue
		}
		if prev.ExtractedCard == nil {
			succeededWithoutCard++
			byID[prev.ID] = prev
			continue
		}
		hasRescorable++

		gotCard := *prev.ExtractedCard
		prevEv := prev.Evidence
		if gotCard.CodeURL != "" {
			// Apply the production output guard so rescoring reflects it.
			data := map[string]any{"code_url": gotCard.CodeURL}
			raw := make([]extract.RawEvidence, 0, len(prevEv))
			for _, ev := range prevEv {
				raw = append(raw, extract.RawEvidence{Path: ev.Path, Quote: ev.Quote})
			}
			if _, drops := extract.ApplyOutputGuards(data, raw, chunkInputs(p.Chunks)); len(drops) > 0 {
				gotCard.CodeURL = ""
				kept := make([]extract.Evidence, 0, len(prevEv))
				for _, ev := range prevEv {
					if ev.Path != "code_url" {
						kept = append(kept, ev)
					}
				}
				prevEv = kept
			}
		}
		scores := scorePaperCard(p.Gold, gotCard)
		var paperSum float64
		for _, f := range fieldOrder {
			paperSum += scores[f]
		}

		rescoredEv := rescoreEvidence(gotCard, prevEv, p.Chunks)
		allChecks, resultChecks := summarizeEvidenceChecks(rescoredEv)

		byID[prev.ID] = PaperEvalResult{
			ID:            prev.ID,
			Title:         prev.Title,
			FieldScores:   scores,
			MeanScore:     paperSum / float64(len(fieldOrder)),
			EvidenceCount: len(rescoredEv),
			ResultChecks:  resultChecks,
			AllChecks:     allChecks,
			DurationMS:    prev.DurationMS,
			ExtractedCard: &gotCard,
			Evidence:      rescoredEv,
		}
	}

	if hasRescorable == 0 && succeededWithoutCard > 0 {
		return nil, fmt.Errorf("eval/extract: saved report %s contains %d succeeded papers without extractedCard/evidence payloads; re-run extraction to persist raw cards before offline rescoring", savedPath, succeededWithoutCard)
	}

	rep := buildEvalReport(saved.Provider, saved.Model, orderedPapers, byID)
	if strings.TrimSpace(jsonOutPath) != "" {
		if err := writeEvalReportAtomic(jsonOutPath, rep); err != nil {
			return nil, fmt.Errorf("eval/extract: write rescored json %s: %w", jsonOutPath, err)
		}
	}
	return rep, nil
}

func chunkInputs(rawChunks []AnnotatedChunk) []extract.ChunkInput {
	chunks := make([]extract.ChunkInput, len(rawChunks))
	for i, c := range rawChunks {
		ps, pe := c.PageStart, c.PageEnd
		chunks[i] = extract.ChunkInput{
			SectionPath: c.SectionPath,
			Ordinal:     i,
			Text:        c.Text,
			PageStart:   &ps,
			PageEnd:     &pe,
		}
	}
	return chunks
}

func rescoreEvidence(card extract.PaperCard, existing []extract.Evidence, rawChunks []AnnotatedChunk) []extract.Evidence {
	rawBytes, err := json.Marshal(card)
	if err != nil {
		return existing
	}
	var data map[string]any
	if err := json.Unmarshal(rawBytes, &data); err != nil {
		return existing
	}

	rawEv := make([]extract.RawEvidence, 0, len(existing))
	confirmedPaths := make(map[string]bool)
	for _, ev := range existing {
		rawEv = append(rawEv, extract.RawEvidence{Path: ev.Path, Quote: ev.Quote})
		if ev.Check == extract.CheckConfirmed {
			confirmedPaths[ev.Path] = true
		}
	}

	chunks := chunkInputs(rawChunks)

	verified := extract.VerifyEvidence(data, rawEv, chunks)
	for i := range verified {
		if confirmedPaths[verified[i].Path] {
			verified[i].Check = extract.CheckConfirmed
		}
	}
	return verified
}

func extractPaperWithRetry(
	ctx context.Context,
	svc *extract.Service,
	paperID string,
	client llm.LLM,
	paperTimeout, retryBackoff time.Duration,
	idx, total int,
	paperLabel string,
	logProgress bool,
) (*extract.ExtractionView, int64, error) {
	const maxAttempts = 2
	var totalDur time.Duration
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, totalDur.Milliseconds(), ctx.Err()
		}
		t0 := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, paperTimeout)
		view, err := svc.ExtractPaper(attemptCtx, paperID, extract.BuiltinPaperCardSchemaID, client, extract.ExtractOptions{Force: true})
		cancel()
		totalDur += time.Since(t0)
		if err == nil {
			return view, totalDur.Milliseconds(), nil
		}
		lastErr = err
		if attempt == maxAttempts || ctx.Err() != nil || !isTransientExtractError(err) {
			break
		}
		if logProgress {
			fmt.Fprintf(os.Stderr, "[extract %d/%d] %s: attempt %d failed (transient: %v), retrying in %s\n",
				idx+1, total, paperLabel, attempt, err, retryBackoff)
		}
		timer := time.NewTimer(retryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, totalDur.Milliseconds(), ctx.Err()
		case <-timer.C:
		}
	}
	return nil, totalDur.Milliseconds(), lastErr
}

func isTransientExtractError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return llm.ClassifyError(err) == llm.ClassTransient
}

func buildEvalReport(provider, modelName string, papers []AnnotatedPaper, byID map[string]PaperEvalResult) *EvalReport {
	fieldSums := make(map[string]float64, len(fieldOrder))
	allCheckTotals := map[string]int{}
	resultCheckTotals := map[string]int{}
	results := make([]PaperEvalResult, 0, len(byID))
	var totalDurMS int64
	var succeeded, failed int

	for _, p := range papers {
		res, ok := byID[p.ID]
		if !ok {
			continue
		}
		results = append(results, res)
		totalDurMS += res.DurationMS
		if strings.TrimSpace(res.Error) != "" {
			failed++
			continue
		}
		succeeded++
		for _, f := range fieldOrder {
			fieldSums[f] += res.FieldScores[f]
		}
		for k, v := range res.AllChecks {
			allCheckTotals[k] += v
		}
		for k, v := range res.ResultChecks {
			resultCheckTotals[k] += v
		}
	}

	fields := make([]FieldMetrics, 0, len(fieldOrder))
	var macroSum float64
	for _, f := range fieldOrder {
		var avg float64
		if succeeded > 0 {
			avg = fieldSums[f] / float64(succeeded)
		}
		macroSum += avg
		fields = append(fields, FieldMetrics{
			Field:     f,
			Evaluated: succeeded,
			Score:     avg,
		})
	}

	var macroAcc float64
	if succeeded > 0 {
		macroAcc = macroSum / float64(len(fieldOrder))
	}
	var meanDur float64
	if len(results) > 0 {
		meanDur = float64(totalDurMS) / float64(len(results))
	}

	return &EvalReport{
		TimestampUTC:    time.Now().UTC().Format(time.RFC3339),
		Provider:        provider,
		Model:           modelName,
		Papers:          len(results),
		SucceededPapers: succeeded,
		FailedPapers:    failed,
		MacroAccuracy:   macroAcc,
		TotalDurationMS: totalDurMS,
		MeanDurationMS:  meanDur,
		Fields:          fields,
		EvidenceAll:     summarizeEvidenceDist(allCheckTotals),
		EvidenceResults: summarizeEvidenceDist(resultCheckTotals),
		Results:         results,
	}
}

func resolveAPIKey(provider, explicit string) string {
	if key := strings.TrimSpace(explicit); key != "" {
		return key
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "opencodego", "opencode-go":
		if v := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")); v != "" {
			return v
		}
		return strings.TrimSpace(os.Getenv("OPENCODE_GO_API_KEY"))
	case "openai":
		return strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	case "openai-compatible":
		if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
			return v
		}
		return strings.TrimSpace(os.Getenv("OPENCODE_API_KEY"))
	case "anthropic":
		return strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	case "gemini":
		return strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	default:
		return ""
	}
}

func defaultReplayModel(m string) string {
	if strings.TrimSpace(m) != "" {
		return strings.TrimSpace(m)
	}
	return "replay/synthetic-fixture"
}

func evalCheckRank(check string) int {
	switch check {
	case extract.CheckConfirmed:
		return 4
	case extract.CheckValueInQuote:
		return 3
	case extract.CheckQuoteFound:
		return 2
	case extract.CheckNoQuote:
		return 1
	default:
		return 0
	}
}

func summarizeEvidenceChecks(evidence []extract.Evidence) (allChecks, resultChecks map[string]int) {
	allChecks = map[string]int{}
	resultChecks = map[string]int{}
	perResultBest := map[string]string{}
	for _, ev := range evidence {
		allChecks[ev.Check]++
		if !strings.HasPrefix(ev.Path, "results[") {
			continue
		}
		itemKey := ev.Path
		if pp, err := extract.ParsePath(ev.Path); err == nil && pp.HasKey {
			itemKey = extract.FormatKeyPath(pp.Field, pp.Key, "")
		} else if dot := strings.IndexByte(itemKey, '.'); dot >= 0 {
			itemKey = itemKey[:dot]
		}
		if prev, ok := perResultBest[itemKey]; !ok || evalCheckRank(ev.Check) > evalCheckRank(prev) {
			perResultBest[itemKey] = ev.Check
		}
	}
	for _, chk := range perResultBest {
		resultChecks[chk]++
	}
	return allChecks, resultChecks
}

func buildEvalPrivacyChecker(endpointURL string, confirmNonLoopback bool) (privacy.Checker, error) {
	policy := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	trimmed := strings.TrimSpace(endpointURL)
	if trimmed != "" && !isLoopbackURL(trimmed) && confirmNonLoopback {
		u, err := url.Parse(trimmed)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid non-loopback endpoint URL %q", trimmed)
		}
		if err := policy.ConfirmNonLoopback(privacy.KindLLM, u.Scheme+"://"+u.Host); err != nil {
			return nil, fmt.Errorf("confirm non-loopback endpoint: %w", err)
		}
	}
	return privacy.NewManager(policy), nil
}

func buildLLMClient(provider string, opts EvalOptions, replaySrv *httptest.Server) (llm.LLM, string, error) {
	paperTimeout := opts.effectivePaperTimeout()
	switch provider {
	case "replay":
		model := defaultReplayModel(opts.Model)
		privMgr, err := buildEvalPrivacyChecker(replaySrv.URL, false)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider: "ollama",
			BaseURL:  replaySrv.URL,
			Model:    model,
			Privacy:  privMgr,
			Timeout:  paperTimeout,
		})
		return c, model, err
	case "opencodego", "opencode-go":
		model := strings.TrimSpace(opts.Model)
		if model == "" {
			model = "deepseek-v4.1-flash"
		}
		defaultBase := config.DefaultLLMBaseURL("openai-compatible", "opencodego")
		baseURL := strings.TrimSpace(opts.BaseURL)
		if baseURL == "" {
			baseURL = defaultBase
		}
		var secrets llm.SecretProvider
		var secretRef string
		if key := resolveAPIKey("opencodego", opts.APIKey); key != "" {
			secretRef = "opencodego-eval"
			secrets = llm.SecretFunc(func(context.Context, string) (string, error) {
				return key, nil
			})
		}
		isRemote := !isLoopbackURL(baseURL)
		if isRemote && baseURL != defaultBase && !opts.AllowNonLoopback {
			return nil, "", fmt.Errorf("%w: non-loopback custom base-url %s requires -allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed, baseURL)
		}
		allowRemote := isRemote && (opts.AllowNonLoopback || baseURL == defaultBase)
		privMgr, err := buildEvalPrivacyChecker(baseURL, allowRemote)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			BaseURL:          baseURL,
			Model:            model,
			AppVersion:       "0.1.0",
			SecretRef:        secretRef,
			Secrets:          secrets,
			AllowNonLoopback: allowRemote,
			Privacy:          privMgr,
			Timeout:          paperTimeout,
		})
		return c, model, err
	case "ollama":
		model := strings.TrimSpace(opts.Model)
		if model == "" {
			model = "qwen3:8b"
		}
		baseURL := strings.TrimSpace(opts.BaseURL)
		if baseURL == "" {
			baseURL = llm.DefaultOllamaBaseURL
		}
		isRemote := !isLoopbackURL(baseURL)
		if isRemote && !opts.AllowNonLoopback {
			return nil, "", fmt.Errorf("%w: non-loopback ollama URL %s requires -allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed, baseURL)
		}
		allowRemote := isRemote && opts.AllowNonLoopback
		privMgr, err := buildEvalPrivacyChecker(baseURL, allowRemote)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider:         "ollama",
			BaseURL:          baseURL,
			Model:            model,
			AllowNonLoopback: allowRemote,
			Privacy:          privMgr,
			Timeout:          paperTimeout,
		})
		return c, model, err
	case "openai", "openai-compatible":
		model := strings.TrimSpace(opts.Model)
		if model == "" {
			model = "gpt-4o-mini"
		}
		var secrets llm.SecretProvider
		var secretRef string
		if key := resolveAPIKey(provider, opts.APIKey); key != "" {
			secretRef = "eval-openai"
			secrets = llm.SecretFunc(func(context.Context, string) (string, error) {
				return key, nil
			})
		}
		preset := strings.TrimSpace(opts.Preset)
		baseURL := strings.TrimSpace(opts.BaseURL)
		isDefaultCloud := false
		if provider == "openai" && baseURL == "" {
			baseURL = llm.DefaultOpenAIBaseURL
			isDefaultCloud = true
		} else if preset != "" && baseURL == "" {
			baseURL = config.DefaultLLMBaseURL(provider, preset)
			if baseURL != "" {
				isDefaultCloud = true
			}
		}
		isRemote := !isLoopbackURL(baseURL)
		if isRemote && !isDefaultCloud && !opts.AllowNonLoopback {
			return nil, "", fmt.Errorf("%w: non-loopback %s URL %s requires -allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed, provider, baseURL)
		}
		allowRemote := isRemote && (opts.AllowNonLoopback || isDefaultCloud)
		privMgr, err := buildEvalPrivacyChecker(baseURL, allowRemote)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider:         provider,
			Preset:           preset,
			BaseURL:          baseURL,
			Model:            model,
			AppVersion:       "0.1.0",
			SecretRef:        secretRef,
			Secrets:          secrets,
			AllowNonLoopback: allowRemote,
			Privacy:          privMgr,
			Timeout:          paperTimeout,
		})
		return c, model, err
	case "anthropic":
		model := strings.TrimSpace(opts.Model)
		if model == "" {
			model = llm.DefaultAnthropicModel
		}
		var secrets llm.SecretProvider
		var secretRef string
		if key := resolveAPIKey("anthropic", opts.APIKey); key != "" {
			secretRef = "eval-anthropic"
			secrets = llm.SecretFunc(func(context.Context, string) (string, error) {
				return key, nil
			})
		}
		baseURL := strings.TrimSpace(opts.BaseURL)
		effectiveURL := baseURL
		if effectiveURL == "" {
			effectiveURL = "https://api.anthropic.com"
		}
		isRemote := !isLoopbackURL(effectiveURL)
		if baseURL != "" && isRemote && !opts.AllowNonLoopback {
			return nil, "", fmt.Errorf("%w: non-loopback custom anthropic URL %s requires -allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed, baseURL)
		}
		allowRemote := isRemote && (opts.AllowNonLoopback || baseURL == "")
		privMgr, err := buildEvalPrivacyChecker(effectiveURL, allowRemote)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider:         "anthropic",
			BaseURL:          baseURL,
			Model:            model,
			SecretRef:        secretRef,
			Secrets:          secrets,
			AllowNonLoopback: allowRemote,
			Privacy:          privMgr,
			Timeout:          paperTimeout,
		})
		return c, model, err
	case "gemini":
		model := strings.TrimSpace(opts.Model)
		if model == "" {
			model = "gemini-2.5-flash"
		}
		var secrets llm.SecretProvider
		var secretRef string
		if key := resolveAPIKey("gemini", opts.APIKey); key != "" {
			secretRef = "eval-gemini"
			secrets = llm.SecretFunc(func(context.Context, string) (string, error) {
				return key, nil
			})
		}
		baseURL := strings.TrimSpace(opts.BaseURL)
		effectiveURL := baseURL
		if effectiveURL == "" {
			effectiveURL = "https://generativelanguage.googleapis.com"
		}
		isRemote := !isLoopbackURL(effectiveURL)
		if baseURL != "" && isRemote && !opts.AllowNonLoopback {
			return nil, "", fmt.Errorf("%w: non-loopback custom gemini URL %s requires -allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed, baseURL)
		}
		allowRemote := isRemote && (opts.AllowNonLoopback || baseURL == "")
		privMgr, err := buildEvalPrivacyChecker(effectiveURL, allowRemote)
		if err != nil {
			return nil, "", err
		}
		c, err := llm.NewClient(llm.ClientConfig{
			Provider:         "gemini",
			BaseURL:          baseURL,
			Model:            model,
			SecretRef:        secretRef,
			Secrets:          secrets,
			AllowNonLoopback: allowRemote,
			Privacy:          privMgr,
			Timeout:          paperTimeout,
		})
		return c, model, err
	default:
		return nil, "", fmt.Errorf("unsupported provider %q (want replay, opencodego, ollama, openai, anthropic, gemini, or openai-compatible)", provider)
	}
}

func isLoopbackURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://127.0.0.1") ||
		strings.HasPrefix(low, "http://localhost") ||
		strings.HasPrefix(low, "http://[::1]")
}

func summarizeEvidenceDist(counts map[string]int) EvidenceDistribution {
	d := EvidenceDistribution{
		NoQuote:      counts[extract.CheckNoQuote],
		QuoteFound:   counts[extract.CheckQuoteFound],
		ValueInQuote: counts[extract.CheckValueInQuote],
		Confirmed:    counts[extract.CheckConfirmed],
	}
	d.Total = d.NoQuote + d.QuoteFound + d.ValueInQuote + d.Confirmed
	if d.Total > 0 {
		t := float64(d.Total)
		d.NoQuotePct = float64(d.NoQuote) * 100.0 / t
		d.QuoteFoundPct = float64(d.QuoteFound) * 100.0 / t
		d.ValueInQuotePct = float64(d.ValueInQuote) * 100.0 / t
		d.ConfirmedPct = float64(d.Confirmed) * 100.0 / t
	}
	return d
}
