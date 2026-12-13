//go:build live

package extract_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/store"
)

const defaultOpenCodeGoLiveModel = "deepseek-v4.1-flash"

type metadataFixtureFile struct {
	Cases []struct {
		ID        string `json:"id"`
		Filename  string `json:"filename"`
		FirstPage struct {
			Text string `json:"Text"`
		} `json:"firstPage"`
	} `json:"cases"`
}

func loadRealArXivAbstractFixture(t *testing.T) (title, abstract string) {
	t.Helper()
	fixturePath := filepath.Join("..", "..", "..", "testdata", "metadata", "cases.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read metadata fixture %s: %v", fixturePath, err)
	}
	var doc metadataFixtureFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse metadata fixture: %v", err)
	}
	for _, c := range doc.Cases {
		if c.ID != "arxiv_01" {
			continue
		}
		text := strings.ReplaceAll(c.FirstPage.Text, "\uFFFD", "")
		start := strings.Index(text, "Abstract")
		end := strings.Index(text, "Index Terms")
		if start < 0 || end <= start {
			t.Fatalf("could not locate abstract boundaries in arxiv_01 fixture")
		}
		abs := strings.TrimSpace(text[start:end])
		abs = strings.TrimPrefix(abs, "Abstract—")
		abs = strings.TrimPrefix(abs, "Abstract-")
		abs = strings.Join(strings.Fields(abs), " ")
		return "MicroSDF: Microfacet-Driven Hybrid Neural SDFs for Mixed-Reflectance Surface Reconstruction", abs
	}
	t.Fatalf("arxiv_01 case not found in %s", fixturePath)
	return "", ""
}

// TestOpenCodeGoLivePaperCardExtraction exercises armari's full extraction
// pipeline against the real OpenCode Go endpoint on a real arXiv abstract.
//
// Run explicitly with:
//
//	OPENCODE_API_KEY=... go test -tags live -v -run TestOpenCodeGoLivePaperCardExtraction ./internal/domain/extract
func TestOpenCodeGoLivePaperCardExtraction(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("OPENCODE_GO_API_KEY"))
	}
	if apiKey == "" {
		t.Skip("OPENCODE_API_KEY not set; skipping live OpenCode Go test")
	}
	model := strings.TrimSpace(os.Getenv("OPENCODE_GO_MODEL"))
	if model == "" {
		model = defaultOpenCodeGoLiveModel
	}

	title, abstract := loadRealArXivAbstractFixture(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc, err := extract.NewService(db, extract.ServiceConfig{
		ContextWithPaper: func(c context.Context, paperID string, isPrivate bool) context.Context {
			return privacy.WithRequestMeta(c, privacy.RequestMeta{
				Kind:    privacy.KindLLM,
				PaperID: paperID,
				Private: isPrivate,
				Source:  "live-test",
			})
		},
	})
	if err != nil {
		t.Fatalf("extract.NewService: %v", err)
	}
	if err := svc.EnsureBuiltinSchemas(ctx); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}

	const paperID = "live-arxiv-01"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, title, abstract, type, private, added_at, updated_at)
		VALUES (?, 1, ?, ?, 'article', 0, 1700000000000, 1700000000000)
	`, paperID, title, abstract); err != nil {
		t.Fatalf("insert paper: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO chunks (paper_id, kind, section_path, ordinal, text, token_count)
		VALUES (?, 'abstract', 'Abstract', 0, ?, 200)
	`, paperID, abstract); err != nil {
		t.Fatalf("insert abstract chunk: %v", err)
	}

	policy := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	baseURL := config.DefaultLLMBaseURL("openai-compatible", "opencodego")
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse baseURL: %v", err)
	}
	if err := policy.ConfirmNonLoopback(privacy.KindLLM, u.Scheme+"://"+u.Host); err != nil {
		t.Fatalf("ConfirmNonLoopback: %v", err)
	}
	privMgr := privacy.NewManager(policy)

	client, err := llm.NewClient(llm.ClientConfig{
		Provider:         "openai-compatible",
		Preset:           "opencodego",
		Model:            model,
		AppVersion:       "0.1.0",
		SecretRef:        "opencodego-live",
		Secrets:          llm.SecretFunc(func(context.Context, string) (string, error) { return apiKey, nil }),
		AllowNonLoopback: true,
		Privacy:          privMgr,
	})
	if err != nil {
		t.Fatalf("llm.NewClient(opencodego): %v", err)
	}

	view, err := svc.ExtractPaper(ctx, paperID, extract.BuiltinPaperCardSchemaID, client, extract.ExtractOptions{Force: true})
	if err != nil {
		t.Fatalf("ExtractPaper(opencodego, model=%s): %v", model, err)
	}
	if !view.Extracted {
		t.Fatalf("expected Extracted=true")
	}

	var card extract.PaperCard
	if err := json.Unmarshal(view.Data, &card); err != nil {
		t.Fatalf("unmarshal PaperCard: %v (raw=%s)", err, string(view.Data))
	}
	if strings.TrimSpace(card.TLDR) == "" {
		t.Fatalf("expected non-empty TLDR in card: %+v", card)
	}
	if strings.TrimSpace(card.ResearchProblem) == "" {
		t.Fatalf("expected non-empty ResearchProblem in card: %+v", card)
	}
	if len(card.Methods) == 0 && len(card.Contributions) == 0 {
		t.Fatalf("expected extracted methods or contributions in card: %+v", card)
	}

	t.Logf("OpenCode Go live extraction succeeded (model=%s, paper_type=%s, methods=%d, datasets=%d, evidence=%d)",
		view.Model, card.PaperType, len(card.Methods), len(card.Datasets), len(view.Evidence))
	t.Logf("TLDR: %s", card.TLDR)
}
