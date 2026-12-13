package resident

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func resolveAttachmentRecord(ctx context.Context, db *store.DB, lib *library.Store, libDir string, caller op.Caller, attachmentID string) (*model.Attachment, model.Paper, string, error) {
	if db == nil || lib == nil {
		return nil, model.Paper{}, "", errs.New(errs.CodeUnavailable, "library runtime is not ready")
	}
	att, err := files.GetAttachment(ctx, db, attachmentID)
	if err != nil {
		if errors.Is(err, files.ErrNotFound) {
			return nil, model.Paper{}, "", os.ErrNotExist
		}
		return nil, model.Paper{}, "", fmt.Errorf("load attachment %s: %w", attachmentID, err)
	}
	paper, err := lib.GetPaper(ctx, att.PaperID)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			return nil, model.Paper{}, "", os.ErrNotExist
		}
		return nil, model.Paper{}, "", fmt.Errorf("load paper %s: %w", att.PaperID, err)
	}
	if (paper.DeletedAt != nil && !caller.CanSeeTrash()) || (paper.Private && !caller.CanSeePrivate()) {
		return nil, model.Paper{}, "", os.ErrNotExist
	}
	resolvedPath, err := files.ResolvePath(*att, libDir)
	if err != nil {
		return nil, model.Paper{}, "", fmt.Errorf("resolve attachment %s: %w", attachmentID, err)
	}
	return att, paper, resolvedPath, nil
}

// ResolveAttachmentPDF resolves attachmentID to a validated PDF serving target
// while enforcing trash and private-paper visibility for caller.
func ResolveAttachmentPDF(ctx context.Context, db *store.DB, lib *library.Store, libDir string, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	att, _, resolvedPath, err := resolveAttachmentRecord(ctx, db, lib, libDir, caller, attachmentID)
	if err != nil {
		return pdfserve.ResolvedAttachment{}, err
	}
	out := pdfserve.ResolvedAttachment{
		Path:        resolvedPath,
		ContentType: att.ContentType,
		LinkMode:    att.LinkMode,
	}
	if att.LinkMode == model.LinkManaged {
		out.RootDir = libDir
		out.RelPath = att.Path
	}
	return out, nil
}

// ResolveAttachmentDownload resolves attachmentID to a hash-verified managed
// download target while enforcing trash and private-paper visibility for caller.
func ResolveAttachmentDownload(ctx context.Context, db *store.DB, lib *library.Store, libDir string, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error) {
	att, paper, resolvedPath, err := resolveAttachmentRecord(ctx, db, lib, libDir, caller, attachmentID)
	if err != nil {
		return pdfserve.DownloadAttachment{}, err
	}
	if att.LinkMode != model.LinkManaged {
		return pdfserve.DownloadAttachment{}, pdfserve.ErrDownloadNotManaged
	}
	suggested := filepath.Base(filepath.FromSlash(att.Path))
	if suggested == "" || suggested == "." || suggested == ".." {
		suggested = strings.TrimSpace(paper.CitationKey)
		if suggested == "" {
			suggested = strings.TrimSpace(paper.Title)
		}
	}
	dataDir := ""
	if db != nil {
		dataDir = db.DataDir()
	}
	return pdfserve.DownloadAttachment{
		ID:          att.ID,
		Path:        resolvedPath,
		ContentType: att.ContentType,
		SHA256:      att.SHA256,
		Size:        att.Size,
		State:       att.State,
		LinkMode:    att.LinkMode,
		RootDir:     libDir,
		DataDir:     dataDir,
		RelPath:     att.Path,
		Filename:    suggested,
	}, nil
}

