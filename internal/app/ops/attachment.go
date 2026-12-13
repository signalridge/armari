package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// AttachmentDeps configures attachment.* operation dependencies.
type AttachmentDeps struct {
	CommonDeps
	Papers            *library.Store
	Shell             HostShell
	RemoteDownloader  func(ctx context.Context, attachmentID string) error
	AllowedImportDirs []string
	FilenameTemplate  func(context.Context) string
	// LayoutParser reports the external layout parser attachment.parse would use for a paper,
	// or why none can be used (no parser enabled and reachable, or the privacy gate denies it).
	LayoutParser func(ctx context.Context, paperPrivate bool) (LayoutParserInfo, error)
	TestHooks    *ImportTestHooks
}

// AttachmentDetailView extends AttachmentView with its owning paper ID.
type AttachmentDetailView struct {
	AttachmentView
	PaperID          string `json:"paperId"`
	SourceDeleted    *bool  `json:"sourceDeleted,omitzero"`
	SourceKeptReason string `json:"sourceKeptReason,omitzero"`
}

// AttachmentListIn lists attachments belonging to a visible paper.
type AttachmentListIn struct {
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
}

// AttachmentListOut wraps attachments for a paper.
type AttachmentListOut struct {
	PaperID     string           `json:"paperId"`
	Attachments []AttachmentView `json:"attachments"`
}

// AttachmentGetIn reads a single attachment by ID.
type AttachmentGetIn struct {
	ID string `json:"id" jsonschema:"Attachment ID"`
}

// AttachmentImportIn attaches a local file to an existing visible paper.
type AttachmentImportIn struct {
	WriteOpts
	Selector   op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	Path       string      `json:"path" armari:"localPath" jsonschema:"Local filesystem path to attach"`
	Role       string      `json:"role,omitzero" jsonschema:"Attachment role: main or supplement (default supplement unless omitted with none existing)"`
	LinkMode   string      `json:"linkMode,omitzero" jsonschema:"Storage mode: managed or linked (default managed)"`
	MoveSource bool        `json:"moveSource,omitzero" jsonschema:"Delete source file only after transaction commit and atomic publish (managed mode only)"`
}

// AttachmentDeleteIn deletes an attachment and its document chunks.
type AttachmentDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Attachment ID"`
}

// AttachmentDeleteOut summarizes deletion or dry-run preview.
type AttachmentDeleteOut struct {
	Deleted   bool              `json:"deleted"`
	PaperID   string            `json:"paperId,omitzero"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// AttachmentConvertIn converts a linked attachment into managed storage.
type AttachmentConvertIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Attachment ID"`
}

// AttachmentRelinkIn updates the path for a missing attachment.
type AttachmentRelinkIn struct {
	WriteOpts
	ID   string `json:"id" jsonschema:"Attachment ID"`
	Path string `json:"path" armari:"localPath" jsonschema:"New local file path"`
}

// AttachmentRenameIn renames a managed attachment using a filename template.
type AttachmentRenameIn struct {
	WriteOpts
	ID       string `json:"id" jsonschema:"Attachment ID"`
	Template string `json:"template,omitzero" jsonschema:"Optional filename template (uses library setting when omitted)"`
}

// AttachmentCheckIn verifies disk presence and hashes of attachments.
type AttachmentCheckIn struct {
	WriteOpts
	ID       string       `json:"id,omitzero" jsonschema:"Single attachment ID to check"`
	Selector *op.Selector `json:"selector,omitzero" jsonschema:"Paper selector whose attachments will be checked"`
	All      bool         `json:"all,omitzero" jsonschema:"Check all visible attachments in the library"`
}

// AttachmentCheckItem reports the check state of one attachment.
type AttachmentCheckItem struct {
	Attachment AttachmentDetailView `json:"attachment"`
	Changed    bool                 `json:"changed"`
	PrevState  string               `json:"prevState"`
}

// AttachmentCheckOut summarizes checked attachments.
type AttachmentCheckOut struct {
	Results []AttachmentCheckItem `json:"results"`
}

// AttachmentDownloadIn triggers remote download for a missing attachment.
type AttachmentDownloadIn struct {
	ID string `json:"id" jsonschema:"Attachment ID"`
}

// AttachmentDownloadOut reports the refreshed attachment state after download.
type AttachmentDownloadOut struct {
	Attachment AttachmentDetailView `json:"attachment"`
}

// AttachmentShellIn invokes a host OS shell action on an attachment.
type AttachmentShellIn struct {
	ID string `json:"id" jsonschema:"Attachment ID"`
}

// AttachmentShellOut acknowledges the host OS shell action.
type AttachmentShellOut struct {
	AttachmentID string `json:"attachmentId"`
	Executed     bool   `json:"executed"`
}

