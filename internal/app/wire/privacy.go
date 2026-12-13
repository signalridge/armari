package wire

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
)

// BuildPrivacyPolicySnapshot reads the privacy policy and combined revision
// across config.Manager.Generation() and device.Store.PolicyRevision().
func BuildPrivacyPolicySnapshot(ctx context.Context, cfgMgr *config.Manager, devStore *device.Store, libraryID string) (privacy.Policy, int64, error) {
	var (
		cfgGen uint64
		cfg    config.Config
	)
	if cfgMgr != nil {
		snap := cfgMgr.Snapshot()
		cfgGen = snap.Generation
		cfg = snap.Config
	} else {
		cfg = config.DefaultConfig()
	}

	var devRev int64
	resolvedLibraryID := strings.TrimSpace(libraryID)
	effectiveMode := cfg.Privacy.DefaultNetworkMode
	if devStore != nil {
		r, err := devStore.PolicyRevision(ctx)
		if err != nil {
			return privacy.DefaultPolicy(privacy.ModeOffline), 0, fmt.Errorf("wire: read device policy revision: %w", err)
		}
		devRev = r
		if resolvedLibraryID != "" {
			b, err := devStore.GetLibrary(ctx, resolvedLibraryID)
			if err == nil {
				resolvedLibraryID = b.ID
				effectiveMode = config.NetworkMode(b.NetworkMode)
			} else if !errors.Is(err, device.ErrNotFound) {
				return privacy.DefaultPolicy(privacy.ModeOffline), 0, fmt.Errorf("wire: read library binding %q: %w", resolvedLibraryID, err)
			}
		}
	}

	if !effectiveMode.Valid() {
		return privacy.DefaultPolicy(privacy.ModeOffline), combinePolicyRevision(cfgGen, devRev), fmt.Errorf("wire: invalid network mode %q", effectiveMode)
	}

	p := privacy.DefaultPolicy(toPrivacyNetworkMode(effectiveMode))
	p.NoUpstream = effectiveMode == config.NetworkNoUpstream
	if !cfg.Privacy.ScrapeIdentifier {
		p.DisabledKinds[privacy.KindScrapeIdentifier] = true
	}
	if !cfg.Privacy.ScrapeTitle {
		p.DisabledKinds[privacy.KindScrapeTitle] = true
	}
	if !cfg.Privacy.DownloadPDF {
		p.DisabledKinds[privacy.KindFetchPDF] = true
	}
	if !cfg.Privacy.LayoutParse {
		p.DisabledKinds[privacy.KindParse] = true
	}
	if !cfg.Privacy.Embedding {
		p.DisabledKinds[privacy.KindEmbed] = true
		p.DisabledKinds[privacy.KindModelDownload] = true
	}
	if !cfg.Privacy.Extract {
		p.DisabledKinds[privacy.KindLLM] = true
	}
	if !cfg.Privacy.UpdateCheck {
		p.DisabledKinds[privacy.KindUpdateCheck] = true
	}

	syncApproved := false
	type approvalKey struct{ purpose, origin string }
	active := map[approvalKey]bool{}
	revoked := map[approvalKey]bool{}
	if devStore != nil && resolvedLibraryID != "" {
		approvals, err := devStore.ListOutboundApprovals(ctx, resolvedLibraryID, true)
		if err != nil {
			return privacy.DefaultPolicy(privacy.ModeOffline), combinePolicyRevision(cfgGen, devRev), fmt.Errorf("wire: list outbound approvals: %w", err)
		}
		for _, a := range approvals {
			origin := strings.TrimSpace(a.NormalizedOrigin)
			if origin == "" {
				continue
			}
			key := approvalKey{purpose: strings.ToLower(strings.TrimSpace(a.Purpose)), origin: origin}
			if a.RevokedAt != nil {
				revoked[key] = true
				continue
			}
			active[key] = true
			for _, kind := range privacyKindsForPurpose(a.Purpose) {
				_ = p.ConfirmNonLoopback(kind, origin)
				if kind == privacy.KindSync {
					syncApproved = true
				}
			}
		}
	}
	if !syncApproved {
		p.DisabledKinds[privacy.KindSync] = true
	}
	// A revoked approval is an explicit denial of that origin, unless a newer
	// active approval for the same purpose and origin exists (M-C-20).
	for key := range revoked {
		if active[key] {
			continue
		}
		// Only external (non-local-capable) requests consult this; it is
		// harmless for the other purposes.
		p.MarkRevoked(key.purpose, key.origin)
	}

	return p, combinePolicyRevision(cfgGen, devRev), nil
}

