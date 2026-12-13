package pdfannot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

// ExportCopy is a convenience wrapper that opens a temporary Engine, writes
// annotations onto a new PDF copy at dstPath without modifying srcPath, and
// closes the Engine.
func ExportCopy(ctx context.Context, srcPath, dstPath string, annotations []model.Annotation, opts ExportOptions) error {
	eng, err := NewEngine(ctx)
	if err != nil {
		return err
	}
	defer eng.Close()
	return eng.ExportCopy(ctx, srcPath, dstPath, annotations, opts)
}

// ReadPageBoxes reads normalized MediaBox, CropBox, Rotate, rotated display
// dimensions, and PageLabel for every page in pdfPath.

// ExportCopy writes a new PDF copy to dstPath containing all existing content
// of srcPath plus the provided armari annotations. srcPath is opened read-only
// and is never modified; writing uses a sibling temporary file and atomic rename.
func (e *Engine) ExportCopy(ctx context.Context, srcPath, dstPath string, annotations []model.Annotation, opts ExportOptions) error {
	if strings.TrimSpace(srcPath) == "" || strings.TrimSpace(dstPath) == "" {
		return errors.New("pdfannot: source and destination paths are required")
	}
	if err := ensureDistinctPaths(srcPath, dstPath); err != nil {
		return err
	}
	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("pdfannot: create output directory: %w", err)
	}

	tmp, err := os.CreateTemp(dstDir, ".armari-pdfannot-*.tmp")
	if err != nil {
		return fmt.Errorf("pdfannot: create temp output file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := e.ExportCopyToWriter(ctx, srcPath, tmp, annotations, opts); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("pdfannot: sync temp output file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("pdfannot: close temp output file: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("pdfannot: publish exported PDF copy: %w", err)
	}
	cleanupTmp = false
	return nil
}

// ExportCopyToWriter streams a new PDF copy of srcPath with annotations appended
// directly into w. srcPath is opened read-only and never modified.
func (e *Engine) ExportCopyToWriter(ctx context.Context, srcPath string, w io.Writer, annotations []model.Annotation, opts ExportOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return errors.New("pdfannot: destination writer is nil")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	doc, cleanup, err := e.openDocLocked(ctx, srcPath)
	if err != nil {
		return err
	}
	defer cleanup()
	return e.exportDocToWriterLocked(ctx, doc, w, annotations, opts)
}

// ExportCopyFromReaderToWriter streams a new PDF copy of an already-opened,
// verified ReaderAt (such as an os.OpenRoot-confined file) with annotations
// appended directly into w without reopening any filesystem path.
func (e *Engine) ExportCopyFromReaderToWriter(ctx context.Context, r io.ReaderAt, size int64, w io.Writer, annotations []model.Annotation, opts ExportOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return errors.New("pdfannot: destination writer is nil")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	doc, cleanup, err := e.openDocReaderLocked(ctx, r, size, nil, "<reader>")
	if err != nil {
		return err
	}
	defer cleanup()
	return e.exportDocToWriterLocked(ctx, doc, w, annotations, opts)
}

func (e *Engine) exportDocToWriterLocked(ctx context.Context, doc uint32, w io.Writer, annotations []model.Annotation, opts ExportOptions) error {

	pageCount, err := e.pageCountLocked(ctx, doc)
	if err != nil {
		return err
	}

	byPage := make(map[int][]model.Annotation)
	for _, a := range annotations {
		if a.PageIndex < 0 || a.PageIndex >= pageCount {
			return fmt.Errorf("pdfannot: annotation page index %d out of range [0, %d)", a.PageIndex, pageCount)
		}
		byPage[a.PageIndex] = append(byPage[a.PageIndex], a)
	}

	pageIndices := make([]int, 0, len(byPage))
	for p := range byPage {
		pageIndices = append(pageIndices, p)
	}
	sort.Ints(pageIndices)

	author := strings.TrimSpace(opts.Author)
	if author == "" {
		author = "armari"
	}

	for _, pageIdx := range pageIndices {
		if err := ctx.Err(); err != nil {
			return err
		}
		pb, err := e.readPageBoxLocked(ctx, doc, pageIdx)
		if err != nil {
			return err
		}
		pagePtr, err := e.loadPageLocked(ctx, doc, pageIdx)
		if err != nil {
			return err
		}
		addErr := e.addPageAnnotsLocked(ctx, pagePtr, pb, byPage[pageIdx], author)
		if e.isAliveLocked() {
			_, _ = e.fnClosePage.Call(context.Background(), uint64(pagePtr))
		}
		if addErr != nil {
			return fmt.Errorf("pdfannot: export page %d: %w", pageIdx+1, addErr)
		}
	}

	return e.saveDocCopyLocked(ctx, doc, w)
}

func (e *Engine) setAnnotStringLocked(ctx context.Context, annotPtr uint32, key, value string) error {
	keyPtr, err := e.allocCString(ctx, key)
	if err != nil {
		return err
	}
	defer e.free(keyPtr)

	valPtr, err := e.allocUTF16LE(ctx, value)
	if err != nil {
		return err
	}
	defer e.free(valPtr)

	res, err := e.fnAnnotSetStringValue.Call(ctx, uint64(annotPtr), uint64(keyPtr), uint64(valPtr))
	if err != nil {
		return err
	}
	if len(res) == 0 || res[0] == 0 {
		return fmt.Errorf("FPDFAnnot_SetStringValue(%s) returned false", key)
	}
	return nil
}

func (e *Engine) addPageAnnotsLocked(
	ctx context.Context,
	pagePtr uint32,
	pb PageBox,
	annots []model.Annotation,
	author string,
) error {
	scratchPtr, err := e.alloc(ctx, 48)
	if err != nil {
		return err
	}
	defer e.free(scratchPtr)
	rectBufPtr := scratchPtr
	quadBufPtr := scratchPtr + 16
	mem := e.mod.Memory()

	for _, a := range annots {
		subtype, alpha := mapArmariTypeToPDF(a.Type)
		rects := a.Rects
		if len(rects) == 0 {
			// Downgrade zero-rect markups (highlight/underline) to sticky notes so we
			// never highlight arbitrary glyphs at the fallback corner.
			if subtype == fpdfAnnotHighlight || subtype == fpdfAnnotUnderline {
				subtype = fpdfAnnotText
				alpha = 255
			}
			rects = []model.Rect{{24, 24, 48, 48}}
		}

		res, err := e.fnPageCreateAnnot.Call(ctx, uint64(pagePtr), uint64(subtype))
		if err != nil || len(res) == 0 || res[0] == 0 {
			return fmt.Errorf("create annotation subtype %d: %w", subtype, err)
		}
		annotPtr := uint32(res[0])

		addSingleErr := func() error {
			minL, minB := math.Inf(1), math.Inf(1)
			maxR, maxT := math.Inf(-1), math.Inf(-1)

			isMarkup := subtype == fpdfAnnotHighlight || subtype == fpdfAnnotUnderline
			for _, r := range rects {
				pdfBox, cerr := ToPDFRect(r, pb.CropBox, pb.Rotate)
				if cerr != nil {
					return cerr
				}
				minL = math.Min(minL, pdfBox[0])
				minB = math.Min(minB, pdfBox[1])
				maxR = math.Max(maxR, pdfBox[2])
				maxT = math.Max(maxT, pdfBox[3])

				if isMarkup {
					quad, qerr := RectToQuadPoints(r, pb.CropBox, pb.Rotate)
					if qerr != nil {
						return qerr
					}
					var qBytes [32]byte
					for k := 0; k < 8; k++ {
						binary.LittleEndian.PutUint32(qBytes[k*4:k*4+4], math.Float32bits(float32(quad[k])))
					}
					mem.Write(quadBufPtr, qBytes[:])
					qRes, aerr := e.fnAnnotAppendAttachPts.Call(ctx, uint64(annotPtr), uint64(quadBufPtr))
					if aerr != nil || len(qRes) == 0 || qRes[0] == 0 {
						return fmt.Errorf("append QuadPoints failed: %w", aerr)
					}
				}
			}

			// FS_RECTF layout: left (+0), top (+4), right (+8), bottom (+12).
			var rBytes [16]byte
			binary.LittleEndian.PutUint32(rBytes[0:4], math.Float32bits(float32(minL)))
			binary.LittleEndian.PutUint32(rBytes[4:8], math.Float32bits(float32(maxT)))
			binary.LittleEndian.PutUint32(rBytes[8:12], math.Float32bits(float32(maxR)))
			binary.LittleEndian.PutUint32(rBytes[12:16], math.Float32bits(float32(minB)))
			mem.Write(rectBufPtr, rBytes[:])
			if rRes, serr := e.fnAnnotSetRect.Call(ctx, uint64(annotPtr), uint64(rectBufPtr)); serr != nil || len(rRes) == 0 || rRes[0] == 0 {
				return fmt.Errorf("set annotation Rect failed: %w", serr)
			}

			rgb := ColorToRGB(a.Color)
			if cRes, cerr := e.fnAnnotSetColor.Call(
				ctx,
				uint64(annotPtr),
				fpdfAnnotColorTypeColor,
				uint64(rgb.R),
				uint64(rgb.G),
				uint64(rgb.B),
				uint64(alpha),
			); cerr != nil || len(cRes) == 0 || cRes[0] == 0 {
				return fmt.Errorf("set annotation color failed: %w", cerr)
			}

			if e.fnAnnotSetFlags != nil {
				_, _ = e.fnAnnotSetFlags.Call(ctx, uint64(annotPtr), fpdfAnnotFlagPrint)
			}
			if subtype == fpdfAnnotSquare && e.fnAnnotSetBorder != nil {
				_, _ = e.fnAnnotSetBorder.Call(
					ctx,
					uint64(annotPtr),
					uint64(math.Float32bits(0)),
					uint64(math.Float32bits(0)),
					uint64(math.Float32bits(1.5)),
				)
			}

			contents := strings.TrimSpace(a.Comment)
			if contents == "" && subtype == fpdfAnnotText {
				contents = strings.TrimSpace(a.Text)
			}
			if contents != "" {
				if err := e.setAnnotStringLocked(ctx, annotPtr, "Contents", contents); err != nil {
					return err
				}
			}
			if author != "" {
				_ = e.setAnnotStringLocked(ctx, annotPtr, "T", author)
			}
			if a.ID != "" {
				_ = e.setAnnotStringLocked(ctx, annotPtr, "NM", a.ID)
			}
			if a.CreatedAt > 0 {
				_ = e.setAnnotStringLocked(ctx, annotPtr, "CreationDate", formatPDFDate(a.CreatedAt))
			}
			if a.UpdatedAt > 0 {
				_ = e.setAnnotStringLocked(ctx, annotPtr, "M", formatPDFDate(a.UpdatedAt))
			}
			return nil
		}()

		if e.isAliveLocked() {
			_, _ = e.fnPageCloseAnnot.Call(context.Background(), uint64(annotPtr))
		}
		if addSingleErr != nil {
			return addSingleErr
		}
	}
	return nil
}

func (e *Engine) saveDocCopyLocked(ctx context.Context, docPtr uint32, w io.Writer) error {
	writerID, cw := e.registerWriter(w)
	defer e.unregisterWriter(writerID)

	// FPDF_FILEWRITE layout (wasm32): version (int32 +0), WriteBlock fnptr (uint32 +4), custom writerID (uint32 +8).
	fwPtr, err := e.alloc(ctx, 12)
	if err != nil {
		return err
	}
	defer e.free(fwPtr)

	mem := e.mod.Memory()
	mem.WriteUint32Le(fwPtr+0, 1)
	mem.WriteUint32Le(fwPtr+4, e.writeBlockFnPtr)
	mem.WriteUint32Le(fwPtr+8, writerID)

	res, err := e.fnSaveAsCopy.Call(ctx, uint64(docPtr), uint64(fwPtr), fpdfSaveNoIncremental)
	if err != nil {
		return fmt.Errorf("pdfannot: FPDF_SaveAsCopy: %w", err)
	}
	if cw.err != nil {
		return fmt.Errorf("pdfannot: write exported PDF: %w", cw.err)
	}
	if len(res) == 0 || res[0] == 0 {
		return errors.New("pdfannot: FPDF_SaveAsCopy returned false")
	}
	return nil
}

func mapArmariTypeToPDF(armariType string) (subtype int, alpha uint32) {
	switch strings.ToLower(strings.TrimSpace(armariType)) {
	case "underline":
		return fpdfAnnotUnderline, 255
	case "note":
		return fpdfAnnotText, 255
	case "image":
		return fpdfAnnotSquare, 255
	default:
		return fpdfAnnotHighlight, 128
	}
}

func ensureDistinctPaths(srcPath, dstPath string) error {
	srcAbs, err := filepath.Abs(srcPath)
	if err != nil {
		return fmt.Errorf("pdfannot: resolve source path: %w", err)
	}
	dstAbs, err := filepath.Abs(dstPath)
	if err != nil {
		return fmt.Errorf("pdfannot: resolve destination path: %w", err)
	}
	if srcAbs == dstAbs {
		return ErrSameSourceAndDest
	}
	if srcReal, err := filepath.EvalSymlinks(srcAbs); err == nil {
		if dstReal, err := filepath.EvalSymlinks(dstAbs); err == nil && srcReal == dstReal {
			return ErrSameSourceAndDest
		}
	}
	srcInfo, err1 := os.Stat(srcAbs)
	dstInfo, err2 := os.Stat(dstAbs)
	if err1 == nil && err2 == nil && os.SameFile(srcInfo, dstInfo) {
		return ErrSameSourceAndDest
	}
	return nil
}

// formatPDFDate formats Unix milliseconds as a PDF date string (D:YYYYMMDDHHmmSSZ).
func formatPDFDate(ms int64) string {
	t := time.UnixMilli(ms).UTC()
	return t.Format("D:20060102150405Z")
}

// parsePDFDate parses a PDF date string (ISO 32000-1 §7.9.4, e.g. D:20240315102030+08'00')
// into Unix milliseconds. Returns 0 if empty or unparseable.
