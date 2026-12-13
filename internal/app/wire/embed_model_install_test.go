package wire

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/eval/evalpaths"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// A model that appears on disk after the container started (offline
// `armari embed import` in another process) must start the embeddings by
// itself: chunks written while the model was missing get vectors without a
// manual index rebuild.
func TestBuiltinModelImportedOfflineStartsEmbeddings(t *testing.T) {
	evalModelDir := filepath.Join(evalpaths.ModelsDir(), "cache", "minishlab--potion-multilingual-128M")
	if _, err := os.Stat(filepath.Join(evalModelDir, "tokenizer.json")); err != nil {
		t.Skipf("offline potion model not available at %s (set %s or copy it to <user cache>/armari-eval/models): %v", evalModelDir, evalpaths.EnvModels, err)
	}
	ctx := context.Background()
	dataDir := t.TempDir()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	if !c.builtinEmbedModelMissing() {
		t.Fatal("model must start as missing")
	}
	if c.adoptInstalledBuiltinModel() {
		t.Fatal("nothing to adopt while the model is absent")
	}

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Late Model", CitationKey: "late2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, ordinal, kind, section_path, text, token_count, content_hash)
			VALUES(?, 0, 'abstract', 'Abstract', 'neural networks for speech recognition', 5, 'h1')`, p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := modelstore.ImportLocalModel(c.resolveModelsVaultRoot(), "minishlab/potion-multilingual-128M", evalModelDir); err != nil {
		t.Fatalf("ImportLocalModel: %v", err)
	}
	// Verifying the freshly imported model adopts it, in the background.
	res, err := c.VerifyModel(ctx, "minishlab/potion-multilingual-128M", false, false)
	if err != nil || !res.Verified {
		t.Fatalf("VerifyModel: %+v, %v", res, err)
	}
	for end := time.Now().Add(30 * time.Second); c.builtinEmbedModelMissing(); {
		if time.Now().After(end) {
			t.Fatal("missing flag must clear after adoption")
		}
		time.Sleep(50 * time.Millisecond)
	}

	deadline := time.Now().Add(60 * time.Second)
	for {
		var n int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings e JOIN chunks ch ON ch.id = e.chunk_id WHERE ch.paper_id = ?`, p.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			jobs, _ := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Kinds: []string{model.JobEmbed}, Limit: 10})
			t.Fatalf("no embeddings after model import; embed jobs: %+v", jobs)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