func combinePolicyRevision(cfgGen uint64, devRev int64) int64 {
	return int64(cfgGen)<<32 | (devRev & 0xffffffff)
}

func privacyKindsForPurpose(purpose string) []privacy.RequestKind {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case device.PurposeParse, "grobid", "docling", "mineru", "paddleocr":
		return []privacy.RequestKind{privacy.KindParse}
	case device.PurposeEmbed, "embedding":
		return []privacy.RequestKind{privacy.KindEmbed}
	case device.PurposeLLM:
		return []privacy.RequestKind{privacy.KindLLM}
	case device.PurposeRerank:
		return []privacy.RequestKind{privacy.KindRerank}
	case device.PurposeSync:
		return []privacy.RequestKind{privacy.KindSync}
	case device.PurposeMetadata:
		return []privacy.RequestKind{privacy.KindScrapeIdentifier, privacy.KindScrapeTitle}
	case device.PurposeOAPDF:
		return []privacy.RequestKind{privacy.KindFetchPDF}
	default:
		return nil
	}
}

type configPolicySource struct {
	cfgMgr    *config.Manager
	devStore  *device.Store
	libraryID string
}

func (s *configPolicySource) Revision(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, nil
	}
	var cfgGen uint64
	if s.cfgMgr != nil {
		cfgGen = s.cfgMgr.Generation()
	}
	var devRev int64
	if s.devStore != nil {
		r, err := s.devStore.PolicyRevision(ctx)
		if err != nil {
			return 0, err
		}
		devRev = r
	}
	return combinePolicyRevision(cfgGen, devRev), nil
}

func (s *configPolicySource) Load(ctx context.Context) (privacy.PolicySnapshot, error) {
	p, rev, err := BuildPrivacyPolicySnapshot(ctx, s.cfgMgr, s.devStore, s.libraryID)
	if err != nil {
		return privacy.PolicySnapshot{}, err
	}
	return privacy.PolicySnapshot{
		Policy:   p,
		Revision: rev,
	}, nil
}

func toPrivacyNetworkMode(m config.NetworkMode) privacy.NetworkMode {
	switch m {
	case config.NetworkIdentifiersOnly:
		return privacy.ModeIdentifiersOnly
	case config.NetworkIdentifiersAndTitle:
		return privacy.ModeIdentifiersAndTitle
	default:
		// Both NetworkOffline and NetworkNoUpstream disallow third-party outbound requests (M-R-13).
		return privacy.ModeOffline
	}
}

// PrivacyEndpointAuthorizer adapts *privacy.Manager to parse.EndpointAuthorizer.
type PrivacyEndpointAuthorizer struct {
	Privacy *privacy.Manager
}

// ConfirmNonLoopback reports whether endpoint has been confirmed for external parsing.
func (a *PrivacyEndpointAuthorizer) ConfirmNonLoopback(ctx context.Context, _ parse.ServiceKind, endpoint string) (bool, error) {
	if a == nil || a.Privacy == nil {
		return false, nil
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false, err
	}
	if privacy.IsLoopbackHost(u.Hostname()) {
		return true, nil
	}
	return a.Privacy.PolicyContext(ctx).IsNonLoopbackConfirmed(privacy.KindParse, u), nil
}

// AllowPaperToService evaluates whether a paper (possibly private) may be sent to endpoint.
func (a *PrivacyEndpointAuthorizer) AllowPaperToService(ctx context.Context, service parse.ServiceKind, endpoint string, paperPrivate bool) (bool, error) {
	if a == nil || a.Privacy == nil {
		return false, nil
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false, err
	}
	err = a.Privacy.CheckContext(ctx, privacy.RequestMeta{
		Kind:    privacy.KindParse,
		Private: paperPrivate,
		Source:  string(service),
	}, u)
	return err == nil, nil
}
