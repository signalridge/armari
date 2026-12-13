package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// retractionChecker returns the shared retraction checker, rebuilt when the
// Crossref mailto or the OpenAlex key changes. Its transport is the same one
// the scrapers use, so tests and proxies apply to both.
func (c *Container) retractionChecker(ctx context.Context) *retraction.Checker {
	mailto := ""
	if c.Config != nil {
		mailto = strings.TrimSpace(c.Config.Snapshot().Config.Privacy.CrossrefMailto)
	}
	key := c.resolveDiscoverSecret(ctx, secret.SlotOpenAlexAPIKey)
	fp := mailto + "\x00" + key

	c.retractionMu.Lock()
	defer c.retractionMu.Unlock()
	if c.retraction != nil && c.retractionFP == fp {
		return c.retraction
	}
	cfg := retraction.Config{
		Privacy:        c.Privacy,
		Authorizer:     &retractionAuthorizer{c: c},
		CrossrefMailto: mailto,
		OpenAlexAPIKey: key,
	}
	if c.Sched != nil {
		cfg.Limiter = retractionLimiter{pool: c.Sched.Pool()}
	}
	if c.httpTransport != nil {
		cfg.HTTPClient = &http.Client{Transport: c.httpTransport, Timeout: 10 * time.Second}
		cfg.DisableRateLimit = true
	}
	c.retraction = retraction.NewChecker(cfg)
	c.retractionFP = fp
	return c.retraction
}

// retractionLimiter maps the checker's sources onto the pool keys the rest of
// the app uses, so a cooldown applies in both directions: Crossref shares the
// "scrape" key with metadata scraping, OpenAlex the "openalex" key with the graph.
type retractionLimiter struct{ pool *sched.ProviderPool }

func (retractionLimiter) key(source string) string {
	if source == retraction.SourceCrossref {
		return "scrape"
	}
	return source
}

func (l retractionLimiter) Acquire(ctx context.Context, source string, priority int) (func(), error) {
	return l.pool.Acquire(ctx, l.key(source), priority)
}

func (l retractionLimiter) Pause(source string, d time.Duration) time.Time {
	return l.pool.Pause(l.key(source), d)
}

// retractionAuthorizer enforces the same outbound rules as metadata scraping:
// private papers never leave the machine, offline libraries make no request,
// and every request (and redirect hop) passes the privacy policy under the
// metadata purpose, whose origin approvals are part of that policy.
type retractionAuthorizer struct{ c *Container }

func (a *retractionAuthorizer) Authorize(ctx context.Context, req retraction.AuthRequest) error {
	if req.Private {
		return privacy.ErrPrivatePaper
	}
	if pid := strings.TrimSpace(req.PaperID); pid != "" && a.c.DB != nil && a.c.DB.Reader() != nil {
		var priv int
		err := a.c.DB.Reader().QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ? AND deleted_at IS NULL`, pid).Scan(&priv)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: paper %s not found", retraction.ErrApprovalRequired, pid)
			}
			return fmt.Errorf("%w: verify paper privacy: %v", retraction.ErrApprovalRequired, err)
		}
		if priv != 0 {
			return privacy.ErrPrivatePaper
		}
	}
	u, err := url.Parse(strings.TrimSpace(req.TargetURL))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("%w: invalid target URL %q", retraction.ErrApprovalRequired, req.TargetURL)
	}
	if a.c.Privacy == nil {
		return fmt.Errorf("%w: privacy manager not configured", retraction.ErrApprovalRequired)
	}
	if err := a.c.Privacy.CheckContext(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: req.PaperID,
		Source:  req.Source,
		Purpose: privacy.PurposeMetadata,
	}, u); err != nil {
		return fmt.Errorf("%w: %v", retraction.ErrApprovalRequired, err)
	}
	if a.c.Device != nil {
		libID := strings.TrimSpace(req.LibraryID)
		if libID == "" {
			libID = strings.TrimSpace(a.c.LibraryID)
		}
		if libID != "" {
			lb, err := a.c.Device.GetLibrary(ctx, libID)
			if err != nil {
				return fmt.Errorf("%w: load library binding %q: %v", retraction.ErrApprovalRequired, libID, err)
			}
			if lb.NetworkMode == device.NetworkOffline || lb.NetworkMode == device.NetworkNoUpstream {
				return fmt.Errorf("%w: library network mode is %s", retraction.ErrApprovalRequired, lb.NetworkMode)
			}
		}
	}
	return nil
}
