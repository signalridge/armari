package ops

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// LibraryMover relocates or switches a library's managed attachment directory (M-C-14).
type LibraryMover interface {
	ChangeLibraryDir(ctx context.Context, newDir string, moveFiles bool) error
}

// LibraryDeps holds dependencies for library.* operations.
type LibraryDeps struct {
	CommonDeps
	Mover LibraryMover
	// Catalog, Switcher and Manager back library.list, library.switch,
	// library.rename and library.delete. The resident host supplies them after
	// wire has built the rest of the deps; they may be nil (contract-only
	// registries), in which case those ops report unavailable.
	Catalog     LibraryCatalog
	Switcher    LibrarySwitcher
	Manager     LibraryManager
	memReceipts *memReceiptStore
}

// LibraryMoveIn is the input for library.move.
type LibraryMoveIn struct {
	IdempotentMeta
	TargetDir  string `json:"targetDir" armari:"localPath" jsonschema:"Destination attachment library directory"`
	SwitchOnly bool   `json:"switchOnly,omitzero" jsonschema:"Switch to an already-populated target directory without moving files (verifies checksums)"`
}

// LibraryMoveOut is the output for library.move.
type LibraryMoveOut struct {
	LibraryID   string `json:"libraryId"`
	PreviousDir string `json:"previousDir"`
	LibraryDir  string `json:"libraryDir"`
	MovedFiles  bool   `json:"movedFiles"`
	// Warning is set when the new directory is inside a cloud-synced folder.
	Warning string `json:"warning,omitempty"`
}

// RegisterLibrary registers library.* operations on r.
func RegisterLibrary(r *op.Registry, deps LibraryDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	if err := RegisterLibrarySwitch(r, deps); err != nil {
		return err
	}
	return op.Register(r, op.Spec{
		Name:           "library.move",
		Description:    "Move or switch the managed attachment library directory cleanly under maintenance lock.",
		Surfaces:       op.Surfaces{Desktop: op.Off(op.ReasonCLIOnly), CLI: op.On(), MCP: op.Off(op.ReasonCLIOnly), HTTP: op.Off(op.ReasonCLIOnly)},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		PositionalArgs: "targetDir",
	}, func(ctx context.Context, caller op.Caller, in LibraryMoveIn) (LibraryMoveOut, error) {
		return handleLibraryMove(ctx, deps, caller, in)
	})
}

func handleLibraryMove(ctx context.Context, deps LibraryDeps, caller op.Caller, in LibraryMoveIn) (LibraryMoveOut, error) {
	if deps.Mover == nil {
		return LibraryMoveOut{}, errs.New(errs.CodeUnavailable, "library mover is not configured").
			WithCommitState(errs.CommitNotCommitted)
	}
	rawTarget := strings.TrimSpace(in.TargetDir)
	if rawTarget == "" {
		return LibraryMoveOut{}, errs.New(errs.CodeInvalidArgument, "targetDir is required").
			WithCommitState(errs.CommitNotCommitted)
	}
	if !filepath.IsAbs(rawTarget) {
		return LibraryMoveOut{}, errs.New(errs.CodeInvalidArgument, "targetDir must be an absolute path").
			WithCommitState(errs.CommitNotCommitted)
	}
	absTarget := filepath.Clean(rawTarget)

	moveFiles := !in.SwitchOnly
	inputHash, err := hashOpInput(struct {
		TargetDir string
		MoveFiles bool
	}{absTarget, moveFiles})
	if err != nil {
		return LibraryMoveOut{}, err
	}

	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "library.move", in.IdempotentMeta),
		inputHash,
		func() (LibraryMoveOut, LibraryMoveOut, error) {
			prevDir := deps.libraryDir(ctx)
			if err := deps.Mover.ChangeLibraryDir(ctx, absTarget, moveFiles); err != nil {
				return LibraryMoveOut{}, LibraryMoveOut{}, mapLibraryMoveErr(err)
			}
			newDir := deps.libraryDir(ctx)
			if strings.TrimSpace(newDir) == "" {
				newDir = absTarget
			}
			res := LibraryMoveOut{
				LibraryID:   caller.LibraryID,
				PreviousDir: prevDir,
				LibraryDir:  newDir,
				MovedFiles:  moveFiles,
			}
			if config.IsCloudSyncedDir(newDir) {
				res.Warning = config.CloudSyncWarning
			}
			return res, res, nil
		},
	)
	if err != nil {
		return LibraryMoveOut{}, err
	}
	if !replayed && deps.Events != nil {
		deps.Events.Publish(event.DomainConfig)
		deps.Events.Publish(event.DomainPaper)
	}
	return out, nil
}

func mapLibraryMoveErr(err error) error {
	if err == nil {
		return nil
	}
	if coded, ok := errs.As(err); ok {
		return coded
	}
	if errors.Is(err, config.ErrInvalidValue) {
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	}
	if strings.Contains(err.Error(), config.EnvLibraryDir) {
		return errs.Wrap(errs.CodeConflict, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	}
	return errs.Wrap(errs.CodeConflict, err.Error(), err)
}
