package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/pathutil"
)

// AnnotationImportPDFIn imports standard PDF /Annot annotations embedded in a
// library attachment PDF into Armari's annotations table.
type AnnotationImportPDFIn struct {
	WriteOpts
	LibraryID          string `json:"libraryId,omitzero" jsonschema:"Optional target library ID (must match caller library)"`
	AttachmentID       string `json:"attachmentId" jsonschema:"Target PDF attachment ID"`
	SkipTextExtraction bool   `json:"skipTextExtraction,omitzero" jsonschema:"Skip extracting underlying PDF text for highlight/underline annotations"`
}

// AnnotationImportPDFOut reports the result or dry-run preview of importing
// embedded annotations from a PDF attachment.
type AnnotationImportPDFOut struct {
	AttachmentID string           `json:"attachmentId"`
	PaperID      string           `json:"paperId"`
	Found        int              `json:"found"`
	Imported     int              `json:"imported"`
	Duplicates   int              `json:"duplicates"`
	DryRun       bool             `json:"dryRun,omitzero"`
	PlanToken    string           `json:"planToken,omitzero"`
	Annotations  []AnnotationView `json:"annotations"`
}

// AnnotationExportPDFIn exports Armari annotations for a PDF attachment onto a
// newly written PDF copy (never overwriting the source PDF or an existing file
// without explicit confirmation).
type AnnotationExportPDFIn struct {
	WriteOpts
	LibraryID        string `json:"libraryId,omitzero" jsonschema:"Optional target library ID (must match caller library)"`
	AttachmentID     string `json:"attachmentId" jsonschema:"Source PDF attachment ID"`
	DestPath         string `json:"destPath" armari:"localPath" jsonschema:"Destination file path for the annotated PDF copy"`
	Author           string `json:"author,omitzero" jsonschema:"PDF annotation author (/T) metadata (default armari)"`
	ConfirmOverwrite bool   `json:"confirmOverwrite,omitzero" jsonschema:"Must be true to overwrite an existing destination file or the original source PDF"`
}

// AnnotationExportPDFOut reports the outcome or dry-run preview of exporting
// Armari annotations onto a PDF copy.
type AnnotationExportPDFOut struct {
	AttachmentID           string `json:"attachmentId"`
	PaperID                string `json:"paperId"`
	DestPath               string `json:"destPath,omitzero"`
	Filename               string `json:"filename,omitzero"`
	AnnotationCount        int    `json:"annotationCount"`
	BytesWritten           int64  `json:"bytesWritten,omitzero"`
	OverwroteExisting      bool   `json:"overwroteExisting,omitzero"`
	OverwroteSource        bool   `json:"overwroteSource,omitzero"`
	WouldOverwriteExisting bool   `json:"wouldOverwriteExisting,omitzero"`
	WouldOverwriteSource   bool   `json:"wouldOverwriteSource,omitzero"`
	DryRun                 bool   `json:"dryRun,omitzero"`
	PlanToken              string `json:"planToken,omitzero"`
}

func resolveAttachmentPDFPath(deps AnnotationDeps, ctx context.Context, att model.Attachment) (string, error) {
	isPDF := strings.EqualFold(strings.TrimSpace(att.ContentType), "application/pdf") ||
		strings.EqualFold(filepath.Ext(att.Path), ".pdf")
	if !isPDF {
		return "", errs.New(errs.CodeInvalidArgument, "attachment is not a PDF file").WithCommitState(errs.CommitNotCommitted)
	}
	absPath, err := files.ResolvePath(att, deps.libraryDir(ctx))
	if err != nil {
		return "", errs.FromError(mapDomainError(err)).WithCommitState(errs.CommitNotCommitted)
	}
	st, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.New(errs.CodeNotFound, "attachment PDF file is missing on disk").WithCommitState(errs.CommitNotCommitted)
		}
		return "", errs.Wrap(errs.CodeInternal, "stat attachment PDF", err).WithCommitState(errs.CommitNotCommitted)
	}
	if !st.Mode().IsRegular() {
		return "", errs.New(errs.CodeInvalidArgument, "attachment path is not a regular file").WithCommitState(errs.CommitNotCommitted)
	}
	return absPath, nil
}