// AttachmentResolveLinkIn parses and verifies an armari://open?... deep link.
type AttachmentResolveLinkIn struct {
	URL string `json:"url" jsonschema:"armari://open?... deep link URL"`
}

// OpenTargetView describes a validated deep-link reader navigation target.
type OpenTargetView struct {
	PaperID      string       `json:"paperId"`
	AttachmentID string       `json:"attachmentId"`
	PageIndex    int          `json:"pageIndex"`
	SHA256       string       `json:"sha256,omitzero"`
	Rects        []model.Rect `json:"rects,omitzero"`
	Quote        string       `json:"quote,omitzero"`
	PDFURL       string       `json:"pdfUrl"`
	RawURL       string       `json:"rawUrl"`
}

// RegisterAttachment registers attachment.* operations on r.
func RegisterAttachment(r *op.Registry, deps AttachmentDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "attachment.list",
		Description: "List attachments for a visible paper with path exposure gated on caller capabilities.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in AttachmentListIn) (AttachmentListOut, error) {
		return handleAttachmentList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.get",
		Description: "Get a single attachment belonging to a visible paper.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in AttachmentGetIn) (AttachmentDetailView, error) {
		return handleAttachmentGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.import",
		Description: "Attach a local file to a visible paper with staging verification, idempotency, and optional moveSource cleanup.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentImportIn) (AttachmentDetailView, error) {
		return handleAttachmentImport(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.delete",
		Description: "Delete an attachment, clear its parsed document chunks, and queue safe managed file cleanup in one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentDeleteIn) (AttachmentDeleteOut, error) {
		return handleAttachmentDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.convert",
		Description: "Convert a linked attachment into managed library storage.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentConvertIn) (AttachmentDetailView, error) {
		return handleAttachmentConvert(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.relink",
		Description: "Relink a missing or moved attachment to a new local file path.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentRelinkIn) (AttachmentDetailView, error) {
		return handleAttachmentRelink(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.rename",
		Description: "Rename a managed attachment file according to the filename template.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentRenameIn) (AttachmentDetailView, error) {
		return handleAttachmentRename(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := registerAttachmentParse(r, deps); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.check",
		Description: "Verify on-disk file presence and digests for visible attachments.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentCheckIn) (AttachmentCheckOut, error) {
		return handleAttachmentCheck(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.download",
		Description: "Fetch an on-demand attachment from configured remote sync storage.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectNetwork,
		LongRunning:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in AttachmentDownloadIn) (AttachmentDownloadOut, error) {
		return handleAttachmentDownload(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.reveal",
		Description: "Reveal an attachment file in the host OS file manager.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonDesktopOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonLocalOnly),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in AttachmentShellIn) (AttachmentShellOut, error) {
		return handleAttachmentReveal(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "attachment.open",
		Description: "Open an attachment file in the host OS default application.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonDesktopOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonLocalOnly),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in AttachmentShellIn) (AttachmentShellOut, error) {
		return handleAttachmentOpen(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "attachment.resolve-link",
		Description: "Parse and validate an armari://open?... deep link against visible library attachments.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonDesktopOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonLocalOnly),
		},
		Effect: op.EffectRead,
	}, func(ctx context.Context, caller op.Caller, in AttachmentResolveLinkIn) (OpenTargetView, error) {
		return handleAttachmentResolveLink(ctx, deps, caller, in)
	})
}

func projectAttachmentDetail(a model.Attachment, caller op.Caller, libDir string) AttachmentDetailView {
	return AttachmentDetailView{
		AttachmentView: projectAttachment(a, caller, libDir),
		PaperID:        a.PaperID,
	}
}

func handleAttachmentList(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentListIn) (AttachmentListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AttachmentListOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AttachmentListOut, error) {
		paperID, err := resolveVisiblePaperSelectorInput(ctx, tx, in.Selector, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return AttachmentListOut{}, err
		}
		attsMap, err := loadAttachmentsMap(ctx, tx, []string{paperID})
		if err != nil {
			return AttachmentListOut{}, errs.Wrap(errs.CodeInternal, "list attachments", err)
		}
		atts := attsMap[paperID]
		libDir := deps.libraryDir(ctx)
		views := make([]AttachmentView, 0, len(atts))
		for _, a := range atts {
			views = append(views, projectAttachment(a, caller, libDir))
		}
		return AttachmentListOut{PaperID: paperID, Attachments: views}, nil
	})
}

func handleAttachmentGet(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentGetIn) (AttachmentDetailView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AttachmentDetailView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AttachmentDetailView, error) {
		att, err := loadVisibleAttachmentInTx(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return AttachmentDetailView{}, err
		}
		return projectAttachmentDetail(att, caller, deps.libraryDir(ctx)), nil
	})
}

func handleAttachmentImport(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentImportIn) (AttachmentDetailView, error) {
	linkMode := strings.TrimSpace(in.LinkMode)
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	if linkMode != model.LinkManaged && linkMode != model.LinkLinked {
		return AttachmentDetailView{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported linkMode %q", in.LinkMode)).WithCommitState(errs.CommitNotCommitted)
	}
	if in.MoveSource && linkMode != model.LinkManaged {
		return AttachmentDetailView{}, errs.New(errs.CodeInvalidArgument, "moveSource requires managed linkMode").WithCommitState(errs.CommitNotCommitted)
	}

	kind, val, err := in.Selector.Validate()
	if err != nil {
		return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	role := strings.TrimSpace(in.Role)
	if role == "" {
		role = files.RoleMain
	}

	runner, err := deps.txRunner()
	if err != nil {
		return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	receipts := deps.receiptStore(runner)
	hashIn := struct {
		Selector   op.Selector `json:"selector"`
		Path       string      `json:"path"`
		Role       string      `json:"role"`
		LinkMode   string      `json:"linkMode"`
		MoveSource bool        `json:"moveSource"`
	}{
		Selector:   in.Selector,
		Path:       strings.TrimSpace(in.Path),
		Role:       role,
		LinkMode:   linkMode,
		MoveSource: in.MoveSource,
	}
	inputHash, err := op.CanonicalHash(hashIn)
	if err != nil {
		return AttachmentDetailView{}, errs.Wrap(errs.CodeInternal, "hash request input", err).WithCommitState(errs.CommitNotCommitted)
	}

	reqKey := op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    "attachment.import",
		Principal: caller.Principal,
		RequestID: strings.TrimSpace(in.RequestID),
	}

	// Check existing receipt BEFORE touching or resolving the local source path on disk.
	if cached, ok, _, _, lErr := lookupExistingReceipt[AttachmentDetailView](ctx, deps.CommonDeps, caller, "attachment.import", in.RequestID, hashIn); lErr != nil {
		return AttachmentDetailView{}, lErr
	} else if ok {
		return cached, nil
	}

	resolvedPath, err := resolveLocalImportPath(caller, in.Path, deps.AllowedImportDirs)
	if err != nil {
		return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	var (
		paperID  string
		nameMeta files.NameMeta
	)
	paperID, err = withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (string, error) {
		pid, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return "", err
		}
		rec, err := loadPaperRecordInTx(ctx, tx, pid)
		if err != nil {
			return "", mapDomainError(err)
		}
		nameMeta = files.NameMetaFromPaper(rec.paper)
		return pid, nil
	})
	if err != nil {
		return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	var tmpl string
	if deps.FilenameTemplate != nil {
		tmpl = deps.FilenameTemplate(ctx)
	}

	if deps.DB != nil {
		defer deps.DB.RLockLibraryRoot()()
	}
	libDir := deps.libraryDir(ctx)
	staged, err := files.StageAttachment(libDir, files.ImportOptions{
		PaperID:    paperID,
		Role:       role,
		LinkMode:   linkMode,
		SourcePath: resolvedPath,
		Meta:       nameMeta,
		Template:   tmpl,
		AddedAt:    deps.nowMilli(),
	}, deps.TestHooks.stageHooks())
	if err != nil {
		return AttachmentDetailView{}, errs.FromError(mapDomainError(err)).WithCommitState(errs.CommitNotCommitted)
	}
	att, info := staged.Att, staged.Info
	if ext := strings.ToLower(filepath.Ext(resolvedPath)); ext == ".md" || ext == ".markdown" || ext == ".mdown" {
		ct := strings.ToLower(strings.TrimSpace(att.ContentType))
		if ct == "" || strings.HasPrefix(ct, "text/plain") || ct == "text/html" || ct == "application/octet-stream" {
			att.ContentType = "text/markdown"
		}
	}
	// The managed copy stays pending until the commit (spec.md section 6.1).
	committed := false
	defer func() {
		if !committed {
			staged.Discard(libDir)
		}
	}()

	var out AttachmentDetailView
	var replayed bool
	if err := runner.WithTx(ctx, func(tx *sql.Tx) error {
		if reqKey.RequestID != "" {
			rec, lErr := receipts.LookupTx(ctx, tx, reqKey)
			if lErr != nil {
				return lErr
			}
			nowMs := deps.nowMilli()
			if rec != nil && (rec.ExpiresAt == 0 || rec.ExpiresAt > nowMs) {
				if rec.InputHash != inputHash {
					return errs.New(errs.CodeRequestIDConflict, "requestId already used with different input parameters").
						WithCommitState(errs.CommitNotCommitted)
				}
				var cached AttachmentDetailView
				if uErr := json.Unmarshal(rec.ResultJSON, &cached); uErr != nil {
					return errs.Wrap(errs.CodeInternal, "decode attachment.import receipt", uErr)
				}
				out = cached
				replayed = true
				return nil
			}
		}

		if err := ensureVisiblePaperID(ctx, tx, paperID, caller.CanSeePrivate(), caller.CanSeeTrash()); err != nil {
			return err
		}
		if err := files.InsertAttachmentTx(ctx, tx, *att); err != nil {
			return mapDomainError(err)
		}
		if att.ContentType == "application/pdf" {
			parsePayload, mErr := json.Marshal(struct {
				PaperID      string `json:"paper_id"`
				AttachmentID string `json:"attachment_id"`
				SHA256       string `json:"sha256"`
			}{
				PaperID:      paperID,
				AttachmentID: att.ID,
				SHA256:       att.SHA256,
			})
			if mErr != nil {
				return errs.Wrap(errs.CodeInternal, "marshal parse payload", mErr)
			}
			if _, _, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
				Kind:      model.JobParseBuiltin,
				PaperID:   paperID,
				Payload:   parsePayload,
				DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobParseBuiltin, paperID, att.SHA256),
			}); err != nil {
				return err
			}
		}

		if deps.TestHooks != nil && deps.TestHooks.BeforeCommit != nil {
			if hErr := deps.TestHooks.BeforeCommit(); hErr != nil {
				return errs.FromError(hErr).WithCommitState(errs.CommitNotCommitted)
			}
		}

		out = projectAttachmentDetail(*att, caller, libDir)
		return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, out)
	}); err != nil {
		return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	if replayed {
		return out, nil
	}
	committed = true

	// Publish before deleting the source; a failure keeps the source and leaves
	// the pending copy for the file check to complete.
	var publishErr error
	if deps.TestHooks != nil && deps.TestHooks.BeforePublish != nil {
		publishErr = deps.TestHooks.BeforePublish()
	}
	if publishErr == nil {
		publishErr = staged.Publish()
	}
	if publishErr != nil {
		deps.publishPaper(paperID)
		return AttachmentDetailView{}, errs.Wrap(errs.CodeInternal, "publish managed file after commit (the file check will complete it)", publishErr).WithCommitState(errs.CommitCommitted)
	}

	if linkMode == model.LinkManaged && in.MoveSource {
		deleted, reason, rmErr := files.VerifyAndRemoveSource(resolvedPath, info.SourceSize, info.SourceMTimeNano, info.SHA256)
		if rmErr != nil {
			return AttachmentDetailView{}, errs.Wrap(errs.CodeInternal, "verify/remove moveSource file after commit", rmErr).WithCommitState(errs.CommitCommitted)
		}
		out.SourceDeleted = &deleted
		out.SourceKeptReason = reason
	}

	deps.publishPaper(paperID)
	return out, nil
}

