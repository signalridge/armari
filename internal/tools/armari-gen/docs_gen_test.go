package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
)

func TestGeneratedDocsUpToDate(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	docs, err := generateOperationsDocs(reg)
	if err != nil {
		t.Fatalf("generateOperationsDocs: %v", err)
	}
	repoRoot := filepath.Clean(filepath.Join("..", "..", ".."))
	for loc, want := range docs {
		path := filepath.Join(repoRoot, "docs", loc, "reference", "operations.md")
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v (run go run ./internal/tools/armari-gen)", path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s is out of date (run go run ./internal/tools/armari-gen)", path)
		}
	}
}
