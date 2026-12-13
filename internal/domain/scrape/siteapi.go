package scrape

import (
	"context"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

// This file is the small surface domain/scrape/sites builds on: the shared
// patch/error types stay here, together with the few text and HTTP helpers that
// the source scrapers and the per-site translators both need.

// DefaultUserAgent is the User-Agent sent by every scraper HTTP request.
const DefaultUserAgent = defaultUserAgent

// CleanText unescapes HTML entities and collapses whitespace.
func CleanText(s string) string { return provider.CleanText(s) }

// SetPatchOA records verified open-access evidence on p for an https PDF URL.
func SetPatchOA(p *Patch, rawURL, source, criterion string) { setPatchOA(p, rawURL, source, criterion) }

// SplitAuthorName parses a display name such as "Ashish Vaswani" or
// "Vaswani, Ashish" into a creator.
func SplitAuthorName(raw, orcid string) model.Creator { return provider.SplitAuthorName(raw, orcid) }

// SleepCtx waits for d or until ctx is done.
func SleepCtx(ctx context.Context, d time.Duration) error { return sleepCtx(ctx, d) }

// ParseRetryAfter parses a Retry-After header value (seconds or HTTP date).
func ParseRetryAfter(val string) time.Duration { return parseRetryAfter(val) }
