package wire

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

const maxEmbedOutlineHeadings = 32

type servingEmbeddingConfig struct {
	URL      string `json:"url"`
	Provider string `json:"provider"`
	Preset   string `json:"preset,omitempty"`
	Model    string `json:"model"`
	Dim      int    `json:"dim,omitempty"`
	ModelID  string `json:"model_id"`
}

// PaperEmbeddingInput holds the deterministic text and metadata used to compute
// a single paper-level embedding in paper_embeddings.
type PaperEmbeddingInput struct {
	Seq          int64
	Text         string
	Fingerprint  string
	MaxUpdatedAt int64
	HasContent   bool
}

// FormatPaperEmbeddingText builds the canonical paper-level embedding input
// from title, abstract, and level-1 section headings (Spec §5.1).
func FormatPaperEmbeddingText(title, abstract string, headings []string) string {
	parts := make([]string, 0, 2+len(headings))
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, t)
	}
	if a := strings.TrimSpace(abstract); a != "" {
		parts = append(parts, a)
	}
	seen := make(map[string]struct{}, len(headings))
	added := 0
	for _, h := range headings {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		key := strings.ToLower(h)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		parts = append(parts, h)
		added++
		if added >= maxEmbedOutlineHeadings {
			break
		}
	}
	return strings.Join(parts, "\n")
}