func handleAttachmentDelete(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentDeleteIn) (AttachmentDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return AttachmentDeleteOut{}, errs.New(errs.CodeInvalidArgument, "attachment id is required").WithCommitState(errs.CommitNotCommitted)
	}
	buildDelPlan := func(att model.Attachment) any {
		return struct {
			ID       string `json:"id"`
			PaperID  string `json:"paperId"`
			LinkMode string `json:"linkMode"`
			SHA256   string `json:"sha256"`
		}{ID: att.ID, PaperID: att.PaperID, LinkMode: att.LinkMode, SHA256: att.SHA256}
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AttachmentDeleteOut, error) {
			att, err := loadVisibleAttachmentInTx(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return AttachmentDeleteOut{}, err
			}
			token, err := computePlanToken("attachment.delete", buildDelPlan(att))
			if err != nil {
				return AttachmentDeleteOut{}, err
			}
			return AttachmentDeleteOut{
				Deleted:   false,
				PaperID:   att.PaperID,
				DryRun:    true,
				PlanToken: token,
				Changes:   []op.DryRunChange{{Kind: "deleteAttachment", Target: att.ID, Detail: att.PaperID}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type delRef struct {
		PaperID  string `json:"paperId"`
		LinkMode string `json:"linkMode"`
	}

	var deletedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "attachment.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) (delRef, error) {
			att, err := loadVisibleAttachmentInTx(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return delRef{}, err
			}
			if err := verifyPlanToken("attachment.delete", in.PlanToken, buildDelPlan(att)); err != nil {
				return delRef{}, err
			}
			deletedChunkIDs, _ = collectChunkIDsWhereTx(ctx, tx, `attachment_id = ?`, att.ID)
			if err := chunk.DeleteAttachmentDocChunksTx(ctx, tx, att.ID); err != nil {
				return delRef{}, errs.Wrap(errs.CodeInternal, "delete attachment doc chunks", err)
			}
			if err := files.DeleteAttachmentTx(ctx, tx, att.ID, deps.nowMilli()); err != nil {
				return delRef{}, mapDomainError(err)
			}
			if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, att.PaperID); err != nil {
				return delRef{}, err
			}
			return delRef{PaperID: att.PaperID, LinkMode: att.LinkMode}, nil
		},
		func(ctx context.Context, ref delRef, replayed bool) (AttachmentDeleteOut, error) {
			if !replayed {
				deps.deleteVectors(deletedChunkIDs)
				deps.publishPaper(ref.PaperID)
				if ref.LinkMode == model.LinkManaged {
					if err := deps.flushPendingDeletes(ctx); err != nil && !errors.Is(err, store.ErrLockBusy) {
						return AttachmentDeleteOut{}, errs.Wrap(errs.CodeInternal, "flush deleted attachment file", err)
					}
				}
			}
			return AttachmentDeleteOut{Deleted: true, PaperID: ref.PaperID}, nil
		},
	)
}

