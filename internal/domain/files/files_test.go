package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/store"
)

func openTestDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, libDir
}

func insertTestPaper(t *testing.T, db *store.DB, id string, seq int64, deletedAt *int64) {
	t.Helper()
	now := time.Now().UTC().UnixMilli()
	_, err := db.Writer().ExecContext(context.Background(),
		`INSERT INTO papers(id, seq, title, added_at, updated_at, deleted_at) VALUES (?, ?, 'Test Paper', ?, ?, ?)`,
		id, seq, now, now, deletedAt,
	)
	if err != nil {
		t.Fatalf("insert test paper: %v", err)
	}
}

func writeSampleFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatalf("write sample file: %v", err)
	}
	return p
}

func intPtr(v int) *int { return &v }

func TestFormatAndSanitizeFilename(t *testing.T) {
	cases := []struct {
		name     string
		meta     NameMeta
		template string
		ext      string
		want     string
	}{
		{
			name: "standard template",
			meta: NameMeta{
				Creators: []model.Creator{{Family: "Bahri", Given: "Dara", Role: "author"}},
				Year:     intPtr(2022),
				Title:    "SCARF: Self-Supervised Contrastive Learning using Random Feature Corruption",
			},
			ext:  ".pdf",
			want: "Bahri2022-SCARF-Self-Supervised-Contrastive-Learning.pdf",
		},
		{
			name: "missing author and year",
			meta: NameMeta{
				Title: "Attention Is All You Need",
			},
			ext:  ".pdf",
			want: "Attention-Is-All-You-Need.pdf",
		},
		{
			name: "missing title uses author and year",
			meta: NameMeta{
				Creators: []model.Creator{{Family: "LeCun", Role: "author"}},
				Year:     intPtr(1998),
			},
			ext:  ".pdf",
			want: "LeCun1998.pdf",
		},
		{
			name: "empty metadata uses fallback",
			meta: NameMeta{
				Fallback: "scanned_doc",
			},
			ext:  ".pdf",
			want: "scanned_doc.pdf",
		},
		{
			name: "illegal cross-platform chars stripped",
			meta: NameMeta{
				Creators: []model.Creator{{Family: "A<B>:C/D\\E|F?G*H\"\x01", Role: "author"}},
				Year:     intPtr(2024),
				Title:    "Foo: Bar? Baz* Qux",
			},
			ext:  ".pdf",
			want: "A-B-C-D-E-F-G-H2024-Foo-Bar-Baz-Qux.pdf",
		},
		{
			name: "windows reserved name CON",
			meta: NameMeta{
				Creators: []model.Creator{{Family: "CON", Role: "author"}},
			},
			ext:  ".pdf",
			want: "CON_.pdf",
		},
		{
			name: "windows reserved name NUL via title",
			meta: NameMeta{
				Title: "NUL",
			},
			ext:  ".pdf",
			want: "NUL_.pdf",
		},
		{
			name: "windows reserved name COM1",
			meta: NameMeta{
				Title: "com1",
			},
			ext:  ".txt",
			want: "com1_.txt",
		},
		{
			name: "windows reserved name LPT9",
			meta: NameMeta{
				Title: "Lpt9",
			},
			ext:  ".pdf",
			want: "Lpt9_.pdf",
		},
		{
			name: "windows reserved name COM superscript",
			meta: NameMeta{
				Title: "COM¹",
			},
			ext:  ".pdf",
			want: "COM¹_.pdf",
		},
		{
			name: "utf8 cjk truncation never splits rune",
			meta: NameMeta{
				Creators: []model.Creator{{Family: "张", Role: "author"}},
				Year:     intPtr(2025),
				Title:    strings.Repeat("深度学习与自然语言处理", 8),
			},
			ext: ".pdf",
		},
		{
			name: "utf8 4-byte emoji/CJK-B truncation never splits rune",
			meta: NameMeta{
				Title: strings.Repeat("𠮷", 40),
			},
			ext: ".pdf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatFilename(tc.meta, tc.template, tc.ext)
			if len(got) > MaxFilenameBytes {
				t.Fatalf("filename %q is %d bytes (> %d)", got, len(got), MaxFilenameBytes)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("filename %q is invalid UTF-8", got)
			}
			if pathutil.IsWindowsReserved(got) {
				t.Fatalf("filename %q is still a Windows reserved name", got)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("FormatFilename() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeFilenameWindowsReservedAndUTF8Boundaries(t *testing.T) {
	reserved := []string{
		"CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³",
	}
	for _, r := range reserved {
		for _, raw := range []string{r + ".pdf", strings.ToLower(r) + ".tar.gz", r + " .pdf", r + "..pdf"} {
			got := SanitizeFilename(raw, MaxFilenameBytes)
			if pathutil.IsWindowsReserved(got) {
				t.Fatalf("SanitizeFilename(%q) = %q is still Windows-reserved", raw, got)
			}
		}
	}

	// Truncation must never produce a Windows reserved name either.
	got := pathutil.BuildBoundedFilename("CONTRIBUTION", "", ".pdf", 7) // budget for stem = 3 -> "CON"
	if pathutil.IsWindowsReserved(got) || len(got) > 7 {
		t.Fatalf("truncated CON got %q (len=%d)", got, len(got))
	}

	// Exact UTF-8 boundary checks with 2-byte, 3-byte, and 4-byte runes.
	for _, unit := range []string{"é", "中", "𠮷"} {
		for maxB := 5; maxB <= 25; maxB++ {
			out := SanitizeFilename(strings.Repeat(unit, 30)+".pdf", maxB)
			if len(out) > maxB {
				t.Fatalf("len(%q) = %d > maxB %d", out, len(out), maxB)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("invalid UTF-8 for unit %q maxB=%d: %q", unit, maxB, out)
			}
		}
	}
}

func TestCollisionSuffixRespectsMaxBytes(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u, _ := uuid.NewV7()
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)

	srcDir := t.TempDir()
	longTitle := strings.Repeat("a", 150)

	for i := 1; i <= 11; i++ {
		src := writeSampleFile(t, srcDir, fmt.Sprintf("f%d.pdf", i), fmt.Appendf(nil, "%%PDF-1.7\nfile %d\n", i))
		role := RoleOther
		if i == 1 {
			role = RoleMain
		}
		att, err := Import(ctx, db, libDir, ImportOptions{
			PaperID:    paperID,
			Role:       role,
			LinkMode:   model.LinkManaged,
			SourcePath: src,
			Meta:       NameMeta{Title: longTitle},
		})
		if err != nil {
			t.Fatalf("Import #%d: %v", i, err)
		}
		base := filepath.Base(att.Path)
		if len(base) > MaxFilenameBytes {
			t.Fatalf("Import #%d filename %q is %d bytes (> %d)", i, base, len(base), MaxFilenameBytes)
		}
		if i == 2 && !strings.HasSuffix(base, "-2.pdf") {
			t.Fatalf("Import #2 = %q, want -2.pdf suffix", base)
		}
		if i == 10 && !strings.HasSuffix(base, "-10.pdf") {
			t.Fatalf("Import #10 = %q, want -10.pdf suffix", base)
		}
	}
}

func TestDetectContentTypeIgnoresExtension(t *testing.T) {
	dir := t.TempDir()
	// HTML disguised as .pdf MUST NOT be detected as application/pdf.
	fakePDF := writeSampleFile(t, dir, "disguised.pdf", []byte("<!DOCTYPE html><html><body>not a pdf</body></html>"))
	ct, err := DetectFileContentType(fakePDF)
	if err != nil {
		t.Fatalf("DetectFileContentType: %v", err)
	}
	if ct == "application/pdf" {
		t.Fatalf("disguised HTML detected as %q", ct)
	}

	// Real PDF bytes with .bin extension MUST be detected as application/pdf.
	realPDF := writeSampleFile(t, dir, "actually.bin", []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n"))
	ct, err = DetectFileContentType(realPDF)
	if err != nil {
		t.Fatalf("DetectFileContentType real PDF: %v", err)
	}
	if ct != "application/pdf" {
		t.Fatalf("real PDF with .bin ext detected as %q, want application/pdf", ct)
	}

	// Empty file must not be detected as PDF.
	empty := writeSampleFile(t, dir, "empty.pdf", nil)
	ct, err = DetectFileContentType(empty)
	if err != nil {
		t.Fatalf("DetectFileContentType empty: %v", err)
	}
	if ct == "application/pdf" {
		t.Fatalf("empty file detected as application/pdf")
	}
}

func TestImportManagedCollisionAndLinked(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u, _ := uuid.NewV7()
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)

	srcDir := t.TempDir()
	pdfBytes := []byte("%PDF-1.7\n%sample content\n")
	sum := sha256.Sum256(pdfBytes)
	wantSHA := hex.EncodeToString(sum[:])

	src1 := writeSampleFile(t, srcDir, "paper.bin", pdfBytes)
	meta := NameMeta{
		Creators: []model.Creator{{Family: "He", Role: "author"}},
		Year:     intPtr(2016),
		Title:    "Deep Residual Learning",
	}

	// 1. Disguised HTML rejected for main attachment.
	htmlFake := writeSampleFile(t, srcDir, "fake.pdf", []byte("<html>hi</html>"))
	if _, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: htmlFake,
		Meta:       meta,
	}); !errors.Is(err, ErrNotPDF) {
		t.Fatalf("expected ErrNotPDF for fake pdf main attachment, got %v", err)
	}

	// 2. Real PDF with .bin extension accepted and stored as .pdf under papers/<shard>/<paper_id>/.
	att1, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: src1,
		Meta:       meta,
	})
	if err != nil {
		t.Fatalf("Import main managed: %v", err)
	}
	wantPrefix := "papers/" + PaperShard(paperID) + "/" + paperID + "/He2016-Deep-Residual-Learning.pdf"
	if att1.Path != wantPrefix {
		t.Fatalf("att1.Path = %q, want %q", att1.Path, wantPrefix)
	}
	if att1.SHA256 != wantSHA || att1.ContentType != "application/pdf" || att1.Size != int64(len(pdfBytes)) {
		t.Fatalf("unexpected att1 metadata: %+v", att1)
	}

	// 3. Second attachment (supplement) with same name gets -2 suffix.
	suppSrc := writeSampleFile(t, srcDir, "supp.pdf", []byte("%PDF-1.7\nsupplement\n"))
	att2, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleSupplement,
		LinkMode:   model.LinkManaged,
		SourcePath: suppSrc,
		Meta:       meta,
	})
	if err != nil {
		t.Fatalf("Import supplement managed: %v", err)
	}
	wantSupp := "papers/" + PaperShard(paperID) + "/" + paperID + "/He2016-Deep-Residual-Learning-2.pdf"
	if att2.Path != wantSupp {
		t.Fatalf("att2.Path = %q, want %q", att2.Path, wantSupp)
	}

	// 4. Linked attachment stores absolute path without copying.
	linkedSrc := writeSampleFile(t, srcDir, "extra.txt", []byte("notes"))
	att3, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleOther,
		LinkMode:   model.LinkLinked,
		SourcePath: linkedSrc,
	})
	if err != nil {
		t.Fatalf("Import linked: %v", err)
	}
	if att3.Path != linkedSrc || att3.LinkMode != model.LinkLinked {
		t.Fatalf("linked att3 = %+v, want path %q", att3, linkedSrc)
	}

	// Verify MainFileRef returns main attachment and nil when absent.
	list, err := ListByPaper(ctx, db, paperID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListByPaper = (%d items, %v), want 3", len(list), err)
	}
	mainRef, err := MainFileRef(list, libDir)
	if err != nil || mainRef == nil || mainRef.AttachmentID != att1.ID {
		t.Fatalf("MainFileRef = (%+v, %v), want %s", mainRef, err, att1.ID)
	}
	noMainRef, err := MainFileRef(list[1:], libDir)
	if err != nil || noMainRef != nil {
		t.Fatalf("MainFileRef without main = (%+v, %v), want (nil, nil)", noMainRef, err)
	}

	// Verify FindBySHA256 respects deleted_at filter.
	found, err := FindBySHA256(ctx, db, wantSHA, false)
	if err != nil || len(found) != 1 || found[0].ID != att1.ID {
		t.Fatalf("FindBySHA256 = (%+v, %v), want [%s]", found, err, att1.ID)
	}
	deletedPaper := "0193a7c2-0000-7000-8000-000000000099"
	delAt := time.Now().UTC().UnixMilli()
	insertTestPaper(t, db, deletedPaper, 2, &delAt)
	if _, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    deletedPaper,
		Role:       RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: src1,
		Meta:       meta,
	}); err != nil {
		t.Fatalf("Import for trashed paper: %v", err)
	}
	activeOnly, err := FindBySHA256(ctx, db, wantSHA, false)
	if err != nil || len(activeOnly) != 1 {
		t.Fatalf("FindBySHA256 includeDeleted=false got %d, want 1", len(activeOnly))
	}
	withDeleted, err := FindBySHA256(ctx, db, wantSHA, true)
	if err != nil || len(withDeleted) != 2 {
		t.Fatalf("FindBySHA256 includeDeleted=true got %d, want 2", len(withDeleted))
	}

	// Verify UpdatePDFMeta and DeleteAttachment.
	hasText := true
	if err := UpdatePDFMeta(ctx, db, att1.ID, intPtr(12), &hasText); err != nil {
		t.Fatalf("UpdatePDFMeta: %v", err)
	}
	gotAtt1, err := GetAttachment(ctx, db, att1.ID)
	if err != nil || gotAtt1.PageCount == nil || *gotAtt1.PageCount != 12 || gotAtt1.HasTextLayer == nil || !*gotAtt1.HasTextLayer {
		t.Fatalf("GetAttachment after UpdatePDFMeta = (%+v, %v)", gotAtt1, err)
	}
	if err := DeleteAttachment(ctx, db, att3.ID); err != nil {
		t.Fatalf("DeleteAttachment: %v", err)
	}
	if _, err := GetAttachment(ctx, db, att3.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAttachment after delete = %v, want ErrNotFound", err)
	}
}

