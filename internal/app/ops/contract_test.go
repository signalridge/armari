package ops_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/op/gen"
	"github.com/signalridge/armari/internal/app/ops"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root containing go.mod")
		}
		dir = parent
	}
}

func TestContractSnapshotAndTSAreUpToDateAndDeterministic(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	if err := op.ValidateRegistryContracts(reg); err != nil {
		t.Fatalf("ValidateRegistryContracts: %v", err)
	}

	snap1, err := gen.GenerateSnapshot(reg)
	if err != nil {
		t.Fatalf("GenerateSnapshot 1: %v", err)
	}
	snap2, err := gen.GenerateSnapshot(reg)
	if err != nil {
		t.Fatalf("GenerateSnapshot 2: %v", err)
	}
	if !bytes.Equal(snap1, snap2) {
		t.Fatal("GenerateSnapshot is not deterministic")
	}

	ts1, err := gen.GenerateTypeScript(reg)
	if err != nil {
		t.Fatalf("GenerateTypeScript 1: %v", err)
	}
	ts2, err := gen.GenerateTypeScript(reg)
	if err != nil {
		t.Fatalf("GenerateTypeScript 2: %v", err)
	}
	if !bytes.Equal(ts1, ts2) {
		t.Fatal("GenerateTypeScript is not deterministic")
	}

	root := repoRoot(t)
	committedSnap, err := os.ReadFile(filepath.Join(root, "contracts", "ops.lock.json"))
	if err != nil {
		t.Fatalf("read committed contracts/ops.lock.json: %v (run go run ./cmd/armari-gen)", err)
	}
	if !bytes.Equal(committedSnap, snap1) {
		t.Fatal("contracts/ops.lock.json is out of date; run: go run ./cmd/armari-gen")
	}

	committedTS, err := os.ReadFile(filepath.Join(root, "src", "api", "ops.gen.ts"))
	if err != nil {
		t.Fatalf("read committed src/api/ops.gen.ts: %v (run go run ./cmd/armari-gen)", err)
	}
	if !bytes.Equal(committedTS, ts1) {
		t.Fatal("src/api/ops.gen.ts is out of date; run: go run ./cmd/armari-gen")
	}
}
