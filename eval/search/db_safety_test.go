package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
)

func createSentinelDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sentinel.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sentinel db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE sentinel (id INTEGER PRIMARY KEY, val TEXT); INSERT INTO sentinel(id, val) VALUES (1, 'keep-me');`); err != nil {
		_ = db.Close()
		t.Fatalf("seed sentinel table: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sentinel db: %v", err)
	}
	return dbPath
}

func assertSentinelIntact(t *testing.T, dbPath string) {
	t.Helper()
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("sentinel db missing: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen sentinel db: %v", err)
	}
	defer db.Close()

	var val string
	if err := db.QueryRow(`SELECT val FROM sentinel WHERE id = 1`).Scan(&val); err != nil {
		t.Fatalf("sentinel table damaged or overwritten: %v", err)
	}
	if val != "keep-me" {
		t.Fatalf("sentinel val = %q, want %q", val, "keep-me")
	}
}

func TestC01_EvalNeverDeletesOrOverwritesExistingDB(t *testing.T) {
	t.Run("reuse-db with dataset does not seed or delete", func(t *testing.T) {
		dbPath := createSentinelDB(t)
		err := run(context.Background(), []string{
			"-db", dbPath,
			"-reuse-db",
			"-dataset", "/nonexistent/dataset.json",
		})
		if err == nil {
			t.Fatal("expected error when combining -reuse-db and -dataset")
		}
		if strings.Contains(err.Error(), "seed external dataset") {
			t.Fatalf("unexpectedly entered SeedExternalDataset: %v", err)
		}
		assertSentinelIntact(t, dbPath)
	})

	t.Run("invalid mode does not overwrite existing db", func(t *testing.T) {
		dbPath := createSentinelDB(t)
		err := run(context.Background(), []string{
			"-db", dbPath,
			"-mode", "invalid",
			"-papers", "1",
		})
		if err == nil {
			t.Fatal("expected error for invalid -mode")
		}
		assertSentinelIntact(t, dbPath)
	})

	t.Run("existing db without reuse-db is not overwritten", func(t *testing.T) {
		dbPath := createSentinelDB(t)
		err := run(context.Background(), []string{
			"-db", dbPath,
			"-mode", "perf",
			"-papers", "1",
			"-iters", "1",
		})
		if err == nil {
			t.Fatal("expected error when -db exists and -reuse-db is false")
		}
		assertSentinelIntact(t, dbPath)
	})

	t.Run("SeedSyntheticCorpus refuses existing db", func(t *testing.T) {
		dbPath := createSentinelDB(t)
		_, _, err := searcheval.SeedSyntheticCorpus(context.Background(), dbPath, searcheval.CorpusConfig{NumPapers: 1, NumFulltext: 1, ChunksPerPaper: 1})
		if err == nil {
			t.Fatal("expected SeedSyntheticCorpus to refuse existing db")
		}
		assertSentinelIntact(t, dbPath)
	})

	t.Run("SeedExternalDataset refuses existing db", func(t *testing.T) {
		dbPath := createSentinelDB(t)
		dsPath := filepath.Join(t.TempDir(), "ds.json")
		if err := os.WriteFile(dsPath, []byte(`{"papers":[],"queries":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := searcheval.SeedExternalDataset(context.Background(), dbPath, dsPath, 256)
		if err == nil {
			t.Fatal("expected SeedExternalDataset to refuse existing db")
		}
		assertSentinelIntact(t, dbPath)
	})

	t.Run("reuse-db with missing db fails cleanly", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.db")
		err := run(context.Background(), []string{
			"-db", missing,
			"-reuse-db",
			"-mode", "perf",
			"-iters", "1",
		})
		if err == nil {
			t.Fatal("expected error when -reuse-db points to nonexistent db")
		}
		if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
			t.Fatalf("missing db should not be created under -reuse-db, statErr=%v", statErr)
		}
	})

	t.Run("create new db then reuse-db preserves created db", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "created.db")
		if err := run(context.Background(), []string{
			"-db", dbPath,
			"-mode", "perf",
			"-papers", "10",
			"-fulltext", "4",
			"-chunks-per-paper", "2",
			"-iters", "1",
		}); err != nil {
			t.Fatalf("create run failed: %v", err)
		}
		if err := run(context.Background(), []string{
			"-db", dbPath,
			"-reuse-db",
			"-mode", "perf",
			"-iters", "1",
		}); err != nil {
			t.Fatalf("reuse run failed: %v", err)
		}
	})
}
