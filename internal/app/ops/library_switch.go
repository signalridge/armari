package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

// LibraryEntry describes one library bound on this device, as reported by the
// resident host that serves them (M-R-01).
type LibraryEntry struct {
	ID            string
	Name          string
	AttachmentDir string
	// Available is false when the host could not open the library (missing or
	// unmounted database, schema mismatch, ...); Reason says why.
	Available bool
	Reason    string
	// PaperCount is the number of non-deleted papers, or -1 when unknown
	// (unavailable library).
	PaperCount int64
}

// LibraryCatalog lists every library bound on this device across the whole
// resident host. A single library registry cannot see its siblings, so the
// host supplies this view.
type LibraryCatalog interface {
	// Libraries returns all bound libraries, oldest first. includePrivate says
	// whether paper counts include private papers.
	Libraries(ctx context.Context, includePrivate bool) ([]LibraryEntry, error)
}

// LibrarySwitcher retargets a desktop UI at another bound library. Only the
// desktop runtime implements it; other transports never see library.switch.
type LibrarySwitcher interface {
	SwitchLibrary(ctx context.Context, selector string) error
}

// LibraryListIn is the input for library.list.
type LibraryListIn struct{}

// LibraryItemView is one bound library in library.list output.
type LibraryItemView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// AttachmentDir is the library's attachment directory; omitted for callers
	// that may not see local paths.
	AttachmentDir string `json:"attachmentDir,omitzero"`
	// Current marks the library this call ran against: the desktop's current
	// library for the UI, or the -L target for other callers.
	Current   bool `json:"current"`
	Available bool `json:"available"`
	// UnavailableReason explains why an unavailable library could not be opened.
	UnavailableReason string `json:"unavailableReason,omitzero"`
	// PaperCount counts non-deleted papers the caller may see; omitted when unknown.
	PaperCount *int64 `json:"paperCount,omitzero"`
}

// LibraryListOut is the output for library.list.
type LibraryListOut struct {
	Libraries []LibraryItemView `json:"libraries"`
}

// LibrarySwitchIn is the input for library.switch.
type LibrarySwitchIn struct {
	Library string `json:"library" jsonschema:"Target library id, name or library UUID"`
}

// LibrarySwitchOut is the output for library.switch.
type LibrarySwitchOut struct {
	LibraryID string `json:"libraryId"`
}

// genericUnavailableReason replaces a host-reported reason (which embeds local
// paths) for callers that may not see paths.
const genericUnavailableReason = "library is unavailable"

// RegisterLibrarySwitch registers library.list and library.switch on r.
func RegisterLibrarySwitch(r *op.Registry, deps LibraryDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "library.list",
		Description: "List every library bound on this device with its attachment directory, availability, paper count and whether it is the current one.",
		// A remote token is bound to one library; enumerating its siblings
		// would leak their existence (M-I-35, M-R-13).
		Surfaces: op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonSecurity), HTTP: op.Off(op.ReasonSecurity)},
		Effect:   op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, _ LibraryListIn) (LibraryListOut, error) {
		return handleLibraryList(ctx, deps, caller)
	}); err != nil {
		return err
	}
	return op.Register(r, op.Spec{
		Name:        "library.switch",
		Description: "Retarget the desktop UI at another bound library without restarting.",
		// Non-interactive entry points never follow the desktop's current
		// library (M-I-35); they select a library with -L per request.
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.Off(op.ReasonDesktopOnly), MCP: op.Off(op.ReasonDesktopOnly), HTTP: op.Off(op.ReasonDesktopOnly)},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in LibrarySwitchIn) (LibrarySwitchOut, error) {
		return handleLibrarySwitch(ctx, deps, caller, in)
	})
}

func handleLibraryList(ctx context.Context, deps LibraryDeps, caller op.Caller) (LibraryListOut, error) {
	if deps.Catalog == nil {
		return LibraryListOut{}, errs.New(errs.CodeUnavailable, "library catalog is not configured")
	}
	entries, err := deps.Catalog.Libraries(ctx, caller.CanSeePrivate())
	if err != nil {
		return LibraryListOut{}, err
	}
	current := strings.TrimSpace(deps.BoundLibraryID)
	if current == "" {
		current = strings.TrimSpace(caller.LibraryID)
	}
	showPaths := caller.CanExposePaths()
	out := LibraryListOut{Libraries: make([]LibraryItemView, 0, len(entries))}
	for _, e := range entries {
		v := LibraryItemView{
			ID:        e.ID,
			Name:      e.Name,
			Current:   e.ID == current,
			Available: e.Available,
		}
		if showPaths {
			v.AttachmentDir = e.AttachmentDir
		}
		if !e.Available {
			v.UnavailableReason = e.Reason
			if !showPaths {
				v.UnavailableReason = genericUnavailableReason
			}
		} else if e.PaperCount >= 0 {
			n := e.PaperCount
			v.PaperCount = &n
		}
		out.Libraries = append(out.Libraries, v)
	}
	return out, nil
}

func handleLibrarySwitch(ctx context.Context, deps LibraryDeps, caller op.Caller, in LibrarySwitchIn) (LibrarySwitchOut, error) {
	// Defence in depth: the surface table already limits this op to the
	// desktop transport, but a mis-registered host must not honour it.
	if caller.Transport != op.TransportDesktop || caller.IsRemote() {
		return LibrarySwitchOut{}, errs.New(errs.CodePolicyDenied, "library.switch is only available to the desktop").
			WithCommitState(errs.CommitNotCommitted)
	}
	sel := strings.TrimSpace(in.Library)
	if sel == "" {
		return LibrarySwitchOut{}, errs.New(errs.CodeInvalidArgument, "library is required").
			WithCommitState(errs.CommitNotCommitted)
	}
	if deps.Switcher == nil || deps.Catalog == nil {
		return LibrarySwitchOut{}, errs.New(errs.CodeUnavailable, "library switching is not available on this host").
			WithCommitState(errs.CommitNotCommitted)
	}
	// Only a binding id or name selects a library (not the library uuid), and
	// the switch always runs against, and reports, the canonical binding id.
	entries, err := deps.Catalog.Libraries(ctx, false)
	if err != nil {
		return LibrarySwitchOut{}, err
	}
	var target string
	for _, e := range entries {
		if e.ID == sel || e.Name == sel {
			target = e.ID
			break
		}
	}
	if target == "" {
		return LibrarySwitchOut{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not found", sel)).
			WithCommitState(errs.CommitNotCommitted)
	}
	if err := deps.Switcher.SwitchLibrary(ctx, target); err != nil {
		return LibrarySwitchOut{}, err
	}
	return LibrarySwitchOut{LibraryID: target}, nil
}
