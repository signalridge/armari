package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
)

func TestOfflineMetadataEvalReplay(t *testing.T) {
	testdataDir := filepath.Join("..", "..", "testdata", "metadata")
	ds, err := metadataeval.LoadDataset(testdataDir)
	if err != nil {
		t.Fatalf("LoadDataset(%q): %v", testdataDir, err)
	}
	report, err := metadataeval.EvaluateDataset(context.Background(), ds, testdataDir)
	if err != nil {
		t.Fatalf("EvaluateDataset: %v", err)
	}
	if report.PositiveTotal < 50 {
		t.Errorf("PositiveTotal = %d, want >= 50", report.PositiveTotal)
	}
	if report.NegativeTotal < 15 {
		t.Errorf("NegativeTotal = %d, want >= 15", report.NegativeTotal)
	}
	if report.AllFourRate < 0.90 {
		t.Errorf("AllFourRate = %.3f (%d/%d), want >= 0.90 (spec.md §6.2)", report.AllFourRate, report.AllFourCorrect, report.PositiveTotal)
	}
	if report.FalseAutoMatches > 1 {
		t.Errorf("FalseAutoMatches = %d, want <= 1 (spec.md §6.2)", report.FalseAutoMatches)
	}
}
