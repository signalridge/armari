package sites

import (
	"regexp"

	"github.com/signalridge/armari/internal/domain/scrape"
)

// Shared scrape types and helpers; domain/scrape owns them (see scrape/siteapi.go).
type (
	// Patch is the scraped metadata patch produced by site parsers.
	Patch = scrape.Patch
	// ScrapeError is the classified error returned by scrapers.
	ScrapeError = scrape.ScrapeError
)

// ErrInvalidInput is returned for unusable site requests.
var ErrInvalidInput = scrape.ErrInvalidInput

const defaultUserAgent = scrape.DefaultUserAgent

var (
	cleanText       = scrape.CleanText
	setPatchOA      = scrape.SetPatchOA
	splitAuthorName = scrape.SplitAuthorName
	sleepCtx        = scrape.SleepCtx
	parseRetryAfter = scrape.ParseRetryAfter

	xmlTagRe = regexp.MustCompile(`<[^>]+>`)
)