func hashPaperEmbeddingText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func extractLevel1Headings(outlineJSON string) []string {
	if strings.TrimSpace(outlineJSON) == "" || outlineJSON == "{}" {
		return nil
	}
	var outline docjson.Outline
	if err := json.Unmarshal([]byte(outlineJSON), &outline); err != nil {
		return nil
	}
	var out []string
	for _, n := range outline.Nodes {
		if n.Level != 1 || n.Kind != docjson.OutlineKindSection {
			continue
		}
		if t := strings.TrimSpace(n.Title); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// BuildPaperEmbeddingInput loads a paper's title, abstract, and level-1 outline
// headings from paper_docs and produces the canonical text and SHA-256
// fingerprint for paper_embeddings.
func BuildPaperEmbeddingInput(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, paperID string) (PaperEmbeddingInput, error) {
	var (
		seq       int64
		title     string
		abstract  string
		updatedAt int64
	)
	err := q.QueryRowContext(ctx, `
		SELECT seq, COALESCE(title, ''), COALESCE(abstract, ''), updated_at
		FROM papers
		WHERE id = ? AND deleted_at IS NULL
	`, paperID).Scan(&seq, &title, &abstract, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PaperEmbeddingInput{}, nil
	}
	if err != nil {
		return PaperEmbeddingInput{}, fmt.Errorf("wire: read paper %s for embedding: %w", paperID, err)
	}

	maxUpdated := updatedAt
	rows, err := q.QueryContext(ctx, `
		SELECT pd.outline_json, pd.updated_at
		FROM paper_docs pd
		JOIN attachments a ON a.id = pd.attachment_id
		WHERE pd.paper_id = ? AND pd.status = 'ok'
		ORDER BY CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, pd.seq ASC
	`, paperID)
	if err != nil {
		return PaperEmbeddingInput{}, fmt.Errorf("wire: read paper_docs outlines for %s: %w", paperID, err)
	}
	defer rows.Close()

	var headings []string
	for rows.Next() {
		var outlineRaw string
		var docUpdated int64
		if err := rows.Scan(&outlineRaw, &docUpdated); err != nil {
			return PaperEmbeddingInput{}, fmt.Errorf("wire: scan paper_doc outline for %s: %w", paperID, err)
		}
		if docUpdated > maxUpdated {
			maxUpdated = docUpdated
		}
		headings = append(headings, extractLevel1Headings(outlineRaw)...)
	}
	if err := rows.Err(); err != nil {
		return PaperEmbeddingInput{}, fmt.Errorf("wire: iterate paper_doc outlines for %s: %w", paperID, err)
	}

	text := FormatPaperEmbeddingText(title, abstract, headings)
	if text == "" {
		return PaperEmbeddingInput{Seq: seq, MaxUpdatedAt: maxUpdated}, nil
	}
	return PaperEmbeddingInput{
		Seq:          seq,
		Text:         text,
		Fingerprint:  hashPaperEmbeddingText(text),
		MaxUpdatedAt: maxUpdated,
		HasContent:   true,
	}, nil
}

func (c *Container) loadActiveEmbeddingModel(ctx context.Context) (embed.ModelSpec, bool, bool, error) {
	return loadActiveEmbeddingModelWithQueryer(ctx, c.DB.Reader())
}

func loadActiveEmbeddingModelTx(ctx context.Context, tx *sql.Tx) (embed.ModelSpec, bool, bool, error) {
	return loadActiveEmbeddingModelWithQueryer(ctx, tx)
}

func loadActiveEmbeddingModelWithQueryer(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (embed.ModelSpec, bool, bool, error) {
	var (
		spec  embed.ModelSpec
		trunc int
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction
		FROM embedding_models
		WHERE active = 1
		LIMIT 1
	`).Scan(&spec.ID, &spec.Provider, &spec.Name, &spec.NativeDim, &spec.Dim, &trunc, &spec.Quantization, &spec.QueryInstruction)
	if errors.Is(err, sql.ErrNoRows) {
		return embed.ModelSpec{}, false, false, nil
	}
	if err != nil {
		return embed.ModelSpec{}, false, false, fmt.Errorf("wire: query active embedding model: %w", err)
	}
	spec.SupportsTruncation = trunc != 0

	var hasVectors int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM paper_embeddings WHERE model_id = ?)`, spec.ID).Scan(&hasVectors); err != nil {
		return embed.ModelSpec{}, false, false, fmt.Errorf("wire: check vectors for model %q: %w", spec.ID, err)
	}
	return spec, true, hasVectors != 0, nil
}

func (c *Container) ensureEmbeddingModelRow(ctx context.Context, spec embed.ModelSpec) error {
	return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return ensureEmbeddingModelRowTx(ctx, tx, spec)
	})
}

func ensureEmbeddingModelRowTx(ctx context.Context, tx *sql.Tx, spec embed.ModelSpec) error {
	trunc := 0
	if spec.SupportsTruncation {
		trunc = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO embedding_models (
			id, provider, name, native_dim, dim, supports_truncation,
			quantization, query_instruction, active
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(id) DO NOTHING
	`, spec.ID, spec.Provider, spec.Name, spec.NativeDim, spec.Dim, trunc, spec.Quantization, spec.QueryInstruction); err != nil {
		return fmt.Errorf("wire: ensure embedding model %q: %w", spec.ID, err)
	}
	return nil
}

func (c *Container) activateEmbeddingModel(ctx context.Context, spec embed.ModelSpec) error {
	return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return activateEmbeddingModelTx(ctx, tx, spec)
	})
}

func activateEmbeddingModelTx(ctx context.Context, tx *sql.Tx, spec embed.ModelSpec) error {
	var prevActiveID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1 LIMIT 1`).Scan(&prevActiveID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("wire: read previous active embedding model: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE embedding_models SET active = 0 WHERE active = 1 AND id <> ?`, spec.ID); err != nil {
		return fmt.Errorf("wire: deactivate old embedding models: %w", err)
	}
	trunc := 0
	if spec.SupportsTruncation {
		trunc = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO embedding_models (
			id, provider, name, native_dim, dim, supports_truncation,
			quantization, query_instruction, active
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(id) DO UPDATE SET active = 1
	`, spec.ID, spec.Provider, spec.Name, spec.NativeDim, spec.Dim, trunc, spec.Quantization, spec.QueryInstruction); err != nil {
		return fmt.Errorf("wire: upsert active embedding model %q: %w", spec.ID, err)
	}
	if prevActiveID != spec.ID {
		if err := bumpMetaGenTx(ctx, tx, "embeddings_gen"); err != nil {
			return err
		}
	}
	return nil
}

func (c *Container) currentEmbedPreset() string {
	if c == nil || c.Config == nil {
		return ""
	}
	return config.ResolveEmbeddingTarget(c.Config.Snapshot().Config.Services).Preset
}

func promoteEmbeddingModelTx(ctx context.Context, tx *sql.Tx, rawURL, preset string, spec embed.ModelSpec) error {
	if err := activateEmbeddingModelTx(ctx, tx, spec); err != nil {
		return err
	}
	if err := dbSettingSet(ctx, tx, KeyServingEmbeddingConfig, servingEmbeddingConfig{
		URL:      rawURL,
		Provider: spec.Provider,
		Preset:   preset,
		Model:    spec.Name,
		Dim:      spec.Dim,
		ModelID:  spec.ID,
	}); err != nil {
		return fmt.Errorf("wire: save serving embedding config: %w", err)
	}
	if err := dbSettingDelete(ctx, tx, KeyTargetEmbeddingModel); err != nil {
		return fmt.Errorf("wire: clear target embedding model: %w", err)
	}
	return nil
}

func (c *Container) currentEmbedConfigGen(ctx context.Context, spec embed.ModelSpec) string {
	c.mu.RLock()
	rawURL := c.embedURL
	c.mu.RUnlock()

	var secretHash string
	if spec.Provider != "ollama" && c.Secrets != nil {
		var target config.ResolvedEmbeddingTarget
		if c.Config != nil {
			target = config.ResolveEmbeddingTarget(c.Config.Snapshot().Config.Services)
		}
		if val, err := c.resolveServiceSecretWithFallback(ctx, target.APIKey, secret.SlotEmbeddingAPIKey, target.FallbackSlot); err == nil && val != "" {
			s := sha256.Sum256([]byte("secret:" + val))
			secretHash = hex.EncodeToString(s[:])
		}
	}
	h := sha256.Sum256([]byte(spec.ID + "|" + rawURL + "|" + secretHash))
	return hex.EncodeToString(h[:])
}

func (c *Container) currentEmbedURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.embedURL
}

func (c *Container) embedSkipsPrivatePapers(spec embed.ModelSpec, rawURL string) bool {
	if spec.Provider == "builtin" || c.Privacy == nil {
		return false
	}
	var u *url.URL
	if strings.TrimSpace(rawURL) != "" {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return true
		}
		u = parsed
	}
	err := c.Privacy.Check(privacy.RequestMeta{
		Kind:    privacy.KindEmbed,
		Private: true,
		Source:  spec.Provider,
	}, u)
	return errors.Is(err, privacy.ErrPrivatePaper)
}

func (c *Container) papersMissingEmbeddingsWithURL(ctx context.Context, spec embed.ModelSpec, rawURL string) ([]string, error) {
	return c.papersMissingEmbeddingsSQLWithURL(ctx, spec, rawURL, nil)
}

func (c *Container) papersMissingEmbeddingsSQL(ctx context.Context, spec embed.ModelSpec, skipPapers map[string]bool) ([]string, error) {
	return c.papersMissingEmbeddingsSQLWithURL(ctx, spec, c.currentEmbedURL(), skipPapers)
}

func (c *Container) papersMissingEmbeddingsSQLWithURL(ctx context.Context, spec embed.ModelSpec, rawURL string, skipPapers map[string]bool) ([]string, error) {
	configGen := c.currentEmbedConfigGen(ctx, spec)
	skipPrivate := 0
	if c.embedSkipsPrivatePapers(spec, rawURL) {
		skipPrivate = 1
	}

	rows, err := c.DB.Reader().QueryContext(ctx, `
		SELECT cand.id, d.input_fingerprint
		FROM (`+embedCandidatePapersSQL+`) cand
		JOIN papers p ON p.id = cand.id
		LEFT JOIN sched_embed_dispositions d
		  ON d.paper_id = cand.id AND d.model_id = ? AND d.config_gen = ?
		GROUP BY cand.id
		ORDER BY p.added_at ASC, p.id ASC
	`, spec.ID, skipPrivate, spec.ID, configGen)
	if err != nil {
		return nil, fmt.Errorf("wire: scan missing embeddings for %q: %w", spec.ID, err)
	}
	defer rows.Close()

	type candidate struct {
		id string
		fp sql.NullString
	}
	var candidates []candidate
	fps := make(map[string]string)
	for rows.Next() {
		var cand candidate
		if err := rows.Scan(&cand.id, &cand.fp); err != nil {
			return nil, fmt.Errorf("wire: scan missing paper id: %w", err)
		}
		if skipPapers[cand.id] {
			continue
		}
		if cand.fp.Valid {
			fps[cand.id] = cand.fp.String
		}
		candidates = append(candidates, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("wire: iterate missing paper ids: %w", err)
	}

	suppressed, err := c.fingerprintMatches(ctx, spec, configGen, fps)
	if err != nil {
		return nil, err
	}

	var missing []string
	for _, cand := range candidates {
		if suppressed[cand.id] {
			continue
		}
		missing = append(missing, cand.id)
	}
	return missing, nil
}

// embedCandidatePapersSQL selects non-deleted papers that have embeddable text
// (title, abstract, or an ok paper_docs outline) and either lack a vector in
// paper_embeddings for the model bound to ?1 or were updated after that vector
// was written.
const embedCandidatePapersSQL = `
	SELECT p.id
	FROM papers p
	LEFT JOIN paper_embeddings pe ON pe.paper_id = p.id AND pe.model_id = ?
	WHERE p.deleted_at IS NULL
	  AND (? = 0 OR p.private = 0)
	  AND (
		  TRIM(p.title) <> ''
		  OR TRIM(COALESCE(p.abstract, '')) <> ''
		  OR EXISTS (SELECT 1 FROM paper_docs pd WHERE pd.paper_id = p.id AND pd.status = 'ok')
	  )
	  AND (
		  pe.paper_id IS NULL
		  OR pe.input_hash = ''
		  OR p.updated_at > pe.updated_at
		  OR EXISTS (SELECT 1 FROM paper_docs pd WHERE pd.paper_id = p.id AND pd.status = 'ok' AND pd.updated_at > pe.updated_at)
	  )`

// anyEmbedWorkSQL reports whether papersMissingEmbeddingsSQL(spec, nil) would
// return any papers, running a single SQL scan on idle libraries.
func (c *Container) anyEmbedWorkSQL(ctx context.Context, spec embed.ModelSpec) (bool, error) {
	return c.anyEmbedWorkSQLWithURL(ctx, spec, c.currentEmbedURL())
}

func (c *Container) anyEmbedWorkSQLWithURL(ctx context.Context, spec embed.ModelSpec, rawURL string) (bool, error) {
	configGen := c.currentEmbedConfigGen(ctx, spec)
	skipPrivate := 0
	if c.embedSkipsPrivatePapers(spec, rawURL) {
		skipPrivate = 1
	}
	rows, err := c.DB.Reader().QueryContext(ctx, `
		SELECT DISTINCT cand.id, d.input_fingerprint
		FROM (`+embedCandidatePapersSQL+`) cand
		LEFT JOIN sched_embed_dispositions d
		  ON d.paper_id = cand.id AND d.model_id = ? AND d.config_gen = ?`, spec.ID, skipPrivate, spec.ID, configGen)
	if err != nil {
		return false, fmt.Errorf("wire: check pending embeddings for %q: %w", spec.ID, err)
	}
	fps := make(map[string]string)
	for rows.Next() {
		var pid string
		var fp sql.NullString
		if err := rows.Scan(&pid, &fp); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("wire: scan pending embedding candidate: %w", err)
		}
		if !fp.Valid {
			_ = rows.Close()
			return true, nil
		}
		fps[pid] = fp.String
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("wire: iterate pending embedding candidates: %w", err)
	}
	_ = rows.Close()
	if len(fps) == 0 {
		return false, nil
	}

	suppressed, err := c.fingerprintMatches(ctx, spec, configGen, fps)
	if err != nil {
		return false, err
	}
	return len(suppressed) < len(fps), nil
}

// fingerprintMatches computes the paper-level input fingerprint for every paper
// holding a disposition for spec at configGen and reports which entries in want
// still match unchanged inputs.
func (c *Container) fingerprintMatches(ctx context.Context, spec embed.ModelSpec, configGen string, want map[string]string) (map[string]bool, error) {
	return c.fingerprintMatchesWithQueryer(ctx, c.DB.Reader(), spec, configGen, want)
}

func (c *Container) fingerprintMatchesWithQueryer(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, spec embed.ModelSpec, configGen string, want map[string]string) (map[string]bool, error) {
	matched := make(map[string]bool, len(want))
	if len(want) == 0 {
		return matched, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT p.id, COALESCE(p.title, ''), COALESCE(p.abstract, ''), COALESCE(pd.outline_json, '')
		FROM papers p
		LEFT JOIN paper_docs pd ON pd.paper_id = p.id AND pd.status = 'ok'
		LEFT JOIN attachments a ON a.id = pd.attachment_id
		WHERE p.id IN (SELECT paper_id FROM sched_embed_dispositions WHERE model_id = ? AND config_gen = ?)
		ORDER BY p.id ASC,
		         CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END,
		         COALESCE(pd.seq, 0) ASC
	`, spec.ID, configGen)
	if err != nil {
		return nil, fmt.Errorf("wire: scan disposed paper inputs for %q: %w", spec.ID, err)
	}
	defer rows.Close()

	var (
		curID       string
		curTitle    string
		curAbstract string
		headings    []string
	)
	flush := func() {
		if curID == "" {
			return
		}
		if fp, ok := want[curID]; ok {
			text := FormatPaperEmbeddingText(curTitle, curAbstract, headings)
			if text != "" && hashPaperEmbeddingText(text) == fp {
				matched[curID] = true
			}
		}
	}
	for rows.Next() {
		var pid, title, abstract, outlineRaw string
		if err := rows.Scan(&pid, &title, &abstract, &outlineRaw); err != nil {
			return nil, fmt.Errorf("wire: scan disposed paper input: %w", err)
		}
		if pid != curID {
			flush()
			curID, curTitle, curAbstract, headings = pid, title, abstract, headings[:0]
		}
		if outlineRaw != "" {
			headings = append(headings, extractLevel1Headings(outlineRaw)...)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("wire: iterate disposed paper inputs: %w", err)
	}
	flush()
	return matched, nil
}

func (c *Container) enqueueMissingEmbedJobs(ctx context.Context, spec embed.ModelSpec, priority int) error {
	return c.enqueueMissingEmbedJobsForClaimWithURL(ctx, 0, 0, spec, c.currentEmbedURL(), priority)
}

func (c *Container) enqueueMissingEmbedJobsForClaimWithURL(ctx context.Context, parentJobID, parentClaimGen int64, spec embed.ModelSpec, rawURL string, priority int) error {
	if c.DB != nil && !pipeline.IsSemanticEnabled(ctx, c.DB.Reader()) {
		return nil
	}
	missing, err := c.papersMissingEmbeddingsSQLWithURL(ctx, spec, rawURL, nil)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}

	riverPrio := resolveRiverEmbedPriority(priority, c.backgroundEmbedPriority())

	return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if parentJobID > 0 && c.Sched != nil {
			if err := c.Sched.FenceTx(ctx, tx, parentJobID, parentClaimGen, ""); err != nil {
				return err
			}
		}
		if c.Sched != nil {
			for _, pid := range missing {
				if err := c.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
					PaperID: pid,
					ModelID: spec.ID,
				}, riverPrio); err != nil {
					if errors.Is(err, sched.ErrCanceled) {
						continue
					}
					return fmt.Errorf("wire: enqueue embed for %s: %w", pid, err)
				}
			}
		}
		return nil
	})
}

