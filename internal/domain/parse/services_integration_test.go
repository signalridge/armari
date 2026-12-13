//go:build external_integration

package parse

import (
	"context"
	"os"
	"testing"
)

func TestLiveGROBIDAndDoclingIntegration(t *testing.T) {
	pdfPath := os.Getenv("ARMARI_EXTERNAL_TEST_PDF")
	if pdfPath == "" {
		t.Skip("set ARMARI_EXTERNAL_TEST_PDF to run live GROBID/Docling integration test")
	}

	ctx := context.Background()

	g := NewGROBIDParser(GROBIDConfig{})
	if !g.Available(ctx) {
		t.Fatalf("live GROBID at %s not available", DefaultGROBIDURL)
	}
	gOut, err := g.ParseDetailed(ctx, pdfPath)
	if err != nil {
		t.Fatalf("live GROBID ParseDetailed: %v", err)
	}
	if gOut.Stats.Status != StatusOK || !gOut.Stats.Capabilities.HasCoords {
		t.Fatalf("unexpected live GROBID stats: %+v", gOut.Stats)
	}
	t.Logf("GROBID %s: blocks=%d refs=%d chars=%d pages_ok=%d",
		gOut.Result.Doc.ParserVersion, len(gOut.Result.Doc.Blocks), len(gOut.References),
		gOut.Stats.TextChars, gOut.Stats.PagesOK)

	d := NewDoclingParser(DoclingConfig{})
	if !d.Available(ctx) {
		t.Fatalf("live Docling at %s not available", DefaultDoclingURL)
	}
	dOut, err := d.ParseDetailed(ctx, pdfPath)
	if err != nil {
		t.Fatalf("live Docling ParseDetailed: %v", err)
	}
	if dOut.Stats.Status != StatusOK || !dOut.Stats.Capabilities.HasCoords {
		t.Fatalf("unexpected live Docling stats: %+v", dOut.Stats)
	}
	t.Logf("Docling %s: blocks=%d chars=%d pages_ok=%d tables=%v eqs=%v",
		dOut.Result.Doc.ParserVersion, len(dOut.Result.Doc.Blocks),
		dOut.Stats.TextChars, dOut.Stats.PagesOK,
		dOut.Stats.Capabilities.HasTables, dOut.Stats.Capabilities.HasEquations)
}
