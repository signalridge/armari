package wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/secret"
)

func (c *Container) buildScrapers(ctx context.Context) []scrape.Scraper {
	srcCfg := scrape.DefaultAllSourcesConfig(c.Privacy)
	if c.Config != nil {
		if mailto := strings.TrimSpace(c.Config.Snapshot().Config.Privacy.CrossrefMailto); mailto != "" {
			srcCfg.Crossref.CrossrefMailto = mailto
		}
	}
	if s2Key := c.resolveDiscoverSecret(ctx, secret.SlotSemanticScholarAPIKey); s2Key != "" {
		srcCfg.SemanticScholar.SemanticScholarAPIKey = s2Key
	}
	srcCfg.PubMedAPIKey = c.resolveDiscoverSecret(ctx, secret.SlotPubMedAPIKey)
	if c.httpTransport != nil {
		client := &http.Client{Transport: c.httpTransport, Timeout: 10 * time.Second}
		for _, sc := range []*scrape.SourceConfig{
			&srcCfg.ArXiv,
			&srcCfg.Crossref,
			&srcCfg.DBLP,
			&srcCfg.OpenAlex,
			&srcCfg.SemanticScholar,
			&srcCfg.PubMed,
		} {
			sc.HTTPClient = client
			sc.DisableRateLimit = true
			sc.MaxRetries = 0
		}
	}
	if c.ScrapersOverride != nil {
		return c.ScrapersOverride(srcCfg)
	}

	h := sha256.New()
	_, _ = h.Write([]byte(srcCfg.Crossref.CrossrefMailto))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(srcCfg.SemanticScholar.SemanticScholarAPIKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(srcCfg.PubMedAPIKey))
	_, _ = h.Write([]byte{0})
	if c.httpTransport != nil {
		_, _ = h.Write([]byte("custom-transport"))
	}
	fp := hex.EncodeToString(h.Sum(nil))

	c.scrapersMu.Lock()
	defer c.scrapersMu.Unlock()
	if len(c.scrapers) > 0 && c.scrapersCfgHash == fp {
		return c.scrapers
	}
	built := scrape.NewDefaultScrapers(srcCfg)
	c.scrapers = built
	c.scrapersCfgHash = fp
	return built
}