func (c *Container) enqueueEmbedJobsForPapers(ctx context.Context, paperIDs []string, modelID string, priority int) error {
	if len(paperIDs) == 0 || c.Sched == nil {
		return nil
	}
	riverPrio := resolveRiverEmbedPriority(priority, c.backgroundEmbedPriority())
	return c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for _, pid := range paperIDs {
			if err := c.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
				PaperID: pid,
				ModelID: modelID,
			}, riverPrio); err != nil {
				if errors.Is(err, sched.ErrCanceled) {
					continue
				}
				return fmt.Errorf("wire: enqueue embed for %s: %w", pid, err)
			}
		}
		return nil
	})
}

func (c *Container) applyResolvedSpecTx(ctx context.Context, tx *sql.Tx, rawURL string, prev, resolved embed.ModelSpec) error {
	activeSpec, hasActiveModel, hasActiveVectors, err := loadActiveEmbeddingModelTx(ctx, tx)
	if err != nil {
		return err
	}

	if !hasActiveModel || activeSpec.ID == resolved.ID || !hasActiveVectors {
		return promoteEmbeddingModelTx(ctx, tx, rawURL, c.currentEmbedPreset(), resolved)
	}

	if err := ensureEmbeddingModelRowTx(ctx, tx, resolved); err != nil {
		return err
	}
	if err := dbSettingSet(ctx, tx, KeyTargetEmbeddingModel, resolved.ID); err != nil {
		return fmt.Errorf("wire: save target embedding model: %w", err)
	}
	if prev.ID != resolved.ID && c.Sched != nil && pipeline.IsSemanticEnabled(ctx, c.DB.Reader()) {
		missing, err := c.papersMissingEmbeddingsWithURL(ctx, resolved, rawURL)
		if err == nil {
			for _, pid := range missing {
				if eErr := c.EnqueueEmbedTx(ctx, tx, EmbedJobArgs{
					PaperID: pid,
					ModelID: resolved.ID,
				}, sched.PriorityLow); eErr != nil && !errors.Is(eErr, sched.ErrCanceled) {
					return fmt.Errorf("wire: enqueue target embed for %s: %w", pid, eErr)
				}
			}
		}
	}
	return nil
}