func TestStateCheckBatchAndFileRefStates(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u1, _ := uuid.NewV7()
	p1 := u1.String()
	insertTestPaper(t, db, p1, 1, nil)
	u2, _ := uuid.NewV7()
	p2 := u2.String()
	insertTestPaper(t, db, p2, 2, nil)
	u3, _ := uuid.NewV7()
	p3 := u3.String()
	insertTestPaper(t, db, p3, 3, nil)
	u4, _ := uuid.NewV7()
	p4 := u4.String()
	insertTestPaper(t, db, p4, 4, nil)

	srcDir := t.TempDir()
	attOK, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    p1,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "ok.pdf", []byte("%PDF-1.7\nok\n")),
		Meta:       NameMeta{Title: "OK Paper"},
	})
	if err != nil {
		t.Fatalf("Import ok: %v", err)
	}
	attTouch, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    p2,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "touch.pdf", []byte("%PDF-1.7\ntouch\n")),
		Meta:       NameMeta{Title: "Touch Paper"},
	})
	if err != nil {
		t.Fatalf("Import touch: %v", err)
	}
	attChanged, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    p3,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "changed.pdf", []byte("%PDF-1.7\nold\n")),
		Meta:       NameMeta{Title: "Changed Paper"},
	})
	if err != nil {
		t.Fatalf("Import changed: %v", err)
	}
	attMissing, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    p4,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "missing.pdf", []byte("%PDF-1.7\nmissing\n")),
		Meta:       NameMeta{Title: "Missing Paper"},
	})
	if err != nil {
		t.Fatalf("Import missing: %v", err)
	}

	// Touch mtime on attTouch without changing bytes -> must rehash and remain ok, updating mtime.
	touchAbs, _ := ResolvePath(*attTouch, libDir)
	newTime := time.UnixMilli(attTouch.MTime + 5000)
	if err := os.Chtimes(touchAbs, newTime, newTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	// Modify bytes on attChanged -> must rehash and become changed.
	changedAbs, _ := ResolvePath(*attChanged, libDir)
	if err := os.WriteFile(changedAbs, []byte("%PDF-1.7\nnew modified bytes\n"), 0o644); err != nil {
		t.Fatalf("overwrite changed: %v", err)
	}

	// Remove file on attMissing -> must become missing without rehashing.
	missingAbs, _ := ResolvePath(*attMissing, libDir)
	if err := os.Remove(missingAbs); err != nil {
		t.Fatalf("remove missing: %v", err)
	}

	// Add a remote attachment record directly.
	remoteID := "0193a7c2-0000-7000-8000-000000000555"
	u5, _ := uuid.NewV7()
	p5 := u5.String()
	insertTestPaper(t, db, p5, 5, nil)
	remoteRel := "papers/" + PaperShard(p5) + "/" + p5 + "/Remote2025-Paper.pdf"
	if err := CreateAttachment(ctx, db, model.Attachment{
		ID:          remoteID,
		PaperID:     p5,
		Role:        RoleMain,
		LinkMode:    model.LinkManaged,
		Path:        remoteRel,
		ContentType: "application/pdf",
		SHA256:      strings.Repeat("a", 64),
		Size:        1234,
		MTime:       1000,
		State:       model.StateRemote,
		AddedAt:     time.Now().UTC().UnixMilli(),
	}); err != nil {
		t.Fatalf("CreateAttachment remote: %v", err)
	}

	results, err := CheckAllStates(ctx, db, libDir)
	if err != nil {
		t.Fatalf("CheckAllStates: %v", err)
	}
	if len(results) != 5 {
		t.Fatalf("CheckAllStates len = %d, want 5", len(results))
	}
	byID := make(map[string]CheckResult, len(results))
	for _, r := range results {
		if r.Error != nil {
			t.Fatalf("unexpected error for %s: %v", r.AttachmentID, r.Error)
		}
		byID[r.AttachmentID] = r
	}

	if r := byID[attOK.ID]; r.NewState != model.StateOK || r.Rehashed {
		t.Fatalf("attOK result = %+v, want ok & !rehashed", r)
	}
	if r := byID[attTouch.ID]; r.NewState != model.StateOK || !r.Rehashed {
		t.Fatalf("attTouch result = %+v, want ok & rehashed", r)
	}
	if r := byID[attChanged.ID]; r.NewState != model.StateChanged || !r.Rehashed {
		t.Fatalf("attChanged result = %+v, want changed & rehashed", r)
	}
	if r := byID[attMissing.ID]; r.NewState != model.StateMissing || r.Rehashed {
		t.Fatalf("attMissing result = %+v, want missing & !rehashed", r)
	}
	if r := byID[remoteID]; r.NewState != model.StateRemote || r.Rehashed {
		t.Fatalf("remote result = %+v, want remote & !rehashed", r)
	}

	// Second CheckAllStates run: attTouch should now skip rehashing because its mtime was updated.
	results2, err := CheckAllStates(ctx, db, libDir)
	if err != nil {
		t.Fatalf("second CheckAllStates: %v", err)
	}
	for _, r := range results2 {
		if r.AttachmentID == attTouch.ID && r.Rehashed {
			t.Fatalf("attTouch should hit size/mtime fast path on second check: %+v", r)
		}
	}

	// Verify FileRef preserves path & sha256 across all 4 states.
	for _, id := range []string{attOK.ID, attChanged.ID, attMissing.ID, remoteID} {
		got, err := GetAttachment(ctx, db, id)
		if err != nil {
			t.Fatalf("GetAttachment %s: %v", id, err)
		}
		ref, err := BuildFileRef(*got, libDir)
		if err != nil {
			t.Fatalf("BuildFileRef %s: %v", id, err)
		}
		if ref.Path == "" || !filepath.IsAbs(ref.Path) || ref.SHA256 != got.SHA256 || ref.State != got.State {
			t.Fatalf("invalid FileRef for %s (%s): %+v", id, got.State, ref)
		}
	}

	// Relink missing attachment.
	replacement := writeSampleFile(t, srcDir, "replacement.pdf", []byte("%PDF-1.7\nrestored\n"))
	relinked, err := RelinkAttachment(ctx, db, libDir, attMissing.ID, replacement)
	if err != nil {
		t.Fatalf("RelinkAttachment: %v", err)
	}
	if relinked.State != model.StateOK || relinked.SHA256 == attMissing.SHA256 {
		t.Fatalf("unexpected relinked attachment: %+v", relinked)
	}
}