func requireStoreDBAndPaper(ctx context.Context, deps AttachmentDeps, caller op.Caller, attID string) (*store.DB, model.Attachment, model.Paper, error) {
	sdb := deps.storeDB()
	if sdb == nil {
		return nil, model.Attachment{}, model.Paper{}, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	var (
		att model.Attachment
		rec paperRecord
	)
	if err := withReadTxErrorOnly(ctx, sdb.Reader(), func(tx *sql.Tx) error {
		var loadErr error
		att, loadErr = loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if loadErr != nil {
			return loadErr
		}
		rec, loadErr = loadPaperRecordInTx(ctx, tx, att.PaperID)
		if loadErr != nil {
			return mapDomainError(loadErr)
		}
		return nil
	}); err != nil {
		return nil, model.Attachment{}, model.Paper{}, err
	}
	return sdb, att, rec.paper, nil
}

func lookupExistingReceipt[Out any](ctx context.Context, common CommonDeps, caller op.Caller, opName, requestID string, hashInput any) (out Out, found bool, reqKey op.ReceiptKey, inputHash string, err error) {
	reqKey = op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    opName,
		Principal: caller.Principal,
		RequestID: strings.TrimSpace(requestID),
	}
	inputHash, err = op.CanonicalHash(hashInput)
	if err != nil {
		return out, false, reqKey, "", errs.Wrap(errs.CodeInternal, "hash request input", err).WithCommitState(errs.CommitNotCommitted)
	}
	if reqKey.RequestID == "" {
		return out, false, reqKey, inputHash, nil
	}
	runner, rErr := common.txRunner()
	if rErr != nil {
		return out, false, reqKey, inputHash, errs.FromError(rErr).WithCommitState(errs.CommitNotCommitted)
	}
	receipts := common.receiptStore(runner)
	var cached *Out
	if lErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
		rec, err := receipts.LookupTx(ctx, tx, reqKey)
		if err != nil {
			return err
		}
		if rec != nil && (rec.ExpiresAt == 0 || rec.ExpiresAt > common.nowMilli()) {
			if rec.InputHash != inputHash {
				return errs.New(errs.CodeRequestIDConflict, "requestId already used with different input parameters").
					WithCommitState(errs.CommitNotCommitted)
			}
			var decoded Out
			if err := json.Unmarshal(rec.ResultJSON, &decoded); err != nil {
				return errs.Wrap(errs.CodeInternal, "decode idempotency receipt", err)
			}
			cached = &decoded
		}
		return nil
	}); lErr != nil {
		return out, false, reqKey, inputHash, lErr
	}
	if cached != nil {
		return *cached, true, reqKey, inputHash, nil
	}
	return out, false, reqKey, inputHash, nil
}

