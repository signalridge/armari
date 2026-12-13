package searcheval

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/app/eval/evalpaths"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
)

func TestResolveDefaultVaultRootDoesNotUseLiveDataDir(t *testing.T) {
	t.Setenv("ARMARI_MODELS_DIR", "")
	t.Setenv(evalpaths.EnvModels, "")
	liveDataDir, err := config.DataDir()
	if err != nil {
		t.Fatalf("config.DataDir: %v", err)
	}
	got, err := resolveDefaultVaultRoot("")
	if err != nil {
		t.Fatalf("resolveDefaultVaultRoot empty: %v", err)
	}
	if strings.HasPrefix(got, liveDataDir) {
		t.Fatalf("resolveDefaultVaultRoot(%q) leaked into live DataDir %q", got, liveDataDir)
	}
	if want := evalpaths.ModelsDir(); got != want {
		t.Fatalf("resolveDefaultVaultRoot = %q, want evalpaths.ModelsDir() %q", got, want)
	}
	override := filepath.Join(t.TempDir(), "eval-models")
	t.Setenv(evalpaths.EnvModels, override)
	if gotEnv, err := resolveDefaultVaultRoot(""); err != nil || gotEnv != override {
		t.Fatalf("resolveDefaultVaultRoot with %s = %q, %v; want %q", evalpaths.EnvModels, gotEnv, err, override)
	}
	explicit := filepath.Join(t.TempDir(), "custom-vault")
	gotExplicit, err := resolveDefaultVaultRoot(explicit)
	if err != nil {
		t.Fatalf("resolveDefaultVaultRoot explicit: %v", err)
	}
	if gotExplicit != explicit {
		t.Fatalf("resolveDefaultVaultRoot explicit = %q, want %q", gotExplicit, explicit)
	}
}

func TestNewEvalDownloadClientRespectsPrivacyGate(t *testing.T) {
	// Without allowNonLoopback, constructing the model-download client must fail privacy confirmation.
	if c, err := newEvalDownloadClient(false); err == nil || !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
		t.Fatalf("expected ErrNonLoopbackUnconfirmed without allowNonLoopback, got client=%v err=%v", c, err)
	}

	dlClient, err := newEvalDownloadClient(true)
	if err != nil {
		t.Fatalf("newEvalDownloadClient(true): %v", err)
	}

	// Missing RequestMeta must be denied before hitting network.
	noMetaReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://huggingface.co/test/model", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := dlClient.Do(noMetaReq)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected ErrDenied without RequestMeta, got resp=%v err=%v", resp, err)
	}

	// Private: true in RequestMeta must be denied by privacy policy before hitting network.
	privCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind:    privacy.KindModelDownload,
		Private: true,
	})
	privReq, err := http.NewRequestWithContext(privCtx, http.MethodGet, "https://huggingface.co/test/model", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = dlClient.Do(privReq)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !errors.Is(err, privacy.ErrPrivatePaper) {
		t.Fatalf("expected ErrPrivatePaper with Private RequestMeta, got resp=%v err=%v", resp, err)
	}

	// Loopback SSRF target must be rejected by hardened modelstore download client.
	dlCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind: privacy.KindModelDownload,
	})
	ssrfReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, "https://127.0.0.1/model.onnx", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = dlClient.Do(ssrfReq)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("expected loopback SSRF download URL to be rejected, got nil error")
	}

	// Redirect from loopback to an unapproved host must fail KindEmbed privacy policy.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://unapproved.example.com/v1/embeddings", http.StatusFound)
	}))
	defer redirSrv.Close()

	embedCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind: privacy.KindEmbed,
	})
	wrappedEmbed := privacy.WrapClient(&http.Client{}, newRemoteEmbedPrivacyChecker("https://approved.example.com/v1", true))
	redirReq, err := http.NewRequestWithContext(embedCtx, http.MethodGet, redirSrv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = wrappedEmbed.Do(redirReq)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
		t.Fatalf("expected redirect to unapproved host to fail with ErrNonLoopbackUnconfirmed, got resp=%v err=%v", resp, err)
	}
}

