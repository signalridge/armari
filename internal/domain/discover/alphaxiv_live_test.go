//go:build external_integration

package discover

import (
	"context"
	"os"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// TestAlphaXivLive talks to the real alphaXiv MCP server with an API key from
// ARMARI_LIVE_ALPHAXIV_KEY. One search consumes assistant quota of that account.
// Run: ARMARI_LIVE_ALPHAXIV_KEY=... go test -tags external_integration -run AlphaXivLive ./internal/domain/discover
func TestAlphaXivLive(t *testing.T) {
	key := os.Getenv("ARMARI_LIVE_ALPHAXIV_KEY")
	if key == "" {
		t.Skip("set ARMARI_LIVE_ALPHAXIV_KEY to run the live alphaXiv check")
	}
	p := NewAlphaXivProvider(SourceConfig{
		Enabled:   true,
		Privacy:   privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
		MCPBearer: staticBearer(key),
	})
	ctx, cancel := context.WithTimeout(context.Background(), p.Timeout())
	defer cancel()
	res, err := p.Search(ctx, Query{Keywords: "speculative decoding", Limit: 5})
	if err != nil {
		t.Fatalf("live Search: %v", err)
	}
	if len(res) == 0 || res[0].ArXivID == "" || res[0].Title == "" {
		t.Fatalf("expected live results with arXiv IDs, got %+v", res)
	}
}