// ServeAnnotatedPDF resolves a visible managed PDF attachment for caller via
// ResolveAttachmentDownload, verifies confinement/size/SHA-256 via pdfserve,
// loads its stored annotations, and streams an annotated PDF copy to w without
// touching the source PDF bytes on disk.
func ServeAnnotatedPDF(
	ctx context.Context,
	db *store.DB,
	lib *library.Store,
	libDir string,
	caller op.Caller,
	attachmentID string,
	eng *pdfannot.Engine,
	w http.ResponseWriter,
	r *http.Request,
) error {
	resolved, err := ResolveAttachmentDownload(ctx, db, lib, libDir, caller, attachmentID)
	if err != nil {
		return err
	}
	if db == nil || db.Reader() == nil {
		return errs.New(errs.CodeUnavailable, "library database is not initialized")
	}
	tx, err := db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return errs.Wrap(errs.CodeInternal, "begin annotation read tx", err)
	}
	defer func() { _ = tx.Rollback() }()
	anns, err := library.ListAnnotationsByAttachmentQuery(ctx, tx, attachmentID)
	if err != nil {
		return errs.Wrap(errs.CodeInternal, "load attachment annotations", err)
	}
	return pdfserve.WriteVerifiedAnnotatedPDF(ctx, w, r, resolved, anns, eng)
}

// ResolvePDF resolves attachmentID for Range-enabled PDF serving on the target library.
func (h *Host) ResolvePDF(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.ResolvedAttachment, error) {
	lib, err := h.Resolve(ctx, caller.LibraryID)
	if err != nil {
		return pdfserve.ResolvedAttachment{}, err
	}
	if caller.IsRemote() {
		if rerr := h.IsLibraryRemoteAllowed(ctx, lib.ID); rerr != nil {
			return pdfserve.ResolvedAttachment{}, os.ErrNotExist
		}
	}
	if lib.Container == nil || lib.Container.Library == nil {
		return pdfserve.ResolvedAttachment{}, errs.New(errs.CodeUnavailable, "library store is not initialized")
	}
	libDir := lib.LibDir
	if d, derr := lib.Container.LibraryDir(ctx); derr == nil && strings.TrimSpace(d) != "" {
		libDir = d
	}
	return ResolveAttachmentPDF(ctx, lib.DB, lib.Container.Library, libDir, caller, attachmentID)
}

// ResolveDownload resolves attachmentID for hash-verified managed attachment downloads.
func (h *Host) ResolveDownload(ctx context.Context, caller op.Caller, attachmentID string) (pdfserve.DownloadAttachment, error) {
	lib, err := h.Resolve(ctx, caller.LibraryID)
	if err != nil {
		return pdfserve.DownloadAttachment{}, err
	}
	if caller.IsRemote() {
		if rerr := h.IsLibraryRemoteAllowed(ctx, lib.ID); rerr != nil {
			return pdfserve.DownloadAttachment{}, os.ErrNotExist
		}
	}
	if lib.Container == nil || lib.Container.Library == nil {
		return pdfserve.DownloadAttachment{}, errs.New(errs.CodeUnavailable, "library store is not initialized")
	}
	libDir := lib.LibDir
	if d, derr := lib.Container.LibraryDir(ctx); derr == nil && strings.TrimSpace(d) != "" {
		libDir = d
	}
	return ResolveAttachmentDownload(ctx, lib.DB, lib.Container.Library, libDir, caller, attachmentID)
}

// ServeAnnotatedPDF streams an annotated PDF copy for attachmentID to w.
func (h *Host) ServeAnnotatedPDF(ctx context.Context, w http.ResponseWriter, req *http.Request, caller op.Caller, attachmentID string) error {
	lib, err := h.Resolve(ctx, caller.LibraryID)
	if err != nil {
		return err
	}
	if caller.IsRemote() {
		if rerr := h.IsLibraryRemoteAllowed(ctx, lib.ID); rerr != nil {
			return os.ErrNotExist
		}
	}
	if lib.Container == nil || lib.Container.Library == nil {
		return errs.New(errs.CodeUnavailable, "library store is not initialized")
	}
	libDir := lib.LibDir
	if d, derr := lib.Container.LibraryDir(ctx); derr == nil && strings.TrimSpace(d) != "" {
		libDir = d
	}
	eng, _ := lib.Container.PDFAnnotEngine(ctx)
	return ServeAnnotatedPDF(ctx, lib.DB, lib.Container.Library, libDir, caller, attachmentID, eng, w, req)
}
