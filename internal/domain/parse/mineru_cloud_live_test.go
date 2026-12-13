//go:build external_integration

package parse

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// TestMinerUCloudLive parses one PDF through the real mineru.net. It uploads the
// PDF and spends the account's daily page quota, so it runs only when the user
// supplies their own token and PDF; make check never runs it.
func TestMinerUCloudLive(t *testing.T) {
	token := os.Getenv("ARMARI_SECRET_MINERU_API_TOKEN")
	pdfPath := os.Getenv("ARMARI_EXTERNAL_TEST_PDF")
	if token == "" || pdfPath == "" {
		t.Skip("set ARMARI_SECRET_MINERU_API_TOKEN and ARMARI_EXTERNAL_TEST_PDF to run the live MinerU cloud test")
	}
	p := NewMinerUParser(MinerUConfig{
		HTTPClient: &http.Client{},
		Cloud: &MinerUCloudConfig{
			Token:         func(context.Context) (string, error) { return token, nil },
			WithJobOrigin: func(ctx context.Context, _ *url.URL) context.Context { return ctx },
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	out, err := p.ParseDetailed(ctx, pdfPath)
	if err != nil {
		t.Fatalf("live MinerU cloud ParseDetailed: %v", err)
	}
	if out.Stats.Status != StatusOK || !out.Stats.Capabilities.HasCoords {
		t.Fatalf("unexpected live MinerU cloud stats: %+v", out.Stats)
	}
	t.Logf("MinerU cloud: blocks=%d chars=%d pages_ok=%d tables=%v eqs=%v",
		len(out.Result.Doc.Blocks), out.Stats.TextChars, out.Stats.PagesOK,
		out.Stats.Capabilities.HasTables, out.Stats.Capabilities.HasEquations)
}