func TestRenameConvertAndSafePurge(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u, _ := uuid.NewV7()
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)

	srcDir := t.TempDir()
	linkedFile := writeSampleFile(t, srcDir, "ext.pdf", []byte("%PDF-1.7\nlinked pdf\n"))
	att, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleMain,
		LinkMode:   model.LinkLinked,
		SourcePath: linkedFile,
	})
	if err != nil {
		t.Fatalf("Import linked: %v", err)
	}

	// Also attach a linked supplement to verify PurgePaperAttachments never deletes linked files.
	linkedSupp := writeSampleFile(t, srcDir, "ext_supp.txt", []byte("external supplement"))
	if _, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    paperID,
		Role:       RoleSupplement,
		LinkMode:   model.LinkLinked,
		SourcePath: linkedSupp,
	}); err != nil {
		t.Fatalf("Import linked supplement: %v", err)
	}

	// Rename fails for linked attachment.
	if _, err := RenameByTemplate(ctx, db, libDir, att.ID, NameMeta{Title: "New Name"}, ""); !errors.Is(err, ErrNotManaged) {
		t.Fatalf("RenameByTemplate on linked = %v, want ErrNotManaged", err)
	}

	// Convert linked -> managed.
	att, err = ConvertToManaged(ctx, db, libDir, att.ID, NameMeta{
		Creators: []model.Creator{{Family: "Vaswani", Role: "author"}},
		Year:     intPtr(2017),
		Title:    "Attention Is All You Need",
	}, "")
	if err != nil {
		t.Fatalf("ConvertToManaged: %v", err)
	}
	if att.LinkMode != model.LinkManaged {
		t.Fatalf("expected managed after convert, got %q", att.LinkMode)
	}
	if _, err := os.Stat(linkedFile); err != nil {
		t.Fatalf("linked source should not be deleted on convert: %v", err)
	}

	// Explicit rename by template.
	oldAbs, _ := ResolvePath(*att, libDir)
	att, err = RenameByTemplate(ctx, db, libDir, att.ID, NameMeta{
		Creators: []model.Creator{{Family: "Dosovitskiy", Role: "author"}},
		Year:     intPtr(2020),
		Title:    "An Image is Worth 16x16 Words",
	}, "")
	if err != nil {
		t.Fatalf("RenameByTemplate: %v", err)
	}
	newAbs, _ := ResolvePath(*att, libDir)
	if oldAbs == newAbs {
		t.Fatalf("expected path change after rename")
	}
	if _, err := os.Stat(oldAbs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old file should no longer exist after rename, got %v", err)
	}
	if _, err := os.Stat(newAbs); err != nil {
		t.Fatalf("new file should exist after rename: %v", err)
	}

	// DeleteManagedFile refuses traversal, absolute, empty, and directory paths.
	for _, bad := range []string{"", "../outside.pdf", "papers/../../outside.pdf", "/tmp/abs.pdf", "papers/" + PaperShard(paperID) + "/" + paperID} {
		if err := DeleteManagedFile(libDir, bad); err == nil {
			t.Fatalf("DeleteManagedFile(%q) unexpectedly succeeded", bad)
		}
	}

	// Symlink escape inside libDir must be refused without deleting outside target.
	if runtime.GOOS != "windows" {
		outsideDir := t.TempDir()
		victim := writeSampleFile(t, outsideDir, "victim.pdf", []byte("%PDF-1.7\nkeep me\n"))
		symlinkDir := filepath.Join(libDir, "papers", "escape-dir")
		if err := os.MkdirAll(filepath.Dir(symlinkDir), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(outsideDir, symlinkDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := DeleteManagedFile(libDir, "papers/escape-dir/victim.pdf"); err == nil {
			t.Fatalf("DeleteManagedFile through escaping symlink unexpectedly succeeded")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("outside victim file should still exist: %v", err)
		}
	}

	// PurgePaperAttachments deletes managed file on disk and all DB rows, preserving linked files.
	if err := PurgePaperAttachments(ctx, db, libDir, paperID); err != nil {
		t.Fatalf("PurgePaperAttachments: %v", err)
	}
	if _, err := os.Stat(newAbs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed file should be removed after purge, got %v", err)
	}
	if _, err := os.Stat(linkedSupp); err != nil {
		t.Fatalf("linked supplement on disk must NOT be deleted on purge: %v", err)
	}
	remaining, err := ListByPaper(ctx, db, paperID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 remaining attachments, got (%v, %v)", remaining, err)
	}
}

func TestConcurrentImportsIntoSamePaper(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)

	u, _ := uuid.NewV7()
	paperID := u.String()
	insertTestPaper(t, db, paperID, 1, nil)

	srcDir := t.TempDir()
	const n = 8
	srcFiles := make([]string, n)
	for i := 0; i < n; i++ {
		srcFiles[i] = writeSampleFile(t, srcDir, fmt.Sprintf("c%d.pdf", i), fmt.Appendf(nil, "%%PDF-1.7\nconcurrent %d\n", i))
	}

	var wg sync.WaitGroup
	errs := make(chan error, n)
	paths := make(chan string, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			att, err := Import(ctx, db, libDir, ImportOptions{
				PaperID:    paperID,
				Role:       RoleOther,
				LinkMode:   model.LinkManaged,
				SourcePath: srcFiles[idx],
				Meta: NameMeta{
					Creators: []model.Creator{{Family: "Concurrent", Role: "author"}},
					Year:     intPtr(2026),
					Title:    "Parallel Import Test",
				},
			})
			if err != nil {
				errs <- err
				return
			}
			paths <- att.Path
		}(i)
	}
	wg.Wait()
	close(errs)
	close(paths)

	for err := range errs {
		t.Fatalf("concurrent import failed: %v", err)
	}

	seen := make(map[string]bool, n)
	for p := range paths {
		if seen[p] {
			t.Fatalf("duplicate allocated path %q", p)
		}
		seen[p] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d paths, want %d", len(seen), n)
	}

	// Ensure no leftover temp files remain in paper directory.
	dirRel, _ := PaperDirRel(paperID)
	entries, err := os.ReadDir(filepath.Join(libDir, filepath.FromSlash(dirRel)))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".armari-tmp-") {
			t.Fatalf("leftover temp file %q", e.Name())
		}
	}
}

