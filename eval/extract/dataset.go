package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/store"
)

// Dataset holds the §10.7 20-paper manually annotated extraction baseline set.
type Dataset struct {
	Version     string           `json:"version"`
	Description string           `json:"description"`
	Papers      []AnnotatedPaper `json:"papers"`
}

// AnnotatedPaper represents one annotated paper with source chunks, gold card,
// and an optional recorded LLM response envelope for deterministic offline replay.
type AnnotatedPaper struct {
	ID                 string            `json:"id"`
	ArXivID            string            `json:"arxiv_id,omitempty"`
	Title              string            `json:"title"`
	Year               int               `json:"year"`
	Venue              string            `json:"venue"`
	Private            bool              `json:"private,omitempty"`
	PaperFile          string            `json:"paper_file,omitempty"`
	Chunks             []AnnotatedChunk  `json:"chunks"`
	Gold               extract.PaperCard `json:"gold"`
	GoldEvidence       []GoldEvidence    `json:"gold_evidence,omitempty"`
	GoldNotes          string            `json:"gold_notes,omitempty"`
	OfflineLLMResponse json.RawMessage   `json:"offline_llm_response,omitempty"`
}

// GoldEvidence is a hand-cited supporting quote for one gold card path
// (for example "tldr" or "results[2]"), with the 0-based page it was found on.
// It documents where each gold value comes from and lets replay mode build a
// gold-oracle response without recorded model output (see OracleResponse).
type GoldEvidence struct {
	Path      string `json:"path"`
	Quote     string `json:"quote"`
	PageStart int    `json:"page_start"`
}

// AnnotatedChunk represents one parsed paper chunk seeded into SQLite.
type AnnotatedChunk struct {
	SectionPath string `json:"section_path"`
	PageStart   int    `json:"page_start"`
	PageEnd     int    `json:"page_end"`
	Text        string `json:"text"`
}

// LoadDataset loads and validates the annotated extraction dataset from path.
func LoadDataset(path string) (*Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %s: %w", path, err)
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("parse dataset %s: %w", path, err)
	}
	if len(ds.Papers) == 0 {
		return nil, fmt.Errorf("dataset %s contains no papers", path)
	}
	baseDir := filepath.Dir(path)
	for i := range ds.Papers {
		p := &ds.Papers[i]
		if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Title) == "" {
			return nil, fmt.Errorf("dataset paper[%d] missing id or title", i)
		}
		if len(p.Chunks) == 0 && strings.TrimSpace(p.PaperFile) != "" {
			if strings.Contains(p.PaperFile, "..") {
				return nil, fmt.Errorf("invalid paper_file %q for %s: path traversal is forbidden", p.PaperFile, p.ID)
			}
			pfPath := p.PaperFile
			if !filepath.IsAbs(pfPath) {
				pfPath = filepath.Join(baseDir, pfPath)
				absBase, absErr := filepath.Abs(baseDir)
				absPF, pfErr := filepath.Abs(pfPath)
				if absErr != nil || pfErr != nil {
					return nil, fmt.Errorf("resolve paper_file %s for %s", pfPath, p.ID)
				}
				rel, relErr := filepath.Rel(absBase, absPF)
				if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return nil, fmt.Errorf("invalid paper_file %q for %s: escapes dataset root", p.PaperFile, p.ID)
				}
			}
			pfRaw, rErr := os.ReadFile(pfPath)
			if rErr != nil {
				return nil, fmt.Errorf("read paper_file %s for %s: %w", pfPath, p.ID, rErr)
			}
			var pf struct {
				SectionChunks []AnnotatedChunk `json:"section_chunks"`
				Chunks        []string         `json:"chunks"`
			}
			if uErr := json.Unmarshal(pfRaw, &pf); uErr != nil {
				return nil, fmt.Errorf("parse paper_file %s for %s: %w", pfPath, p.ID, uErr)
			}
			if len(pf.SectionChunks) > 0 {
				p.Chunks = pf.SectionChunks
			} else {
				for _, txt := range pf.Chunks {
					p.Chunks = append(p.Chunks, AnnotatedChunk{SectionPath: "Body", Text: txt})
				}
			}
		}
		if len(p.Chunks) == 0 {
			return nil, fmt.Errorf("dataset paper %q has no chunks", p.ID)
		}
	}
	return &ds, nil
}