func (c *Container) isTargetModelSuperseded(jobModelID string) bool {
	if strings.TrimSpace(jobModelID) == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.targetModelID != "" && jobModelID != c.targetModelID {
		return true
	}
	if c.embedSpec != nil && c.embedSpec.Version != "" && jobModelID != c.embedSpec.ID {
		return true
	}
	return false
}

func (c *Container) isMigratingTo(modelID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.targetModelID != "" && c.targetModelID == modelID
}

func (c *Container) maybeCompleteModelSwitchTx(ctx context.Context, tx *sql.Tx, rawURL string, spec embed.ModelSpec, currentRiverID int64) (bool, error) {
	targetID, hasTarget, err := dbSettingGet[string](ctx, tx, KeyTargetEmbeddingModel)
	if err != nil {
		return false, err
	}
	if !hasTarget || strings.TrimSpace(targetID) != spec.ID {
		return false, nil
	}
	configGen := c.currentEmbedConfigGen(ctx, spec)
	skipPrivate := 0
	if c.embedSkipsPrivatePapers(spec, rawURL) {
		skipPrivate = 1
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT p.id, d.input_fingerprint
		FROM papers p
		LEFT JOIN paper_embeddings pe ON pe.paper_id = p.id AND pe.model_id = ?
		LEFT JOIN sched_embed_dispositions d
		  ON d.paper_id = p.id AND d.model_id = ? AND d.config_gen = ?
		WHERE p.deleted_at IS NULL
		  AND (? = 0 OR p.private = 0)
		  AND (
			  TRIM(p.title) <> ''
			  OR TRIM(COALESCE(p.abstract, '')) <> ''
			  OR EXISTS (SELECT 1 FROM paper_docs pd WHERE pd.paper_id = p.id AND pd.status = 'ok')
		  )
		  AND pe.paper_id IS NULL
	`, spec.ID, spec.ID, configGen, skipPrivate)
	if err != nil {
		return false, err
	}
	fps := make(map[string]string)
	for rows.Next() {
		var pid string
		var fp sql.NullString
		if err := rows.Scan(&pid, &fp); err != nil {
			_ = rows.Close()
			return false, err
		}
		if !fp.Valid {
			_ = rows.Close()
			return false, nil
		}
		fps[pid] = fp.String
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	if len(fps) > 0 {
		suppressed, err := c.fingerprintMatchesWithQueryer(ctx, tx, spec, configGen, fps)
		if err != nil {
			return false, err
		}
		if len(suppressed) < len(fps) {
			return false, nil
		}
	}

	// Ensure no other active embed job for this target model is still pending.
	rows, err = tx.QueryContext(ctx, `
		SELECT rj.id, json(rj.args)
		FROM river_job rj
		WHERE rj.kind = ? AND rj.state IN ('available', 'running', 'retryable', 'scheduled') AND rj.id <> ?
		LIMIT 100
	`, model.JobEmbed, currentRiverID)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id int64
		var rawArgs []byte
		if scanErr := rows.Scan(&id, &rawArgs); scanErr == nil {
			var args EmbedJobArgs
			if json.Unmarshal(rawArgs, &args) == nil && (args.ModelID == "" || args.ModelID == spec.ID) {
				rows.Close()
				return false, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()

	if err := promoteEmbeddingModelTx(ctx, tx, rawURL, c.currentEmbedPreset(), spec); err != nil {
		return false, err
	}
	return true, nil
}

// embeddingIndexBuilding reports whether a re-embedding run for a new embedding model is in progress
// (search then falls back to keyword-only) and how many papers already have vectors, in percent.
func (c *Container) embeddingIndexBuilding(ctx context.Context) (bool, int) {
	c.mu.RLock()
	target := c.targetModelID
	c.mu.RUnlock()
	if target == "" {
		return false, 0
	}
	return true, c.embeddingProgressPercent(ctx, target)
}

func (c *Container) embeddingProgressPercent(ctx context.Context, modelID string) int {
	var total, done int
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN pe.paper_id IS NOT NULL THEN 1 ELSE 0 END), 0)
		FROM papers p
		LEFT JOIN paper_embeddings pe ON pe.paper_id = p.id AND pe.model_id = ?
		WHERE p.deleted_at IS NULL
		  AND (
			  TRIM(p.title) <> ''
			  OR TRIM(COALESCE(p.abstract, '')) <> ''
			  OR EXISTS (SELECT 1 FROM paper_docs pd WHERE pd.paper_id = p.id AND pd.status = 'ok')
		  )
	`, modelID).Scan(&total, &done); err != nil || total <= 0 {
		return 0
	}
	pct := (done * 100) / total
	if pct < 0 {
		pct = 0
	}
	if pct >= 100 && done < total {
		pct = 99
	}
	return pct
}
