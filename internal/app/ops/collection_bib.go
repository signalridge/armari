package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	overwriteBibWarningKey = "collectionBibOverwriteWarning"
	overwriteBibWarning    = "This file will be overwritten by armari: the target .bib file already exists on disk."
)

type bibKeyLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var collectionBibLocker = &bibKeyLocker{locks: make(map[string]*sync.Mutex)}

func colBibLockKey(libID, colID string) string { return "col:" + libID + "\x00" + colID }
func pathBibLockKey(canonPath string) string   { return "path:" + canonPath }

func (l *bibKeyLocker) lock(keys ...string) func() {
	uniq := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" && !slices.Contains(uniq, k) {
			uniq = append(uniq, k)
		}
	}
	slices.Sort(uniq)
	held := make([]*sync.Mutex, 0, len(uniq))
	l.mu.Lock()
	for _, k := range uniq {
		m, ok := l.locks[k]
		if !ok {
			m = &sync.Mutex{}
			l.locks[k] = m
		}
		held = append(held, m)
	}
	l.mu.Unlock()
	for _, m := range held {
		m.Lock()
	}
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
	}
}

// CollectionBibStore abstracts device-local folder auto-.bib bindings in device.db
// (spec.md §6.4, §20.3, M-P-25).
type CollectionBibStore interface {
	GetCollectionBib(ctx context.Context, libraryID, collectionID string) (device.CollectionBibBinding, error)
	GetCollectionBibByTargetPath(ctx context.Context, targetPath string) (device.CollectionBibBinding, error)
	ListCollectionBibs(ctx context.Context, libraryID string) ([]device.CollectionBibBinding, error)
	UpsertCollectionBib(ctx context.Context, in device.UpsertCollectionBibInput) (device.CollectionBibBinding, error)
	UpdateCollectionBibState(ctx context.Context, libraryID, collectionID, lastSHA256 string, exportedAt int64, paused bool, pauseReason string) error
	DeleteCollectionBib(ctx context.Context, libraryID, collectionID string) error
}

// CollectionBibView describes a collection's device-local auto-.bib export binding.
type CollectionBibView struct {
	ID             string `json:"id"`
	LibraryID      string `json:"libraryId"`
	CollectionID   string `json:"collectionId"`
	TargetPath     string `json:"targetPath,omitzero"`
	IncludePrivate bool   `json:"includePrivate"`
	LastSHA256     string `json:"lastSha256,omitzero"`
	LastExportedAt *int64 `json:"lastExportedAt,omitzero"`
	Paused         bool   `json:"paused"`
	PauseReason    string `json:"pauseReason,omitzero"`
	CreatedAt      int64  `json:"createdAt"`
	UpdatedAt      int64  `json:"updatedAt"`
}

// CollectionBibListIn is the input for collection-bib.list.
type CollectionBibListIn struct {
	LibraryID string `json:"libraryId,omitzero" jsonschema:"Optional library ID (defaults to caller library)"`
}

// CollectionBibListOut is the output for collection-bib.list.
type CollectionBibListOut struct {
	Items []CollectionBibView `json:"items"`
}

// CollectionBibGetIn is the input for collection-bib.get.
type CollectionBibGetIn struct {
	LibraryID    string `json:"libraryId,omitzero" jsonschema:"Optional library ID (defaults to caller library)"`
	CollectionID string `json:"collectionId" jsonschema:"Target collection ID"`
}

// CollectionBibSetIn is the input for collection-bib.set.
type CollectionBibSetIn struct {
	IdempotentMeta
	LibraryID        string `json:"libraryId,omitzero" jsonschema:"Optional library ID (defaults to caller library)"`
	CollectionID     string `json:"collectionId" jsonschema:"Target collection ID"`
	TargetPath       string `json:"targetPath" armari:"localPath" jsonschema:"Absolute local .bib file path"`
	IncludePrivate   bool   `json:"includePrivate,omitzero" jsonschema:"Include private papers in the exported .bib file (default false)"`
	ConfirmOverwrite bool   `json:"confirmOverwrite,omitzero" jsonschema:"Confirm overwriting an existing .bib file on disk or resuming a paused binding"`
}