func recordReceiptInTx[Out any](ctx context.Context, common CommonDeps, runner op.TxRunner, tx *sql.Tx, key op.ReceiptKey, inputHash string, out Out) error {
	if key.RequestID == "" {
		return nil
	}
	receipts := common.receiptStore(runner)
	rec, err := receipts.LookupTx(ctx, tx, key)
	if err != nil {
		return err
	}
	now := common.nowFunc()().UTC()
	if rec != nil && (rec.ExpiresAt == 0 || rec.ExpiresAt > now.UnixMilli()) {
		if rec.InputHash != inputHash {
			return errs.New(errs.CodeRequestIDConflict, "requestId already used with different input parameters").
				WithCommitState(errs.CommitNotCommitted)
		}
		return nil
	}
	raw, err := op.Marshal(out)
	if err != nil {
		return errs.Wrap(errs.CodeInternal, "marshal receipt payload", err)
	}
	return receipts.SaveTx(ctx, tx, op.Receipt{
		Key:        key,
		InputHash:  inputHash,
		ResultJSON: raw,
		CreatedAt:  now.UnixMilli(),
		ExpiresAt:  now.Add(op.DefaultReceiptTTL).UnixMilli(),
	})
}

func handleAttachmentConvert(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentConvertIn) (AttachmentDetailView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	if cached, ok, reqKey, inputHash, err := lookupExistingReceipt[AttachmentDetailView](ctx, deps.CommonDeps, caller, "attachment.convert", in.RequestID, hashIn); err != nil {
		return AttachmentDetailView{}, err
	} else if ok {
		return cached, nil
	} else {
		sdb, att, paper, err := requireStoreDBAndPaper(ctx, deps, caller, in.ID)
		if err != nil {
			return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		var tmpl string
		if deps.FilenameTemplate != nil {
			tmpl = deps.FilenameTemplate(ctx)
		}
		defer sdb.RLockLibraryRoot()()
		libDir := deps.libraryDir(ctx)
		var finalView AttachmentDetailView
		updated, err := files.ConvertToManagedWithTx(ctx, sdb, libDir, att.ID, files.NameMetaFromPaper(paper), tmpl, func(tx *sql.Tx, u *model.Attachment) error {
			finalView = projectAttachmentDetail(*u, caller, libDir)
			return recordReceiptInTx(ctx, deps.CommonDeps, sdb, tx, reqKey, inputHash, finalView)
		})
		if err != nil {
			return AttachmentDetailView{}, mapDomainError(err)
		}
		deps.publishPaper(updated.PaperID)
		return finalView, nil
	}
}

func handleAttachmentRelink(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentRelinkIn) (AttachmentDetailView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	if cached, ok, reqKey, inputHash, err := lookupExistingReceipt[AttachmentDetailView](ctx, deps.CommonDeps, caller, "attachment.relink", in.RequestID, hashIn); err != nil {
		return AttachmentDetailView{}, err
	} else if ok {
		return cached, nil
	} else {
		resolvedPath, err := resolveLocalImportPath(caller, in.Path, deps.AllowedImportDirs)
		if err != nil {
			return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		sdb, att, _, err := requireStoreDBAndPaper(ctx, deps, caller, in.ID)
		if err != nil {
			return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		defer sdb.RLockLibraryRoot()()
		libDir := deps.libraryDir(ctx)
		var finalView AttachmentDetailView
		updated, err := files.RelinkAttachmentWithTx(ctx, sdb, libDir, att.ID, resolvedPath, func(tx *sql.Tx, u *model.Attachment) error {
			if u.Role == files.RoleMain && strings.EqualFold(u.ContentType, "application/pdf") && u.SHA256 != "" {
				// Parses of the previous content are no longer current.
				if err := parse.ClearStaleCurrentTx(ctx, tx, u.ID); err != nil {
					return err
				}
				var parsed int
				err := tx.QueryRowContext(ctx, `SELECT 1 FROM parsed_docs WHERE attachment_id = ? AND attachment_sha256 = ? AND is_current = 1 LIMIT 1`, u.ID, u.SHA256).Scan(&parsed)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if errors.Is(err, sql.ErrNoRows) && deps.Queue != nil {
					parsePayload, _ := json.Marshal(struct {
						PaperID      string `json:"paper_id"`
						AttachmentID string `json:"attachment_id"`
						SHA256       string `json:"sha256"`
					}{
						PaperID:      u.PaperID,
						AttachmentID: u.ID,
						SHA256:       u.SHA256,
					})
					if _, _, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
						Kind:      model.JobParseBuiltin,
						PaperID:   u.PaperID,
						Payload:   parsePayload,
						DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobParseBuiltin, u.PaperID, u.SHA256),
					}); err != nil {
						return err
					}
				}
			}
			finalView = projectAttachmentDetail(*u, caller, libDir)
			return recordReceiptInTx(ctx, deps.CommonDeps, sdb, tx, reqKey, inputHash, finalView)
		})
		if err != nil {
			return AttachmentDetailView{}, mapDomainError(err)
		}
		deps.publishPaper(updated.PaperID)
		return finalView, nil
	}
}