func TestFlushPendingDeletesPreservesCaseVariantReferencedFile(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	paperID := "0193a7c2-0000-7000-8000-000000000f01"
	relLower := "papers/01/" + paperID + "/paper.pdf"
	relUpper := "papers/01/" + paperID + "/Paper.pdf"
	absLower := filepath.Join(libDir, filepath.FromSlash(relLower))
	absUpper := filepath.Join(libDir, filepath.FromSlash(relUpper))
	if err := os.MkdirAll(filepath.Dir(absLower), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("%PDF-1.4\n% case-variant test\n")
	if err := os.WriteFile(absLower, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, title, added_at, updated_at)
			VALUES (?, 1, 'Case Test', 1000, 1000)
		`, paperID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-case', ?, 'main', 'managed', ?, 'application/pdf', '', ?, 1000, 'ok', 1000)
		`, paperID, relLower, len(content)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO pending_file_deletes(rel_path, created_at) VALUES (?, 1000)`, relUpper)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := FlushPendingDeletesLocked(ctx, db, libDir); err != nil {
		t.Fatalf("FlushPendingDeletesLocked: %v", err)
	}

	// On a case-insensitive filesystem (such as APFS), relUpper aliases absLower;
	// flushing the stale pending delete must not remove the live attachment file.
	if _, err := os.Stat(absLower); err != nil {
		t.Fatalf("live managed file %q was removed by case-variant pending delete: %v", absLower, err)
	}
	if sameFileOnDisk(absLower, absUpper) {
		var pending int
		if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_file_deletes`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending != 0 {
			t.Fatalf("expected pending_file_deletes to be cleared, got %d", pending)
		}
	}
}
