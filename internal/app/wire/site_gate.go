package wire

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape/sites"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// NewSiteRegistry constructs a sites.SiteRegistry backed by privacy, the shared
// scheduler ProviderPool for cross-request concurrency/429 pausing, and optional HTTP client.
func NewSiteRegistry(priv privacy.Checker, pool *sched.ProviderPool, client *http.Client) *sites.SiteRegistry {
	var limiter sites.ProviderLimiter
	if pool != nil {
		limiter = pool
	}
	return sites.NewSiteRegistry(nil, sites.SiteRegistryConfig{
		Privacy:    priv,
		Pool:       limiter,
		HTTPClient: client,
	})
}

// DeviceSiteOutboundGate implements ops.SiteOutboundGate backed by privacy.Checker
// and device.Store outbound approvals for PurposeSiteScrape (M-P-03, M-C-20, §13.3).
type DeviceSiteOutboundGate struct {
	Privacy   privacy.Checker
	Device    *device.Store
	LibraryID string
}

// AuthorizeSite verifies privacy policy and explicit per-(library, site_scrape, origin)
// outbound approval before allowing an HTTP request or redirect hop.
func (g *DeviceSiteOutboundGate) AuthorizeSite(ctx context.Context, targetURL string, hasPrivate bool) error {
	if g == nil || g.Privacy == nil || g.Device == nil {
		return errs.New(errs.CodePolicyDenied, "site outbound policy is not configured")
	}
	parsed, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return errs.New(errs.CodeInvalidArgument, "url must be a valid http or https URL")
	}

	meta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		Private: hasPrivate,
		Source:  "site:" + parsed.Hostname(),
		Purpose: privacy.PurposeSiteScrape,
	}
	if cc, ok := g.Privacy.(privacy.ContextChecker); ok {
		if err := cc.CheckContext(ctx, meta, parsed); err != nil {
			return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
	} else if err := g.Privacy.Check(meta, parsed); err != nil {
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	}

	libID := strings.TrimSpace(g.LibraryID)
	if libID == "" {
		return errs.New(errs.CodePolicyDenied, "library binding is required for outbound site approval")
	}
	approved, err := g.Device.IsOutboundApproved(ctx, libID, device.PurposeSiteScrape, parsed.String())
	if err != nil {
		return errs.Wrap(errs.CodePolicyDenied, fmt.Sprintf("check site approval: %v", err), err)
	}
	if !approved {
		origin, _ := device.NormalizeOrigin(parsed.String())
		return errs.New(
			errs.CodeConfirmationRequired,
			fmt.Sprintf("outbound site_scrape approval required for %s", origin),
		).WithDetail("purpose", device.PurposeSiteScrape).WithDetail("origin", origin)
	}
	return nil
}

// AutoBibWatcher listens to paper domain change events on bus and synchronizes
// device-local collection .bib exports (spec.md §6.4, M-P-25).
type AutoBibWatcher struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartAutoBibWatcher subscribes to event.DomainPaper on bus and syncs any bound
// collection .bib files for libraryID until ctx is canceled or Stop is called.
func StartAutoBibWatcher(ctx context.Context, bus *event.Bus, db *store.DB, dev *device.Store, libraryID string) *AutoBibWatcher {
	if bus == nil || db == nil || dev == nil || strings.TrimSpace(libraryID) == "" {
		return nil
	}
	wCtx, cancel := context.WithCancel(ctx)
	w := &AutoBibWatcher{cancel: cancel}
	sub := bus.Subscribe(32)

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer sub.Close()
		for {
			select {
			case <-wCtx.Done():
				return
			case env, ok := <-sub.C():
				if !ok {
					return
				}
				if env.Domain != event.DomainPaper {
					continue
				}
				_, _ = ops.SyncLibraryCollectionBibs(wCtx, db, dev, libraryID)
			}
		}
	}()
	return w
}

// Stop cancels the watcher and waits for its goroutine to exit.
func (w *AutoBibWatcher) Stop() {
	if w == nil {
		return
	}
	w.cancel()
	w.wg.Wait()
}