// CollectionBibSetOut is the output for collection-bib.set.
type CollectionBibSetOut struct {
	Binding       *CollectionBibView `json:"binding,omitzero"`
	EntryCount    int                `json:"entryCount"`
	WillOverwrite bool               `json:"willOverwrite,omitzero"`
	Warning       string             `json:"warning,omitzero"`
	WarningKey    string             `json:"warningKey,omitzero"`
	DryRun        bool               `json:"dryRun,omitzero"`
	Changes       []op.DryRunChange  `json:"changes,omitzero"`
}

// CollectionBibDeleteIn is the input for collection-bib.delete.
type CollectionBibDeleteIn struct {
	IdempotentMeta
	LibraryID    string `json:"libraryId,omitzero" jsonschema:"Optional library ID (defaults to caller library)"`
	CollectionID string `json:"collectionId" jsonschema:"Target collection ID"`
}

// CollectionBibDeleteOut is the output for collection-bib.delete.
type CollectionBibDeleteOut struct {
	Deleted bool              `json:"deleted"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

// CollectionBibSyncIn is the input for collection-bib.sync.
type CollectionBibSyncIn struct {
	LibraryID    string `json:"libraryId,omitzero" jsonschema:"Optional library ID (defaults to caller library)"`
	CollectionID string `json:"collectionId,omitzero" jsonschema:"Optional collection ID (omit to sync all active bindings in library)"`
}

// CollectionBibSyncItem describes the sync outcome for a single bound collection.
type CollectionBibSyncItem struct {
	CollectionID string `json:"collectionId"`
	TargetPath   string `json:"targetPath,omitzero"`
	Written      bool   `json:"written"`
	Paused       bool   `json:"paused"`
	PauseReason  string `json:"pauseReason,omitzero"`
	EntryCount   int    `json:"entryCount"`
	SHA256       string `json:"sha256,omitzero"`
	Error        string `json:"error,omitzero"`
}

// CollectionBibSyncOut is the output for collection-bib.sync.
type CollectionBibSyncOut struct {
	Items []CollectionBibSyncItem `json:"items"`
}

func registerCollectionBib(r *op.Registry, deps CollectionDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "collection-bib.list",
		Description:    "List device-local automatic .bib export bindings for collections.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CollectionBibListIn) (CollectionBibListOut, error) {
		return handleCollectionBibList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "collection-bib.get",
		Description:    "Get the device-local automatic .bib export binding for a collection.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in CollectionBibGetIn) (CollectionBibView, error) {
		return handleCollectionBibGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "collection-bib.set",
		Description:    "Bind a collection to a local .bib file for atomic auto-export on folder changes.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in CollectionBibSetIn) (CollectionBibSetOut, error) {
		return handleCollectionBibSet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "collection-bib.delete",
		Description:    "Unbind automatic .bib export from a collection without deleting the file on disk.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in CollectionBibDeleteIn) (CollectionBibDeleteOut, error) {
		return handleCollectionBibDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "collection-bib.sync",
		Description:    "Synchronize bound collection .bib files atomically, pausing if modified externally.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonLocalOnly), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in CollectionBibSyncIn) (CollectionBibSyncOut, error) {
		return handleCollectionBibSync(ctx, deps, caller, in)
	})
}

func resolveBibLibraryID(ctx context.Context, store CollectionBibStore, caller op.Caller, explicit string, required bool) (string, error) {
	callerRaw := strings.TrimSpace(caller.LibraryID)
	explicitRaw := strings.TrimSpace(explicit)
	resolver, hasResolver := store.(interface {
		GetLibrary(ctx context.Context, idOrName string) (device.LibraryBinding, error)
	})

	var callerCanonical string
	if callerRaw != "" {
		if hasResolver {
			cb, err := resolver.GetLibrary(ctx, callerRaw)
			if err == nil {
				callerCanonical = cb.ID
			} else if !errors.Is(err, device.ErrNotFound) {
				return "", mapDeviceErr(err)
			} else if explicitRaw == "" {
				return "", mapDeviceErr(err)
			}
		} else {
			callerCanonical = callerRaw
		}
	}

	if explicitRaw != "" {
		if hasResolver {
			eb, err := resolver.GetLibrary(ctx, explicitRaw)
			if err != nil {
				return "", mapDeviceErr(err)
			}
			if callerCanonical != "" && eb.ID != callerCanonical {
				return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
			}
			if callerRaw != "" && callerCanonical == "" && explicitRaw != callerRaw && eb.ID != callerRaw {
				return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
			}
			return eb.ID, nil
		}
		if callerCanonical != "" && explicitRaw != callerCanonical {
			return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw))
		}
		return explicitRaw, nil
	}

	if callerCanonical == "" && required {
		return "", errs.New(errs.CodeInvalidArgument, "libraryId is required")
	}
	return callerCanonical, nil
}

func projectCollectionBib(b device.CollectionBibBinding) CollectionBibView {
	return CollectionBibView{
		ID:             b.ID,
		LibraryID:      b.LibraryID,
		CollectionID:   b.CollectionID,
		TargetPath:     b.TargetPath,
		IncludePrivate: b.IncludePrivate,
		LastSHA256:     b.LastSHA256,
		LastExportedAt: b.LastExportedAt,
		Paused:         b.Paused,
		PauseReason:    b.PauseReason,
		CreatedAt:      b.CreatedAt,
		UpdatedAt:      b.UpdatedAt,
	}
}

func handleCollectionBibList(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionBibListIn) (CollectionBibListOut, error) {
	if deps.BibStore == nil {
		return CollectionBibListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, in.LibraryID, true)
	if err != nil {
		return CollectionBibListOut{}, err
	}
	list, err := deps.BibStore.ListCollectionBibs(ctx, libID)
	if err != nil {
		return CollectionBibListOut{}, mapDeviceErr(err)
	}
	items := make([]CollectionBibView, 0, len(list))
	for _, b := range list {
		items = append(items, projectCollectionBib(b))
	}
	return CollectionBibListOut{Items: items}, nil
}

func handleCollectionBibGet(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionBibGetIn) (CollectionBibView, error) {
	if deps.BibStore == nil {
		return CollectionBibView{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	colID := strings.TrimSpace(in.CollectionID)
	if colID == "" {
		return CollectionBibView{}, errs.New(errs.CodeInvalidArgument, "collectionId is required")
	}
	libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, in.LibraryID, true)
	if err != nil {
		return CollectionBibView{}, err
	}
	b, err := deps.BibStore.GetCollectionBib(ctx, libID, colID)
	if err != nil {
		return CollectionBibView{}, mapDeviceErr(err)
	}
	return projectCollectionBib(b), nil
}

func checkBibSetPreflight(ctx context.Context, deps CollectionDeps, libID, colID, canonTarget string, includePrivate bool) ([]cite.Entry, bool, error) {
	if _, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (CollectionView, error) {
		return queryCollectionView(ctx, tx, colID, true)
	}); err != nil {
		return nil, false, err
	}

	other, err := deps.BibStore.GetCollectionBibByTargetPath(ctx, canonTarget)
	if err == nil && (other.LibraryID != libID || other.CollectionID != colID) {
		return nil, false, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("targetPath %q is already bound to collection %q", canonTarget, other.CollectionID))
	}
	if err != nil && !errors.Is(err, device.ErrNotFound) {
		return nil, false, mapDeviceErr(err)
	}

	entries, err := loadCollectionCiteEntries(ctx, deps.DB, colID, includePrivate)
	if err != nil {
		return nil, false, err
	}

	var existingSHA string
	existingBinding, berr := deps.BibStore.GetCollectionBib(ctx, libID, colID)
	if berr == nil && !existingBinding.Paused && existingBinding.TargetPath == canonTarget {
		existingSHA = existingBinding.LastSHA256
	} else if berr != nil && !errors.Is(berr, device.ErrNotFound) {
		return nil, false, mapDeviceErr(berr)
	}

	status, err := cite.CheckBibTarget(canonTarget, existingSHA)
	if err != nil {
		return nil, false, errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	}

	needsConfirm := status.Exists && (berr != nil || existingBinding.Paused || status.ModifiedExternally || existingBinding.TargetPath != canonTarget)
	return entries, needsConfirm, nil
}

func handleCollectionBibSet(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionBibSetIn) (CollectionBibSetOut, error) {
	if deps.BibStore == nil {
		return CollectionBibSetOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return CollectionBibSetOut{}, err
	}
	colID := strings.TrimSpace(in.CollectionID)
	targetPath := strings.TrimSpace(in.TargetPath)
	if colID == "" || targetPath == "" {
		return CollectionBibSetOut{}, errs.New(errs.CodeInvalidArgument, "collectionId and targetPath are required")
	}
	if !filepath.IsAbs(targetPath) {
		return CollectionBibSetOut{}, errs.New(errs.CodeInvalidArgument, "targetPath must be an absolute path")
	}
	if !strings.EqualFold(filepath.Ext(targetPath), ".bib") {
		return CollectionBibSetOut{}, errs.New(errs.CodeInvalidArgument, "targetPath must have a .bib extension")
	}
	canonTarget, err := device.ResolveCanonicalPath(targetPath)
	if err != nil {
		return CollectionBibSetOut{}, errs.Wrap(errs.CodeInvalidArgument, "invalid targetPath", err)
	}
	if !strings.EqualFold(filepath.Ext(canonTarget), ".bib") {
		return CollectionBibSetOut{}, errs.New(errs.CodeInvalidArgument, "targetPath must resolve to a .bib file")
	}
	libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, in.LibraryID, true)
	if err != nil {
		return CollectionBibSetOut{}, err
	}

	if in.DryRun {
		unlock := collectionBibLocker.lock(colBibLockKey(libID, colID), pathBibLockKey(canonTarget))
		entries, needsConfirm, perr := checkBibSetPreflight(ctx, deps, libID, colID, canonTarget, in.IncludePrivate)
		unlock()
		if perr != nil {
			return CollectionBibSetOut{}, perr
		}
		warn, warnKey := "", ""
		if needsConfirm {
			warn = overwriteBibWarning
			warnKey = overwriteBibWarningKey
		}
		return CollectionBibSetOut{
			EntryCount:    len(entries),
			WillOverwrite: needsConfirm,
			Warning:       warn,
			WarningKey:    warnKey,
			DryRun:        true,
			Changes: []op.DryRunChange{{
				Kind:   "bindCollectionBib",
				Target: canonTarget,
				Detail: fmt.Sprintf("bind collection %s (%d entries)", colID, len(entries)),
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		LibID          string
		ColID          string
		CanonTarget    string
		IncludePrivate bool
		Confirm        bool
	}{libID, colID, canonTarget, in.IncludePrivate, in.ConfirmOverwrite})
	if err != nil {
		return CollectionBibSetOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		nil,
		newIdempotentReceiptKey(caller, "collection-bib.set", in.IdempotentMeta),
		inputHash,
		func() (CollectionBibSetOut, CollectionBibSetOut, error) {
			unlock := collectionBibLocker.lock(colBibLockKey(libID, colID), pathBibLockKey(canonTarget))
			defer unlock()

			entries, needsConfirm, perr := checkBibSetPreflight(ctx, deps, libID, colID, canonTarget, in.IncludePrivate)
			if perr != nil {
				return CollectionBibSetOut{}, CollectionBibSetOut{}, perr
			}
			if needsConfirm && !in.ConfirmOverwrite {
				return CollectionBibSetOut{}, CollectionBibSetOut{}, errs.New(
					errs.CodeConfirmationRequired,
					overwriteBibWarning,
				).WithDetail("warning", overwriteBibWarning).WithDetail("warningKey", overwriteBibWarningKey).WithDetail("targetPath", canonTarget)
			}

			rawBib, err := cite.ExportBibTeX(entries)
			if err != nil {
				return CollectionBibSetOut{}, CollectionBibSetOut{}, errs.Wrap(errs.CodeInternal, "export collection bibtex", err)
			}
			hashHex, err := cite.WriteBibAtomic(canonTarget, rawBib)
			if err != nil {
				return CollectionBibSetOut{}, CollectionBibSetOut{}, errs.Wrap(errs.CodeInternal, "write collection bib file", err)
			}
			nowMs := time.Now().UnixMilli()
			saved, err := deps.BibStore.UpsertCollectionBib(ctx, device.UpsertCollectionBibInput{
				LibraryID:      libID,
				CollectionID:   colID,
				TargetPath:     canonTarget,
				IncludePrivate: in.IncludePrivate,
				LastSHA256:     hashHex,
				LastExportedAt: &nowMs,
			})
			if err != nil {
				return CollectionBibSetOut{}, CollectionBibSetOut{}, mapDeviceErr(err)
			}
			v := projectCollectionBib(saved)
			res := CollectionBibSetOut{
				Binding:    &v,
				EntryCount: len(entries),
			}
			return res, res, nil
		},
	)
	return out, err
}

func handleCollectionBibDelete(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionBibDeleteIn) (CollectionBibDeleteOut, error) {
	if deps.BibStore == nil {
		return CollectionBibDeleteOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return CollectionBibDeleteOut{}, err
	}
	colID := strings.TrimSpace(in.CollectionID)
	if colID == "" {
		return CollectionBibDeleteOut{}, errs.New(errs.CodeInvalidArgument, "collectionId is required")
	}
	libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, in.LibraryID, true)
	if err != nil {
		return CollectionBibDeleteOut{}, err
	}
	if in.DryRun {
		return CollectionBibDeleteOut{
			Deleted: false,
			DryRun:  true,
			Changes: []op.DryRunChange{{
				Kind:   "deleteCollectionBib",
				Target: colID,
				Detail: "unbind automatic .bib export",
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct{ LibID, ColID string }{libID, colID})
	if err != nil {
		return CollectionBibDeleteOut{}, err
	}
	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		nil,
		newIdempotentReceiptKey(caller, "collection-bib.delete", in.IdempotentMeta),
		inputHash,
		func() (CollectionBibDeleteOut, CollectionBibDeleteOut, error) {
			unlock := collectionBibLocker.lock(colBibLockKey(libID, colID))
			defer unlock()

			if err := deps.BibStore.DeleteCollectionBib(ctx, libID, colID); err != nil {
				return CollectionBibDeleteOut{}, CollectionBibDeleteOut{}, mapDeviceErr(err)
			}
			res := CollectionBibDeleteOut{Deleted: true}
			return res, res, nil
		},
	)
	return out, err
}

func handleCollectionBibSync(ctx context.Context, deps CollectionDeps, caller op.Caller, in CollectionBibSyncIn) (CollectionBibSyncOut, error) {
	if deps.BibStore == nil || deps.DB == nil || deps.DB.Reader() == nil {
		return CollectionBibSyncOut{}, errs.New(errs.CodeUnavailable, "library or device store is not configured")
	}
	libID, err := resolveBibLibraryID(ctx, deps.BibStore, caller, in.LibraryID, true)
	if err != nil {
		return CollectionBibSyncOut{}, err
	}
	if colID := strings.TrimSpace(in.CollectionID); colID != "" {
		b, err := deps.BibStore.GetCollectionBib(ctx, libID, colID)
		if err != nil {
			return CollectionBibSyncOut{}, mapDeviceErr(err)
		}
		item := syncOneCollectionBib(ctx, deps.DB, deps.BibStore, b)
		return CollectionBibSyncOut{Items: []CollectionBibSyncItem{item}}, nil
	}
	items, err := SyncLibraryCollectionBibs(ctx, deps.DB, deps.BibStore, libID)
	if err != nil {
		return CollectionBibSyncOut{}, err
	}
	return CollectionBibSyncOut{Items: items}, nil
}

// SyncLibraryCollectionBibs refreshes every non-paused collection auto-.bib
// binding for libraryID, pausing any target whose on-disk SHA-256 changed externally.
func SyncLibraryCollectionBibs(ctx context.Context, db *store.DB, bibStore CollectionBibStore, libraryID string) ([]CollectionBibSyncItem, error) {
	if bibStore == nil || db == nil || db.Reader() == nil {
		return nil, nil
	}
	bindings, err := bibStore.ListCollectionBibs(ctx, libraryID)
	if err != nil {
		return nil, mapDeviceErr(err)
	}
	items := make([]CollectionBibSyncItem, 0, len(bindings))
	for _, b := range bindings {
		items = append(items, syncOneCollectionBib(ctx, db, bibStore, b))
	}
	return items, nil
}

func syncOneCollectionBib(ctx context.Context, db *store.DB, bibStore CollectionBibStore, b device.CollectionBibBinding) CollectionBibSyncItem {
	unlock := collectionBibLocker.lock(colBibLockKey(b.LibraryID, b.CollectionID), pathBibLockKey(b.TargetPath))
	defer unlock()

	// Re-read the latest binding state inside the lock so concurrent syncs never inspect a stale SHA-256.
	fresh, err := bibStore.GetCollectionBib(ctx, b.LibraryID, b.CollectionID)
	if err != nil {
		if errors.Is(err, device.ErrNotFound) {
			return CollectionBibSyncItem{CollectionID: b.CollectionID}
		}
		return CollectionBibSyncItem{CollectionID: b.CollectionID, Error: err.Error()}
	}
	item := CollectionBibSyncItem{
		CollectionID: fresh.CollectionID,
		TargetPath:   fresh.TargetPath,
		Paused:       fresh.Paused,
		PauseReason:  fresh.PauseReason,
		SHA256:       fresh.LastSHA256,
	}
	if fresh.Paused {
		return item
	}

	// Guard against deleted collections: unbind cleanly without overwriting the .bib file with empty content.
	var colExists int
	if qerr := db.Reader().QueryRowContext(ctx, `SELECT 1 FROM collections WHERE id = ?`, fresh.CollectionID).Scan(&colExists); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			_ = bibStore.DeleteCollectionBib(ctx, fresh.LibraryID, fresh.CollectionID)
			item.Error = "collection no longer exists"
			return item
		}
		item.Error = qerr.Error()
		return item
	}

	entries, err := loadCollectionCiteEntries(ctx, db, fresh.CollectionID, fresh.IncludePrivate)
	if err != nil {
		item.Error = err.Error()
		return item
	}
	item.EntryCount = len(entries)

	res, err := cite.SyncBibTarget(fresh.TargetPath, fresh.LastSHA256, entries)
	if err != nil {
		item.Error = err.Error()
		return item
	}
	if res.Paused {
		_ = bibStore.UpdateCollectionBibState(ctx, fresh.LibraryID, fresh.CollectionID, fresh.LastSHA256, 0, true, res.PauseReason)
		item.Paused = true
		item.PauseReason = res.PauseReason
		return item
	}
	item.Written = res.Written
	item.SHA256 = res.SHA256
	if res.Written {
		nowMs := time.Now().UnixMilli()
		if uerr := bibStore.UpdateCollectionBibState(ctx, fresh.LibraryID, fresh.CollectionID, res.SHA256, nowMs, false, ""); uerr != nil {
			item.Error = uerr.Error()
		}
	}
	return item
}

func loadCollectionCiteEntries(ctx context.Context, db *store.DB, collectionID string, includePrivate bool) ([]cite.Entry, error) {
	caller := op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		Scopes:       op.NewScopes(op.ScopeRead),
		AllowPrivate: includePrivate,
		AllowTrash:   false,
	}
	paperIDs, empty, err := resolveVisibleScopePaperIDs(ctx, db, caller, op.Scope{
		Collection: &op.CollectionScope{ID: collectionID},
	}, false, true, 0)
	if err != nil {
		return nil, err
	}
	if empty || len(paperIDs) == 0 {
		return nil, nil
	}
	return loadCiteEntriesForIDs(ctx, db, paperIDs)
}

func syncCollectionBibByIDBestEffort(ctx context.Context, db *store.DB, bibStore CollectionBibStore, caller op.Caller, collectionID string) {
	if bibStore == nil || db == nil || db.Reader() == nil || strings.TrimSpace(collectionID) == "" {
		return
	}
	libID, err := resolveBibLibraryID(ctx, bibStore, caller, "", false)
	if err != nil || libID == "" {
		return
	}
	b, err := bibStore.GetCollectionBib(ctx, libID, collectionID)
	if err != nil {
		return
	}
	_ = syncOneCollectionBib(ctx, db, bibStore, b)
}