func importPDFAnnotationsWithDeps(ctx context.Context, deps AnnotationDeps, pdfPath string, opts pdfannot.ImportOptions) ([]pdfannot.ImportedAnnotation, error) {
	if deps.PDFAnnotFn != nil {
		eng, err := deps.PDFAnnotFn(ctx)
		if err != nil {
			return nil, err
		}
		if eng != nil {
			return eng.ImportFile(ctx, pdfPath, opts)
		}
	}
	return pdfannot.ImportFile(ctx, pdfPath, opts)
}

func exportPDFAnnotationsWithDeps(ctx context.Context, deps AnnotationDeps, srcPath, dstPath string, anns []model.Annotation, opts pdfannot.ExportOptions) error {
	if deps.PDFAnnotFn != nil {
		eng, err := deps.PDFAnnotFn(ctx)
		if err != nil {
			return err
		}
		if eng != nil {
			return eng.ExportCopy(ctx, srcPath, dstPath, anns, opts)
		}
	}
	return pdfannot.ExportCopy(ctx, srcPath, dstPath, anns, opts)
}

func handleAnnotationImportPDF(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationImportPDFIn) (AnnotationImportPDFOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AnnotationImportPDFOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	if _, err := deps.enforceCallerLibraryBinding(ctx, caller, in.LibraryID); err != nil {
		return AnnotationImportPDFOut{}, err
	}
	attID := strings.TrimSpace(in.AttachmentID)
	if attID == "" {
		return AnnotationImportPDFOut{}, errs.New(errs.CodeInvalidArgument, "attachmentId is required").WithCommitState(errs.CommitNotCommitted)
	}

	type attAndAnns struct {
		att      model.Attachment
		existing []model.Annotation
	}
	loaded, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (attAndAnns, error) {
		att, err := loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return attAndAnns{}, err
		}
		existing, err := library.ListAnnotationsByAttachmentQuery(ctx, tx, att.ID)
		if err != nil {
			return attAndAnns{}, mapDomainError(err)
		}
		return attAndAnns{att: att, existing: existing}, nil
	})
	if err != nil {
		return AnnotationImportPDFOut{}, err
	}
	att := loaded.att
	existing := loaded.existing

	absPath, err := resolveAttachmentPDFPath(deps, ctx, att)
	if err != nil {
		return AnnotationImportPDFOut{}, err
	}

	extracted, err := importPDFAnnotationsWithDeps(ctx, deps, absPath, pdfannot.ImportOptions{
		AttachmentID:       att.ID,
		SkipTextExtraction: in.SkipTextExtraction,
	})
	if err != nil {
		if errors.Is(err, pdfannot.ErrInvalidPDF) {
			return AnnotationImportPDFOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
		}
		return AnnotationImportPDFOut{}, errs.Wrap(errs.CodeInternal, "extract PDF annotations", err).WithCommitState(errs.CommitNotCommitted)
	}

	deduped := pdfannot.DeduplicateImported(existing, extracted)
	plan := struct {
		AttachmentID       string `json:"attachmentId"`
		SHA256             string `json:"sha256"`
		Found              int    `json:"found"`
		NewCount           int    `json:"newCount"`
		SkipTextExtraction bool   `json:"skipTextExtraction"`
	}{
		AttachmentID:       att.ID,
		SHA256:             att.SHA256,
		Found:              len(extracted),
		NewCount:           len(deduped),
		SkipTextExtraction: in.SkipTextExtraction,
	}

	if in.DryRun {
		token, err := computePlanToken("annotation.import-pdf", plan)
		if err != nil {
			return AnnotationImportPDFOut{}, err
		}
		views := make([]AnnotationView, 0, len(deduped))
		for _, inc := range deduped {
			views = append(views, projectAnnotationRecordView(library.AnnotationRecord{
				Annotation: inc.Annotation,
			}, att.PaperID, att.SHA256, caller))
		}
		return AnnotationImportPDFOut{
			AttachmentID: att.ID,
			PaperID:      att.PaperID,
			Found:        len(extracted),
			Imported:     len(deduped),
			Duplicates:   len(extracted) - len(deduped),
			DryRun:       true,
			PlanToken:    token,
			Annotations:  views,
		}, nil
	}

	if err := verifyPlanToken("annotation.import-pdf", in.PlanToken, plan); err != nil {
		return AnnotationImportPDFOut{}, err
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type importPDFRef struct {
		AttachmentID string   `json:"attachmentId"`
		PaperID      string   `json:"paperId"`
		Found        int      `json:"found"`
		ImportedIDs  []string `json:"importedIds"`
		Duplicates   int      `json:"duplicates"`
	}

	var removedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "annotation.import-pdf", in.RequestID, hashIn,
		func(tx *sql.Tx) (importPDFRef, error) {
			curAtt, err := loadVisibleAttachmentInTx(ctx, tx, att.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return importPDFRef{}, err
			}
			curExisting, err := library.ListAnnotationsByAttachmentQuery(ctx, tx, curAtt.ID)
			if err != nil {
				return importPDFRef{}, mapDomainError(err)
			}
			toInsert := pdfannot.DeduplicateImported(curExisting, extracted)
			nowMs := deps.nowMilli()
			createdIDs := make([]string, 0, len(toInsert))
			for _, inc := range toInsert {
				ann := inc.Annotation
				rec, _, cErr := library.CreateAnnotationTx(ctx, tx, nowMs, model.CreateAnnotationInput{
					AttachmentID: curAtt.ID,
					Type:         ann.Type,
					Text:         ann.Text,
					Comment:      ann.Comment,
					Color:        ann.Color,
					PageIndex:    ann.PageIndex,
					PageLabel:    ann.PageLabel,
					Rects:        ann.Rects,
					SortIndex:    ann.SortIndex,
				})
				if cErr != nil {
					return importPDFRef{}, mapDomainError(cErr)
				}
				createdIDs = append(createdIDs, rec.ID)
			}
			if len(createdIDs) > 0 {
				removedChunkIDs, err = syncAttachmentAnnotationsTx(ctx, deps.CommonDeps, tx, curAtt.ID, curAtt.PaperID)
				if err != nil {
					return importPDFRef{}, err
				}
			}
			return importPDFRef{
				AttachmentID: curAtt.ID,
				PaperID:      curAtt.PaperID,
				Found:        len(extracted),
				ImportedIDs:  createdIDs,
				Duplicates:   len(extracted) - len(createdIDs),
			}, nil
		},
		func(ctx context.Context, ref importPDFRef, replayed bool) (AnnotationImportPDFOut, error) {
			if !replayed && len(ref.ImportedIDs) > 0 {
				deps.deleteVectors(removedChunkIDs)
				deps.publishPaper(ref.PaperID)
			}
			views := make([]AnnotationView, 0, len(ref.ImportedIDs))
			if len(ref.ImportedIDs) > 0 {
				loadedViews, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]AnnotationView, error) {
					out := make([]AnnotationView, 0, len(ref.ImportedIDs))
					for _, id := range ref.ImportedIDs {
						v, lErr := loadVisibleAnnotationInQuery(ctx, tx, id, caller)
						if lErr == nil {
							out = append(out, v)
						}
					}
					return out, nil
				})
				if err != nil {
					return AnnotationImportPDFOut{}, err
				}
				views = loadedViews
			}
			return AnnotationImportPDFOut{
				AttachmentID: ref.AttachmentID,
				PaperID:      ref.PaperID,
				Found:        ref.Found,
				Imported:     len(ref.ImportedIDs),
				Duplicates:   ref.Duplicates,
				Annotations:  views,
			}, nil
		},
	)
}

