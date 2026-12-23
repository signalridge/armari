// Command armari-gen generates the committed contract snapshot and the
// TypeScript files under src/api (ops, actions, error codes).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/op/gen"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
)

func main() {
	snapshotPath := flag.String("snapshot", filepath.Join("contracts", "ops.lock.json"), "output path for contract snapshot JSON")
	tsPath := flag.String("ts", filepath.Join("src", "api", "ops.gen.ts"), "output path for generated TypeScript client types")
	actionsPath := flag.String("actions", filepath.Join("src", "api", "actions.gen.ts"), "output path for generated TypeScript UI action table")
	errsPath := flag.String("errs", filepath.Join("src", "api", "errs.gen.ts"), "output path for generated TypeScript error code list")
	opsEnPath := flag.String("ops-en", filepath.Join("docs", "en", "reference", "operations.md"), "output path for generated English operations reference")
	opsZhPath := flag.String("ops-zh", filepath.Join("docs", "zh", "reference", "operations.md"), "output path for generated Chinese operations reference")
	opsJaPath := flag.String("ops-ja", filepath.Join("docs", "ja", "reference", "operations.md"), "output path for generated Japanese operations reference")
	checkOnly := flag.Bool("check", false, "verify committed files match regenerated output without writing")
	flag.Parse()

	docPaths := map[string]string{
		"en": *opsEnPath,
		"zh": *opsZhPath,
		"ja": *opsJaPath,
	}
	if err := run(*snapshotPath, *tsPath, *actionsPath, *errsPath, docPaths, *checkOnly); err != nil {
		fmt.Fprintf(os.Stderr, "armari-gen: %v\n", err)
		os.Exit(1)
	}
}

func run(snapshotPath, tsPath, actionsPath, errsPath string, docPaths map[string]string, checkOnly bool) error {
	reg, err := ops.ContractRegistry()
	if err != nil {
		return fmt.Errorf("build contract registry: %w", err)
	}

	snapBytes, err := gen.GenerateSnapshot(reg)
	if err != nil {
		return fmt.Errorf("generate snapshot: %w", err)
	}
	tsBytes, err := gen.GenerateTypeScript(reg)
	if err != nil {
		return fmt.Errorf("generate typescript: %w", err)
	}
	actionsBytes, err := actions.GenerateTypeScript()
	if err != nil {
		return fmt.Errorf("generate actions typescript: %w", err)
	}

	errsBytes := errs.GenerateTypeScript()
	docBytes, err := generateOperationsDocs(reg)
	if err != nil {
		return fmt.Errorf("generate operations docs: %w", err)
	}

	if checkOnly {
		if err := verifyFile(snapshotPath, snapBytes); err != nil {
			return err
		}
		if err := verifyFile(tsPath, tsBytes); err != nil {
			return err
		}
		if err := verifyFile(actionsPath, actionsBytes); err != nil {
			return err
		}
		if err := verifyFile(errsPath, errsBytes); err != nil {
			return err
		}
		for loc, path := range docPaths {
			if err := verifyFile(path, docBytes[loc]); err != nil {
				return err
			}
		}
		return nil
	}

	if err := writeAtomic(snapshotPath, snapBytes); err != nil {
		return err
	}
	if err := writeAtomic(tsPath, tsBytes); err != nil {
		return err
	}
	if err := writeAtomic(actionsPath, actionsBytes); err != nil {
		return err
	}
	if err := writeAtomic(errsPath, errsBytes); err != nil {
		return err
	}
	for loc, path := range docPaths {
		if err := writeAtomic(path, docBytes[loc]); err != nil {
			return err
		}
	}
	return nil
}

func verifyFile(path string, want []byte) error {
	got, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w (run go run ./internal/tools/armari-gen)", path, err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%s is out of date (run go run ./internal/tools/armari-gen)", path)
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