func handleAttachmentRename(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentRenameIn) (AttachmentDetailView, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	if cached, ok, reqKey, inputHash, err := lookupExistingReceipt[AttachmentDetailView](ctx, deps.CommonDeps, caller, "attachment.rename", in.RequestID, hashIn); err != nil {
		return AttachmentDetailView{}, err
	} else if ok {
		return cached, nil
	} else {
		sdb, att, paper, err := requireStoreDBAndPaper(ctx, deps, caller, in.ID)
		if err != nil {
			return AttachmentDetailView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		tmpl := strings.TrimSpace(in.Template)
		if tmpl == "" && deps.FilenameTemplate != nil {
			tmpl = deps.FilenameTemplate(ctx)
		}
		defer sdb.RLockLibraryRoot()()
		libDir := deps.libraryDir(ctx)
		var finalView AttachmentDetailView
		updated, err := files.RenameByTemplateWithTx(ctx, sdb, libDir, att.ID, files.NameMetaFromPaper(paper), tmpl, func(tx *sql.Tx, u *model.Attachment) error {
			finalView = projectAttachmentDetail(*u, caller, libDir)
			return recordReceiptInTx(ctx, deps.CommonDeps, sdb, tx, reqKey, inputHash, finalView)
		})
		if err != nil {
			return AttachmentDetailView{}, mapDomainError(err)
		}
		deps.publishPaper(updated.PaperID)
		return finalView, nil
	}
}

func handleAttachmentCheck(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentCheckIn) (AttachmentCheckOut, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	if cached, ok, reqKey, inputHash, err := lookupExistingReceipt[AttachmentCheckOut](ctx, deps.CommonDeps, caller, "attachment.check", in.RequestID, hashIn); err != nil {
		return AttachmentCheckOut{}, err
	} else if ok {
		return cached, nil
	} else {
		sdb := deps.storeDB()
		if sdb == nil {
			return AttachmentCheckOut{}, errs.New(errs.CodeUnavailable, "library database is not configured")
		}

		var targetIDs []string
		err := withReadTxErrorOnly(ctx, sdb.Reader(), func(tx *sql.Tx) error {
			switch {
			case strings.TrimSpace(in.ID) != "":
				att, err := loadVisibleAttachmentInTx(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
				if err != nil {
					return err
				}
				targetIDs = []string{att.ID}
			case in.Selector != nil:
				paperID, err := resolveVisiblePaperSelectorInput(ctx, tx, *in.Selector, caller.CanSeePrivate(), caller.CanSeeTrash())
				if err != nil {
					return err
				}
				attsMap, err := loadAttachmentsMap(ctx, tx, []string{paperID})
				if err != nil {
					return errs.Wrap(errs.CodeInternal, "list paper attachments", err)
				}
				for _, a := range attsMap[paperID] {
					targetIDs = append(targetIDs, a.ID)
				}
			case in.All:
				privClause := ""
				if !caller.CanSeePrivate() {
					privClause = " AND p.private = 0"
				}
				trashClause := "p.deleted_at IS NULL"
				if caller.CanSeeTrash() {
					trashClause = "1 = 1"
				}
				rows, err := tx.QueryContext(ctx, `
					SELECT a.id FROM attachments a
					JOIN papers p ON p.id = a.paper_id
					WHERE `+trashClause+privClause+`
					ORDER BY a.added_at ASC, a.id ASC
				`)
				if err != nil {
					return errs.Wrap(errs.CodeInternal, "list visible attachments", err)
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						return errs.Wrap(errs.CodeInternal, "scan attachment id", err)
					}
					targetIDs = append(targetIDs, id)
				}
				return rows.Err()
			default:
				return errs.New(errs.CodeInvalidArgument, "provide id, selector, or all=true")
			}
			return nil
		})
		if err != nil {
			return AttachmentCheckOut{}, err
		}

		libDir := deps.libraryDir(ctx)
		results := make([]AttachmentCheckItem, 0, len(targetIDs))
		changedPapers := map[string]bool{}
		for _, id := range targetIDs {
			res, err := files.CheckAndUpdateAttachment(ctx, sdb, libDir, id)
			if err != nil {
				return AttachmentCheckOut{}, mapDomainError(err)
			}
			loaded, loadErr := withReadTx(ctx, sdb.Reader(), func(tx *sql.Tx) (AttachmentDetailView, error) {
				att, err := loadVisibleAttachmentInTx(ctx, tx, id, caller.CanSeePrivate(), caller.CanSeeTrash())
				if err != nil {
					return AttachmentDetailView{}, err
				}
				return projectAttachmentDetail(att, caller, libDir), nil
			})
			if loadErr != nil {
				return AttachmentCheckOut{}, loadErr
			}
			changed := res.OldState != res.NewState
			if changed {
				changedPapers[res.PaperID] = true
			}
			results = append(results, AttachmentCheckItem{
				Attachment: loaded,
				Changed:    changed,
				PrevState:  res.OldState,
			})
		}
		out := AttachmentCheckOut{Results: results}
		if reqKey.RequestID != "" {
			if err := sdb.WithTx(ctx, func(tx *sql.Tx) error {
				return recordReceiptInTx(ctx, deps.CommonDeps, sdb, tx, reqKey, inputHash, out)
			}); err != nil {
				return AttachmentCheckOut{}, err
			}
		}
		if len(changedPapers) > 0 {
			ids := make([]string, 0, len(changedPapers))
			for pid := range changedPapers {
				ids = append(ids, pid)
			}
			deps.publishPaper(ids...)
		}
		return out, nil
	}
}

func withReadTxErrorOnly(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	_, err := withReadTx(ctx, db, func(tx *sql.Tx) (struct{}, error) {
		return struct{}{}, fn(tx)
	})
	return err
}

func handleAttachmentDownload(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentDownloadIn) (AttachmentDownloadOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AttachmentDownloadOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	att, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (model.Attachment, error) {
		return loadVisibleAttachmentInTx(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
	})
	if err != nil {
		return AttachmentDownloadOut{}, err
	}
	if err := deps.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindFetchPDF, PaperID: att.PaperID}, nil); err != nil {
		return AttachmentDownloadOut{}, err
	}
	if deps.RemoteDownloader == nil {
		return AttachmentDownloadOut{}, errs.New(errs.CodeUnsupported, "remote sync attachment download is not configured")
	}
	if err := deps.RemoteDownloader(ctx, att.ID); err != nil {
		return AttachmentDownloadOut{}, mapDomainError(err)
	}
	refreshed, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (AttachmentDetailView, error) {
		loaded, err := loadVisibleAttachmentInTx(ctx, tx, att.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return AttachmentDetailView{}, err
		}
		return projectAttachmentDetail(loaded, caller, deps.libraryDir(ctx)), nil
	})
	if err != nil {
		return AttachmentDownloadOut{}, err
	}
	deps.publishPaper(att.PaperID)
	return AttachmentDownloadOut{Attachment: refreshed}, nil
}