func resolveExportDestinationPath(caller op.Caller, rawDest string, allowedDirs []string) (destPath string, exists bool, err error) {
	if err := checkLocalFileReadAllowed(caller); err != nil {
		return "", false, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	trimmed := strings.TrimSpace(rawDest)
	if trimmed == "" {
		return "", false, errs.New(errs.CodeInvalidArgument, "destPath is required").WithCommitState(errs.CommitNotCommitted)
	}
	absDest, err := filepath.Abs(trimmed)
	if err != nil {
		return "", false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid destPath %q: %v", rawDest, err)).WithCommitState(errs.CommitNotCommitted)
	}
	parentDir := filepath.Dir(absDest)
	parentEval, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, errs.New(errs.CodeNotFound, fmt.Sprintf("destination directory %q does not exist", parentDir)).WithCommitState(errs.CommitNotCommitted)
		}
		return "", false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve destination directory %q: %v", parentDir, err)).WithCommitState(errs.CommitNotCommitted)
	}
	parentInfo, err := os.Stat(parentEval)
	if err != nil || !parentInfo.IsDir() {
		return "", false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("destination parent %q is not a directory", parentDir)).WithCommitState(errs.CommitNotCommitted)
	}
	if err := authorizeResolvedImportTarget(caller, parentEval, allowedDirs); err != nil {
		return "", false, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	resolved := filepath.Join(parentEval, filepath.Base(absDest))
	if st, statErr := os.Stat(resolved); statErr == nil {
		if st.IsDir() {
			return "", false, errs.New(errs.CodeInvalidArgument, "destPath must be a file path, not a directory").WithCommitState(errs.CommitNotCommitted)
		}
		if evalFile, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil {
			if err := authorizeResolvedImportTarget(caller, evalFile, allowedDirs); err != nil {
				return "", false, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
			}
			resolved = evalFile
		}
		exists = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat destPath %q: %v", rawDest, statErr)).WithCommitState(errs.CommitNotCommitted)
	}
	return resolved, exists, nil
}