// OracleResponse builds the extraction envelope a perfect model would return
// for p: the gold card plus every gold evidence quote. Replay mode uses it when
// a paper has no recorded offline_llm_response, which makes the offline run a
// self-test of seeding, schema validation, evidence anchoring and scoring on
// real-length chunks (expected score is 1.0 for every field).
func OracleResponse(p AnnotatedPaper) (json.RawMessage, error) {
	if len(p.GoldEvidence) == 0 {
		return nil, fmt.Errorf("paper %q has neither offline_llm_response nor gold_evidence", p.ID)
	}
	ev := make([]map[string]string, 0, len(p.GoldEvidence))
	for _, g := range p.GoldEvidence {
		ev = append(ev, map[string]string{"path": g.Path, "quote": g.Quote})
	}
	raw, err := json.Marshal(map[string]any{"data": p.Gold, "evidence": ev})
	if err != nil {
		return nil, fmt.Errorf("marshal oracle response for %s: %w", p.ID, err)
	}
	return raw, nil
}

// DefaultDatasetPath locates eval/extract/testdata/papers.json from repo root or eval/extract.
func DefaultDatasetPath() string {
	candidates := []string{
		filepath.Join("eval", "extract", "testdata", "papers.json"),
		filepath.Join("testdata", "papers.json"),
		filepath.Join("..", "..", "eval", "extract", "testdata", "papers.json"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return filepath.Join("eval", "extract", "testdata", "papers.json")
}

// SeedPaperIntoStore inserts paper, its synthetic main PDF attachment, and
// paper_docs record into db, returning the generated paper UUID.
func SeedPaperIntoStore(ctx context.Context, db *store.DB, seq int64, p AnnotatedPaper) (string, error) {
	paperUUID, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("new paper uuid: %w", err)
	}
	attUUID, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("new attachment uuid: %w", err)
	}

	paperID := paperUUID.String()
	attID := attUUID.String()
	sum := sha256.Sum256([]byte(p.ID + ":" + p.Title))
	sha := hex.EncodeToString(sum[:])
	now := int64(1700000000000) + seq*1000

	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	privateInt := 0
	if p.Private {
		privateInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, year, venue, private, added_at, updated_at)
		VALUES (?, ?, 'ok', 'conference', ?, ?, ?, ?, ?, ?)
	`, paperID, seq, p.Title, p.Year, p.Venue, privateInt, now, now); err != nil {
		return "", fmt.Errorf("insert paper %s: %w", p.ID, err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
		VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 4096, ?, 10, 1, 'ok', ?)
	`, attID, paperID, fmt.Sprintf("papers/%s/paper.pdf", p.ID), sha, now, now); err != nil {
		return "", fmt.Errorf("insert attachment %s: %w", p.ID, err)
	}

	doc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		AttachmentSHA256: sha,
		Pages:            make([]docjson.Page, 0, 10),
	}
	maxPage := 0
	var curSection string
	for ord, ch := range p.Chunks {
		if ch.PageEnd > maxPage {
			maxPage = ch.PageEnd
		}
		sec := strings.TrimSpace(ch.SectionPath)
		if sec != "" && sec != curSection {
			curSection = sec
			doc.Blocks = append(doc.Blocks, docjson.Block{
				ID:    fmt.Sprintf("h-%d", ord),
				Type:  docjson.BlockHeading,
				Level: 1,
				Text:  sec,
				Spans: []docjson.Span{docjson.RectSpan(ch.PageStart, model.Rect{72.0, 90.0, 540.0, 110.0})},
			})
		}
		doc.Blocks = append(doc.Blocks, docjson.Block{
			ID:    fmt.Sprintf("b-%d", ord),
			Type:  docjson.BlockParagraph,
			Text:  ch.Text,
			Spans: []docjson.Span{docjson.RectSpan(ch.PageStart, model.Rect{72.0, 120.0, 540.0, 320.0})},
		})
	}
	for i := 0; i <= maxPage; i++ {
		doc.Pages = append(doc.Pages, docjson.Page{Index: i, Width: 612, Height: 792})
	}
	prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha, doc, now)
	if err != nil {
		return "", fmt.Errorf("prepare paper doc %s: %w", p.ID, err)
	}
	if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
		return "", fmt.Errorf("upsert paper doc %s: %w", p.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit seed tx: %w", err)
	}
	return paperID, nil
}