func handleAttachmentReveal(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentShellIn) (AttachmentShellOut, error) {
	return runAttachmentShellAction(ctx, deps, caller, in.ID, func(absPath string) error {
		return deps.Shell.RevealFile(ctx, absPath)
	})
}

func handleAttachmentOpen(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentShellIn) (AttachmentShellOut, error) {
	return runAttachmentShellAction(ctx, deps, caller, in.ID, func(absPath string) error {
		return deps.Shell.OpenExternal(ctx, absPath)
	})
}

func runAttachmentShellAction(ctx context.Context, deps AttachmentDeps, caller op.Caller, attID string, fn func(absPath string) error) (AttachmentShellOut, error) {
	if caller.IsRemote() || !caller.Host.Dialogs || deps.Shell == nil {
		return AttachmentShellOut{}, errs.New(errs.CodeUnsupported, "OS shell file actions require local host GUI support")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AttachmentShellOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	att, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (model.Attachment, error) {
		return loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
	})
	if err != nil {
		return AttachmentShellOut{}, err
	}
	absPath, err := files.ResolvePath(att, deps.libraryDir(ctx))
	if err != nil {
		return AttachmentShellOut{}, mapDomainError(err)
	}
	if err := fn(absPath); err != nil {
		return AttachmentShellOut{}, errs.Wrap(errs.CodeInternal, "execute host shell action", err)
	}
	return AttachmentShellOut{AttachmentID: att.ID, Executed: true}, nil
}