func isSameFileOrResolvedPath(srcPath, dstPath string) bool {
	srcEval, err1 := filepath.EvalSymlinks(srcPath)
	if err1 != nil {
		srcEval = filepath.Clean(srcPath)
	}
	dstEval, err2 := filepath.EvalSymlinks(dstPath)
	if err2 != nil {
		dstEval = filepath.Clean(dstPath)
	}
	if srcEval == dstEval {
		return true
	}
	sInfo, sErr := os.Stat(srcPath)
	dInfo, dErr := os.Stat(dstPath)
	if sErr == nil && dErr == nil && os.SameFile(sInfo, dInfo) {
		return true
	}
	return false
}

func copyFileToTempBackup(srcPath, dir string) (string, error) {
	inFile, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer inFile.Close()
	bakFile, err := os.CreateTemp(dir, ".armari-annot-backup-*.pdf")
	if err != nil {
		return "", err
	}
	bakPath := bakFile.Name()
	if _, err := io.Copy(bakFile, inFile); err != nil {
		_ = bakFile.Close()
		_ = os.Remove(bakPath)
		return "", err
	}
	if err := bakFile.Sync(); err != nil {
		_ = bakFile.Close()
		_ = os.Remove(bakPath)
		return "", err
	}
	if err := bakFile.Close(); err != nil {
		_ = os.Remove(bakPath)
		return "", err
	}
	return bakPath, nil
}