func TestPrivatePaperBlockedOnNonLoopbackEmbedder(t *testing.T) {
	ctx := context.Background()
	remoteURL := "https://embed.example.com/v1"
	remoteEmb, err := embed.NewRemote(embed.RemoteConfig{
		Provider:         "openai-compatible",
		BaseURL:          remoteURL,
		AllowNonLoopback: true,
		Privacy:          newRemoteEmbedPrivacyChecker(remoteURL, true),
		Model:            embed.ModelConfig{Name: "test-embed", Dim: 4},
	})
	if err != nil {
		t.Fatalf("embed.NewRemote: %v", err)
	}

	tmpDir := t.TempDir()
	privDatasetPath := filepath.Join(tmpDir, "priv_dataset.json")
	if err := os.WriteFile(privDatasetPath, []byte(`{
		"papers": [
			{
				"id": "priv-1",
				"title": "Confidential Manuscript",
				"abstract": "Should never leave localhost.",
				"private": true,
				"chunks": ["Confidential text chunk."]
			}
		],
		"queries": []
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmpDir, "eval.db")
	_, _, _, err = SeedExternalDatasetWithStats(ctx, dbPath, privDatasetPath, 4, remoteEmb)
	if err == nil || !errors.Is(err, privacy.ErrPrivatePaper) {
		t.Fatalf("expected ErrPrivatePaper when seeding private paper to non-loopback embedder, got %v", err)
	}

	// Verify private flag is also persisted to the papers SQLite table when local embedder is used.
	localDatasetPath := filepath.Join(tmpDir, "local_dataset.json")
	if err := os.WriteFile(localDatasetPath, []byte(`{
		"papers": [
			{
				"id": "priv-1",
				"title": "Confidential Manuscript",
				"abstract": "Should never leave localhost.",
				"private": true,
				"chunks": ["Confidential text chunk."]
			},
			{
				"id": "pub-1",
				"title": "Public Manuscript",
				"abstract": "Public abstract.",
				"private": false,
				"chunks": ["Public text chunk."]
			}
		],
		"queries": []
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dbLocalPath := filepath.Join(tmpDir, "local.db")
	localEmb := NewSynthEmbedder(4)
	if _, _, _, err := SeedExternalDatasetWithStats(ctx, dbLocalPath, localDatasetPath, 4, localEmb); err != nil {
		t.Fatalf("SeedExternalDatasetWithStats local: %v", err)
	}
	dbLocal, err := sql.Open("sqlite", dbLocalPath)
	if err != nil {
		t.Fatalf("sql.Open local: %v", err)
	}
	defer func() { _ = dbLocal.Close() }()

	var privVal, pubVal int
	if err := dbLocal.QueryRow(`SELECT private FROM papers WHERE id = ?`, "priv-1").Scan(&privVal); err != nil {
		t.Fatalf("query priv-1: %v", err)
	}
	if err := dbLocal.QueryRow(`SELECT private FROM papers WHERE id = ?`, "pub-1").Scan(&pubVal); err != nil {
		t.Fatalf("query pub-1: %v", err)
	}
	if privVal != 1 || pubVal != 0 {
		t.Fatalf("persisted private flags = (%d, %d), want (1, 0)", privVal, pubVal)
	}
}

func TestLoadExternalDatasetMissingChunkFileAndTraversalError(t *testing.T) {
	t.Run("missing_chunk_file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "papers"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{
			"papers": [{"id": "missing-1", "title": "Missing Chunk Paper", "abstract": "Abs"}]
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "queries.json"), []byte(`{"queries": []}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadExternalDataset(dir); err == nil {
			t.Fatal("expected error for missing paper chunk file, got nil")
		}
	})

	t.Run("path_traversal_rejected", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(root, "secret.json")
		if err := os.WriteFile(outside, []byte(`{"chunks":["stolen"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		dsDir := filepath.Join(root, "ds")
		if err := os.MkdirAll(filepath.Join(dsDir, "papers"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dsDir, "manifest.json"), []byte(`{
			"papers": [{"id": "../../secret", "title": "Evil", "abstract": "Abs"}]
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dsDir, "queries.json"), []byte(`{"queries": []}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadExternalDataset(dsDir); err == nil {
			t.Fatal("expected path traversal paper id to return error, got nil")
		}
	})

	t.Run("zero_chunks_in_paper_file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "papers"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{
			"papers": [{"id": "empty-1", "title": "Empty", "abstract": "Abs"}]
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "queries.json"), []byte(`{"queries": []}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "papers", "empty-1.json"), []byte(`{"chunks":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadExternalDataset(dir); err == nil {
			t.Fatal("expected zero-chunk paper file to return error, got nil")
		}
	})
}

func TestPassageRecallAndMRREmptyQuotesFiltered(t *testing.T) {
	passages := []string{
		"Alpha model achieves 91.2% accuracy on DocVQA.",
		"Unrelated passage.",
	}
	recall, mrr := PassageRecallAndMRR(passages, []string{"", "   ", "91.2% accuracy"}, 5)
	if recall != 1.0 || mrr != 1.0 {
		t.Fatalf("PassageRecallAndMRR with blank quotes = (%v, %v), want (1.0, 1.0)", recall, mrr)
	}
	recallEmpty, mrrEmpty := PassageRecallAndMRR(passages, []string{"", " \t\n "}, 5)
	if recallEmpty != 0 || mrrEmpty != 0 {
		t.Fatalf("PassageRecallAndMRR all-blank quotes = (%v, %v), want (0, 0)", recallEmpty, mrrEmpty)
	}
}