func handleAttachmentResolveLink(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentResolveLinkIn) (OpenTargetView, error) {
	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || !strings.EqualFold(u.Scheme, "armari") {
		return OpenTargetView{}, errs.New(errs.CodeInvalidArgument, "invalid armari:// deep link URL")
	}
	action := strings.ToLower(strings.Trim(u.Host+u.Path, "/"))
	if action != "open" {
		return OpenTargetView{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported deep link action %q", action))
	}
	q := u.Query()
	attID := strings.TrimSpace(q.Get("attachment_id"))
	if attID == "" {
		attID = strings.TrimSpace(q.Get("attachment"))
	}
	if attID == "" {
		return OpenTargetView{}, errs.New(errs.CodeInvalidArgument, "deep link missing attachment id")
	}
	pageIdx := 0
	if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
		p, pErr := strconv.Atoi(rawPage)
		if pErr != nil || p < 0 {
			return OpenTargetView{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid deep link page %q", rawPage))
		}
		pageIdx = p
	}
	var rects []model.Rect
	if rawRects := strings.TrimSpace(q.Get("rects")); rawRects != "" {
		if rErr := json.Unmarshal([]byte(rawRects), &rects); rErr != nil {
			return OpenTargetView{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid deep link rects: %v", rErr))
		}
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return OpenTargetView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}

	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (OpenTargetView, error) {
		att, err := loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return OpenTargetView{}, err
		}
		sha := strings.TrimSpace(q.Get("sha256"))
		if sha == "" {
			sha = att.SHA256
		}
		return OpenTargetView{
			PaperID:      att.PaperID,
			AttachmentID: att.ID,
			PageIndex:    pageIdx,
			SHA256:       sha,
			Rects:        rects,
			Quote:        strings.TrimSpace(q.Get("quote")),
			PDFURL:       "armari-pdf://localhost/" + url.PathEscape(att.ID),
			RawURL:       in.URL,
		}, nil
	})
}