func handleAnnotationExportPDF(ctx context.Context, deps AnnotationDeps, caller op.Caller, in AnnotationExportPDFIn) (AnnotationExportPDFOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return AnnotationExportPDFOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	if _, err := deps.enforceCallerLibraryBinding(ctx, caller, in.LibraryID); err != nil {
		return AnnotationExportPDFOut{}, err
	}
	attID := strings.TrimSpace(in.AttachmentID)
	if attID == "" {
		return AnnotationExportPDFOut{}, errs.New(errs.CodeInvalidArgument, "attachmentId is required").WithCommitState(errs.CommitNotCommitted)
	}

	var reqKey op.ReceiptKey
	var inputHash string
	if !in.DryRun {
		hashIn := in
		hashIn.RequestID = ""
		hashIn.DryRun = false
		cached, ok, k, h, err := lookupExistingReceipt[AnnotationExportPDFOut](ctx, deps.CommonDeps, caller, "annotation.export-pdf", in.RequestID, hashIn)
		if err != nil {
			return AnnotationExportPDFOut{}, err
		}
		if ok {
			if !caller.CanExposePaths() {
				cached.DestPath = ""
			}
			return cached, nil
		}
		reqKey = k
		inputHash = h
	}

	destPath, destExists, err := resolveExportDestinationPath(caller, in.DestPath, deps.AllowedImportDirs)
	if err != nil {
		return AnnotationExportPDFOut{}, err
	}

	// Never write exported PDFs inside the armari data directory or managed library directory.
	if dataDir := deps.dataDir(); dataDir != "" {
		insideData, cErr := pathutil.IsWithinCanonicalDir(destPath, dataDir)
		if cErr != nil {
			return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "verify export destination against data directory", cErr).WithCommitState(errs.CommitNotCommitted)
		}
		if insideData {
			return AnnotationExportPDFOut{}, errs.New(errs.CodeInvalidArgument, "destination path cannot be inside the armari data directory").
				WithDetail("inDataDir", true).
				WithCommitState(errs.CommitNotCommitted)
		}
	}
	inLibraryDir := false
	if libDir := deps.libraryDir(ctx); libDir != "" {
		insideLib, cErr := pathutil.IsWithinCanonicalDir(destPath, libDir)
		if cErr != nil {
			return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "verify export destination against library directory", cErr).WithCommitState(errs.CommitNotCommitted)
		}
		inLibraryDir = insideLib
	}

	type exportSource struct {
		att  model.Attachment
		anns []model.Annotation
	}
	loaded, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (exportSource, error) {
		att, err := loadVisibleAttachmentInTx(ctx, tx, attID, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return exportSource{}, err
		}
		anns, err := library.ListAnnotationsByAttachmentQuery(ctx, tx, att.ID)
		if err != nil {
			return exportSource{}, mapDomainError(err)
		}
		return exportSource{att: att, anns: anns}, nil
	})
	if err != nil {
		return AnnotationExportPDFOut{}, err
	}
	att := loaded.att
	anns := loaded.anns

	srcPath, err := resolveAttachmentPDFPath(deps, ctx, att)
	if err != nil {
		return AnnotationExportPDFOut{}, err
	}

	sameAsSource := isSameFileOrResolvedPath(srcPath, destPath)
	if inLibraryDir || (att.LinkMode == model.LinkManaged && sameAsSource) {
		return AnnotationExportPDFOut{}, errs.New(errs.CodeConflict, "destination path cannot be inside the managed library directory; choose a separate export file path").
			WithDetail("inLibraryDir", true).
			WithDetail("sameAsSource", sameAsSource).
			WithDetail("exists", destExists).
			WithCommitState(errs.CommitNotCommitted)
	}

	plan := struct {
		AttachmentID    string `json:"attachmentId"`
		SHA256          string `json:"sha256"`
		DestPath        string `json:"destPath"`
		AnnotationCount int    `json:"annotationCount"`
		Author          string `json:"author,omitzero"`
	}{
		AttachmentID:    att.ID,
		SHA256:          att.SHA256,
		DestPath:        destPath,
		AnnotationCount: len(anns),
		Author:          strings.TrimSpace(in.Author),
	}

	outPath := ""
	if caller.CanExposePaths() {
		outPath = destPath
	}

	if in.DryRun {
		token, err := computePlanToken("annotation.export-pdf", plan)
		if err != nil {
			return AnnotationExportPDFOut{}, err
		}
		return AnnotationExportPDFOut{
			AttachmentID:           att.ID,
			PaperID:                att.PaperID,
			DestPath:               outPath,
			Filename:               filepath.Base(destPath),
			AnnotationCount:        len(anns),
			WouldOverwriteExisting: destExists,
			WouldOverwriteSource:   sameAsSource,
			DryRun:                 true,
			PlanToken:              token,
		}, nil
	}

	if err := verifyPlanToken("annotation.export-pdf", in.PlanToken, plan); err != nil {
		return AnnotationExportPDFOut{}, err
	}

	if sameAsSource && !in.ConfirmOverwrite {
		return AnnotationExportPDFOut{}, errs.New(errs.CodeConflict, "destination path points to the original PDF; choose a new file or confirm overwrite").
			WithDetail("sameAsSource", true).
			WithDetail("exists", true).
			WithCommitState(errs.CommitNotCommitted)
	}
	if destExists && !in.ConfirmOverwrite {
		return AnnotationExportPDFOut{}, errs.New(errs.CodeConflict, "destination file already exists; choose a new file or confirm overwrite").
			WithDetail("sameAsSource", false).
			WithDetail("exists", true).
			WithCommitState(errs.CommitNotCommitted)
	}

	exportOpts := pdfannot.ExportOptions{Author: strings.TrimSpace(in.Author)}
	if !sameAsSource {
		if err := exportPDFAnnotationsWithDeps(ctx, deps, srcPath, destPath, anns, exportOpts); err != nil {
			if errors.Is(err, pdfannot.ErrSameSourceAndDest) {
				return AnnotationExportPDFOut{}, errs.New(errs.CodeConflict, err.Error()).WithCommitState(errs.CommitNotCommitted)
			}
			if errors.Is(err, pdfannot.ErrInvalidPDF) {
				return AnnotationExportPDFOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
			}
			return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "export annotated PDF", err).WithCommitState(errs.CommitNotCommitted)
		}
		var written int64
		if st, sErr := os.Stat(destPath); sErr == nil {
			written = st.Size()
		}
		out := AnnotationExportPDFOut{
			AttachmentID:      att.ID,
			PaperID:           att.PaperID,
			DestPath:          outPath,
			Filename:          filepath.Base(destPath),
			AnnotationCount:   len(anns),
			BytesWritten:      written,
			OverwroteExisting: destExists,
			OverwroteSource:   false,
		}
		if reqKey.RequestID != "" {
			runner, rErr := deps.txRunner()
			if rErr != nil {
				return AnnotationExportPDFOut{}, errs.FromError(rErr)
			}
			if txErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
				return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, out)
			}); txErr != nil {
				return AnnotationExportPDFOut{}, errs.FromError(txErr)
			}
		}
		return out, nil
	}

	// Explicit user-confirmed overwrite of an external linked source PDF:
	// keep a sibling backup, write to a temp file, atomically swap, update SQLite
	// sha256/size/mtime + receipt in one tx, and restore backup on any DB error.
	runner, rErr := deps.txRunner()
	if rErr != nil {
		return AnnotationExportPDFOut{}, errs.FromError(rErr).WithCommitState(errs.CommitNotCommitted)
	}

	backupPath, bakErr := copyFileToTempBackup(srcPath, filepath.Dir(destPath))
	if bakErr != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "backup source PDF before overwrite", bakErr).WithCommitState(errs.CommitNotCommitted)
	}
	defer func() { _ = os.Remove(backupPath) }()

	tmpFile, tmpErr := os.CreateTemp(filepath.Dir(destPath), ".armari-annot-overwrite-*.pdf")
	if tmpErr != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "create temp export file", tmpErr).WithCommitState(errs.CommitNotCommitted)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := exportPDFAnnotationsWithDeps(ctx, deps, srcPath, tmpPath, anns, exportOpts); err != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "export annotated PDF", err).WithCommitState(errs.CommitNotCommitted)
	}
	newSHA, shaErr := fileSHA256Hex(tmpPath)
	if shaErr != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "hash exported PDF", shaErr).WithCommitState(errs.CommitNotCommitted)
	}
	newInfo, statErr := os.Stat(tmpPath)
	if statErr != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "stat exported PDF", statErr).WithCommitState(errs.CommitNotCommitted)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return AnnotationExportPDFOut{}, errs.Wrap(errs.CodeInternal, "replace source PDF with annotated copy", err).WithCommitState(errs.CommitNotCommitted)
	}

	out := AnnotationExportPDFOut{
		AttachmentID:      att.ID,
		PaperID:           att.PaperID,
		DestPath:          outPath,
		Filename:          filepath.Base(destPath),
		AnnotationCount:   len(anns),
		BytesWritten:      newInfo.Size(),
		OverwroteExisting: true,
		OverwroteSource:   true,
	}

	if txErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
		if _, uErr := tx.ExecContext(ctx, `
			UPDATE attachments SET sha256 = ?, size = ?, mtime = ?, state = ? WHERE id = ?
		`, newSHA, newInfo.Size(), newInfo.ModTime().UnixMilli(), model.StateOK, att.ID); uErr != nil {
			return errs.Wrap(errs.CodeInternal, "update attachment metadata after overwrite", uErr)
		}
		if deps.Queue != nil {
			parsePayload, _ := json.Marshal(struct {
				PaperID      string `json:"paper_id"`
				AttachmentID string `json:"attachment_id"`
				SHA256       string `json:"sha256"`
			}{
				PaperID:      att.PaperID,
				AttachmentID: att.ID,
				SHA256:       newSHA,
			})
			_, _, _ = deps.enqueueTx(ctx, tx, TxEnqueueRequest{
				Kind:      model.JobParseBuiltin,
				PaperID:   att.PaperID,
				Payload:   parsePayload,
				DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobParseBuiltin, att.PaperID, newSHA),
			})
		}
		return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, out)
	}); txErr != nil {
		_ = os.Rename(backupPath, destPath)
		return AnnotationExportPDFOut{}, errs.FromError(txErr).WithCommitState(errs.CommitNotCommitted)
	}

	deps.publishPaper(att.PaperID)
	return out, nil
}
