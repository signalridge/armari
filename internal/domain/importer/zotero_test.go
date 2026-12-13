package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestImportZotero7SQLiteFullFidelity(t *testing.T) {
	dataDir := t.TempDir()
	linkedBase := t.TempDir()

	// Create a real 2-page PDF inside Zotero storage/<key>/ with page 0 at 0°
	// and page 1 rotated 90° with CropBox [50 60 550 760].
	attStorageDir := filepath.Join(dataDir, "storage", "ATTKEY01")
	if err := os.MkdirAll(attStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	storedPDFPath := filepath.Join(attStorageDir, "attention.pdf")
	if err := os.WriteFile(storedPDFPath, buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write stored pdf: %v", err)
	}

	linkedPDFPath := filepath.Join(linkedBase, "zh-paper.pdf")
	if err := os.WriteFile(linkedPDFPath, buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write linked pdf: %v", err)
	}

	sqlitePath := filepath.Join(dataDir, "zotero.sqlite")
	createFullZotero7FixtureDB(t, sqlitePath)

	// Record source SHA-256 and lock file read-only to guarantee zero mutation.
	beforeHash := fileSHA256(t, sqlitePath)
	if err := os.Chmod(sqlitePath, 0o444); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sqlitePath, 0o600) })

	ctx := context.Background()
	res, err := ImportZoteroSQLite(ctx, sqlitePath, ZoteroImportOptions{
		DataDir:                 dataDir,
		LinkedAttachmentBaseDir: linkedBase,
	})
	if err != nil {
		t.Fatalf("ImportZoteroSQLite: %v", err)
	}

	// Verify original zotero.sqlite bytes were completely untouched.
	afterHash := fileSHA256(t, sqlitePath)
	if beforeHash != afterHash {
		t.Fatalf("zotero.sqlite was modified! before=%s after=%s", beforeHash, afterHash)
	}

	if res.Source != "zotero-sqlite" {
		t.Fatalf("Source = %q, want zotero-sqlite", res.Source)
	}

	// 1. Nested collections (3 active; 1 deleted must be excluded), topologically ordered.
	if len(res.Collections) != 3 {
		t.Fatalf("Collections len = %d, want 3: %+v", len(res.Collections), res.Collections)
	}
	wantColPaths := []string{"AI", "AI/NLP", "AI/NLP/Attention"}
	for i, wantPath := range wantColPaths {
		if res.Collections[i].Path != wantPath {
			t.Errorf("Collection[%d].Path = %q, want %q", i, res.Collections[i].Path, wantPath)
		}
	}
	if res.Collections[2].ParentKey != res.Collections[1].Key || res.Collections[1].ParentKey != res.Collections[0].Key {
		t.Errorf("collection parent links broken: %+v", res.Collections)
	}

	// 2. Papers: 2 user papers (1 English + 1 Chinese); deleted item and group item excluded.
	if len(res.Items) != 2 {
		t.Fatalf("Items len = %d, want 2: %+v", len(res.Items), res.Items)
	}

	en := res.Items[0]
	if en.ZoteroKey != "PAPEREN1" || en.Paper.Type != "conference" {
		t.Fatalf("unexpected EN item: key=%q type=%q", en.ZoteroKey, en.Paper.Type)
	}
	if en.Paper.Title != "Attention Is All You Need" {
		t.Errorf("EN Title = %q", en.Paper.Title)
	}
	if en.Paper.Year == nil || *en.Paper.Year != 2017 {
		t.Errorf("EN Year = %v, want 2017", en.Paper.Year)
	}
	if en.Paper.Date != "2017-12-06" {
		t.Errorf("EN Date = %q, want 2017-12-06", en.Paper.Date)
	}
	if en.Paper.DOI != "10.48550/arxiv.1706.03762" || en.Paper.ArXivID != "1706.03762" {
		t.Errorf("EN identifiers: doi=%q arxiv=%q", en.Paper.DOI, en.Paper.ArXivID)
	}
	if en.Paper.PMID != "99887766" || en.PreferredKey != "vaswani2017attention" || en.Paper.CitationKey != "vaswani2017attention" {
		t.Errorf("EN extra fields: pmid=%q key=%q", en.Paper.PMID, en.PreferredKey)
	}
	if !en.Complete || en.Paper.Status != model.StatusOK {
		t.Errorf("EN expected Complete=true Status=ok, got complete=%v status=%q", en.Complete, en.Paper.Status)
	}
	// Creators: Vaswani (author), Guyon (editor), Google Research (literal author).
	if len(en.Paper.Creators) != 3 {
		t.Fatalf("EN creators len = %d, want 3: %+v", len(en.Paper.Creators), en.Paper.Creators)
	}
	if en.Paper.Creators[0].Family != "Vaswani" || en.Paper.Creators[0].Given != "Ashish" || en.Paper.Creators[0].Role != "author" {
		t.Errorf("creator[0] = %+v", en.Paper.Creators[0])
	}
	if en.Paper.Creators[1].Family != "Guyon" || en.Paper.Creators[1].Role != "editor" {
		t.Errorf("creator[1] = %+v", en.Paper.Creators[1])
	}
	if en.Paper.Creators[2].Literal != "Google Research" || en.Paper.Creators[2].Role != "author" {
		t.Errorf("creator[2] = %+v", en.Paper.Creators[2])
	}

	// Tags with color & manual/auto source.
	if len(en.Tags) != 2 {
		t.Fatalf("EN tags len = %d, want 2: %+v", len(en.Tags), en.Tags)
	}
	tagByName := map[string]ZoteroTag{}
	for _, tg := range en.Tags {
		tagByName[tg.Name] = tg
	}
	if tagByName["Transformer"].Color != "#ff6666" || tagByName["Transformer"].Source != "user" {
		t.Errorf("Transformer tag = %+v", tagByName["Transformer"])
	}
	if tagByName["deep-learning"].Source != "auto" {
		t.Errorf("deep-learning tag = %+v", tagByName["deep-learning"])
	}

	// HTML note sanitized and converted to Markdown.
	if len(en.Notes) != 1 {
		t.Fatalf("EN notes len = %d, want 1", len(en.Notes))
	}
	noteMD := en.Notes[0].BodyMD
	if strings.Contains(noteMD, "alert(") || strings.Contains(noteMD, "javascript:") {
		t.Fatalf("unsafe HTML leaked into Markdown note: %q", noteMD)
	}
	if !strings.Contains(noteMD, "# Key Takeaways") || !strings.Contains(noteMD, "**Self-attention**") || !strings.Contains(noteMD, "- Multi-head") {
		t.Errorf("unexpected Markdown conversion: %q", noteMD)
	}

	// Standalone note captured separately.
	if len(res.StandaloneNotes) != 1 || !strings.Contains(res.StandaloneNotes[0].BodyMD, "Reading list") {
		t.Errorf("StandaloneNotes = %+v", res.StandaloneNotes)
	}

	// Attachments: 1 valid stored PDF + 1 traversal attack (must NOT resolve!).
	if len(en.Attachments) != 2 {
		t.Fatalf("EN attachments len = %d, want 2: %+v", len(en.Attachments), en.Attachments)
	}
	pdfAtt := en.Attachments[0]
	if pdfAtt.LinkMode != model.LinkManaged || !pdfAtt.Exists || !pdfAtt.IsPDF || pdfAtt.ResolvedPath != storedPDFPath {
		t.Fatalf("stored PDF attachment unexpected: %+v", pdfAtt)
	}
	traversalAtt := en.Attachments[1]
	if traversalAtt.ResolvedPath != "" || traversalAtt.Exists {
		t.Fatalf("path traversal attachment must be rejected, got %+v", traversalAtt)
	}

	// Zotero 7 native PDF annotations on stored PDF (4 active; 1 deleted excluded).
	if len(pdfAtt.Annotations) != 4 {
		t.Fatalf("PDF annotations len = %d, want 4: %+v", len(pdfAtt.Annotations), pdfAtt.Annotations)
	}
	annByKey := map[string]ZoteroAnnotation{}
	for _, za := range pdfAtt.Annotations {
		annByKey[za.ZoteroKey] = za
	}

	// Verify 90°-rotated CropBox [50 60 550 760] highlight conversion!
	// Unrotated PDF user-space rect [120, 200, 220, 300]:
	// lx = x - 50 => [70, 170], ly = y - 60 => [140, 240]
	// Rotate 90° CW: px = ly => [140, 240], py = lx => [70, 170]
	rotHL := annByKey["ANNROT90"]
	if !rotHL.CoordsInPage56 {
		t.Fatalf("expected CoordsInPage56=true for rotated highlight")
	}
	if rotHL.Annotation.Type != "highlight" || rotHL.Annotation.Color != "yellow" || rotHL.Annotation.PageIndex != 1 {
		t.Errorf("rotated highlight metadata wrong: %+v", rotHL.Annotation)
	}
	if len(rotHL.Annotation.Rects) != 1 {
		t.Fatalf("rotated highlight rects len = %d", len(rotHL.Annotation.Rects))
	}
	wantRotRect := model.Rect{140, 70, 240, 170}
	for i := 0; i < 4; i++ {
		if diff := math.Abs(rotHL.Annotation.Rects[0][i] - wantRotRect[i]); diff >= 0.5 {
			t.Errorf("rotated highlight rect[%d] = %.2f, want %.2f (diff=%.2f)",
				i, rotHL.Annotation.Rects[0][i], wantRotRect[i], diff)
		}
	}

	// Verify 0° underline, note, and image annotations.
	if annByKey["ANNUL001"].Annotation.Type != "underline" || annByKey["ANNUL001"].Annotation.Color != "blue" {
		t.Errorf("underline annotation unexpected: %+v", annByKey["ANNUL001"])
	}
	if annByKey["ANNNOTE1"].Annotation.Type != "note" || annByKey["ANNNOTE1"].Annotation.Color != "green" {
		t.Errorf("note annotation unexpected: %+v", annByKey["ANNNOTE1"])
	}
	if annByKey["ANNIMG01"].Annotation.Type != "image" || annByKey["ANNIMG01"].Annotation.Color != "pink" {
		t.Errorf("image annotation unexpected: %+v", annByKey["ANNIMG01"])
	}

	// Verify Chinese paper (article, Chinese authors + translator, linked attachment).
	zh := res.Items[1]
	if zh.Paper.Title != "基于注意力机制的神经机器翻译研究" || zh.Paper.Type != "article" {
		t.Errorf("ZH paper = %+v", zh.Paper)
	}
	if len(zh.Paper.Creators) != 2 || zh.Paper.Creators[0].Family != "林" || zh.Paper.Creators[0].Given != "知远" || zh.Paper.Creators[1].Role != "translator" {
		t.Errorf("ZH creators = %+v", zh.Paper.Creators)
	}
	if len(zh.Attachments) != 1 || zh.Attachments[0].LinkMode != model.LinkLinked || !zh.Attachments[0].Exists || zh.Attachments[0].ResolvedPath != linkedPDFPath {
		t.Errorf("ZH linked attachment = %+v", zh.Attachments)
	}

	// Verify IncludeGroupLibraries includes the group library item as well.
	withGroup, err := ImportZoteroSQLite(ctx, sqlitePath, ZoteroImportOptions{
		DataDir:               dataDir,
		IncludeGroupLibraries: true,
	})
	if err != nil {
		t.Fatalf("ImportZoteroSQLite(IncludeGroupLibraries): %v", err)
	}
	if len(withGroup.Items) != 3 {
		t.Fatalf("expected 3 items with group libraries enabled, got %d", len(withGroup.Items))
	}
}

func TestImportZoteroSQLiteSnapshotHandlesLiveWALWithoutMutatingSource(t *testing.T) {
	dir := t.TempDir()
	sqlitePath := filepath.Join(dir, "zotero.sqlite")
	createFullZotero7FixtureDB(t, sqlitePath)

	// Open in WAL mode and keep a writer connection open with uncommitted-to-main-file frames.
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open wal db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;`); err != nil {
		t.Fatalf("enable wal: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO items(itemID, itemTypeID, dateAdded, dateModified, libraryID, key)
		VALUES (900, 1, '2026-01-01 00:00:00', '2026-01-01 00:00:00', 1, 'WALITEM1');
		INSERT INTO itemDataValues(valueID, value) VALUES (900, 'Live WAL Paper From Running Zotero');
		INSERT INTO itemData(itemID, fieldID, valueID) VALUES (900, 1, 900);
	`); err != nil {
		t.Fatalf("insert wal row: %v", err)
	}

	mainHashBefore := fileSHA256(t, sqlitePath)
	walHashBefore := fileSHA256(t, sqlitePath+"-wal")

	res, err := ImportZoteroSQLite(context.Background(), sqlitePath, ZoteroImportOptions{
		DataDir:                     dir,
		SkipPDFCoordinateConversion: true,
	})
	if err != nil {
		t.Fatalf("ImportZoteroSQLite on live WAL db: %v", err)
	}

	foundWAL := false
	for _, it := range res.Items {
		if it.ZoteroKey == "WALITEM1" && it.Paper.Title == "Live WAL Paper From Running Zotero" {
			foundWAL = true
		}
	}
	if !foundWAL {
		t.Fatalf("expected WAL-resident item WALITEM1 to be imported via snapshot copy")
	}

	if fileSHA256(t, sqlitePath) != mainHashBefore || fileSHA256(t, sqlitePath+"-wal") != walHashBefore {
		t.Fatalf("source WAL database files were modified during snapshot import!")
	}
}

func TestImportZoteroSQLiteRejectsInvalidFile(t *testing.T) {
	badPath := filepath.Join(t.TempDir(), "not_a_db.sqlite")
	if err := os.WriteFile(badPath, []byte("plain text not sqlite"), 0o600); err != nil {
		t.Fatalf("write bad file: %v", err)
	}
	if _, err := ImportZoteroSQLite(context.Background(), badPath, ZoteroImportOptions{}); !errors.Is(err, ErrInvalidZoteroDB) {
		t.Fatalf("expected ErrInvalidZoteroDB, got %v", err)
	}
}

func TestParseZoteroCSVAndPaperlibCSV(t *testing.T) {
	zoteroCSV := "\xEF\xBB\xBF" + strings.Join([]string{
		`Key,Item Type,Publication Year,Author,Editor,Translator,Title,Publication Title,DOI,Url,Abstract Note,Date,Pages,Volume,Issue,Journal Abbreviation,Language,Publisher,Manual Tags,Automatic Tags,Collections,Notes,Extra,File Attachments`,
		`ABCD1234,conferencePaper,2019,"Devlin, Jacob; Chang, Ming-Wei","Burstein, Jill",,"BERT: Pre-training of Deep Bidirectional Transformers",NAACL-HLT,10.18653/v1/N19-1423,https://aclanthology.org/N19-1423,"Bidirectional encoder representations",2019-06,4171-4186,1,,NAACL,en,ACL,"NLP; Pretraining","language-model","AI/NLP; Classics","<p>Great <b>paper</b></p>","Citation Key: devlin2019bert` + "\n" + `arXiv: 1810.04805","/tmp/bert.pdf"`,
	}, "\n")

	zRes, err := ParseZoteroCSV(zoteroCSV, ZoteroImportOptions{})
	if err != nil {
		t.Fatalf("ParseZoteroCSV(zotero): %v", err)
	}
	if zRes.Source != "zotero-csv" || len(zRes.Items) != 1 {
		t.Fatalf("unexpected zotero csv result: source=%q len=%d", zRes.Source, len(zRes.Items))
	}
	it := zRes.Items[0]
	if it.Paper.Title != "BERT: Pre-training of Deep Bidirectional Transformers" || it.Paper.Type != "conference" {
		t.Errorf("paper title/type = %q / %q", it.Paper.Title, it.Paper.Type)
	}
	if it.Paper.DOI != "10.18653/v1/n19-1423" || it.Paper.ArXivID != "1810.04805" || it.PreferredKey != "devlin2019bert" {
		t.Errorf("identifiers = doi:%q arxiv:%q key:%q", it.Paper.DOI, it.Paper.ArXivID, it.PreferredKey)
	}
	if len(it.Paper.Creators) != 3 || it.Paper.Creators[2].Role != "editor" {
		t.Errorf("creators = %+v", it.Paper.Creators)
	}
	if len(zRes.Collections) != 3 {
		t.Errorf("expected 3 hierarchical collections (AI, Classics, AI/NLP), got %+v", zRes.Collections)
	}
	if len(it.Notes) != 1 || it.Notes[0].BodyMD != "Great **paper**" {
		t.Errorf("notes = %+v", it.Notes)
	}

	paperlibCSV := strings.Join([]string{
		`title,authors,publication,pubTime,pubType,doi,arxiv,tags,folders,note,rating,flag,mainURL`,
		`"Deep Residual Learning for Image Recognition","Kaiming He, Xiangyu Zhang, Shaoqing Ren, Jian Sun","CVPR",2016,1,10.1109/CVPR.2016.90,1512.03385,"Vision; Backbone","CV/ResNet","Landmark paper",5,true,file:///tmp/resnet.pdf`,
	}, "\n")
	pRes, err := ParseZoteroCSV(paperlibCSV, ZoteroImportOptions{})
	if err != nil {
		t.Fatalf("ParseZoteroCSV(paperlib): %v", err)
	}
	if pRes.Source != "paperlib-csv" || len(pRes.Items) != 1 {
		t.Fatalf("unexpected paperlib csv result: source=%q len=%d", pRes.Source, len(pRes.Items))
	}
	pit := pRes.Items[0]
	if pit.Paper.Rating != 5 || !pit.Paper.Flagged || pit.Paper.ArXivID != "1512.03385" || len(pit.Paper.Creators) != 4 {
		t.Errorf("paperlib item unexpected: %+v", pit.Paper)
	}
}

func TestHTMLToMarkdownSanitizationAndFormatting(t *testing.T) {
	in := `<div><h2>Summary</h2><p>Read <em>carefully</em> with <code>O(n^2)</code>.</p><blockquote><p>Quoted claim</p></blockquote><script>steal()</script><a href="javascript:alert(1)">bad</a> <a href="https://arxiv.org/abs/1706.03762">arXiv</a><ol><li>First</li><li>Second</li></ol></div>`
	got := HTMLToMarkdown(in)
	for _, forbidden := range []string{"<script", "steal()", "javascript:"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("HTMLToMarkdown failed to strip %q: %q", forbidden, got)
		}
	}
	for _, want := range []string{"## Summary", "*carefully*", "`O(n^2)`", "> Quoted claim", "[arXiv](https://arxiv.org/abs/1706.03762)", "1. First", "2. Second"} {
		if !strings.Contains(got, want) {
			t.Errorf("HTMLToMarkdown missing %q in:\n%s", want, got)
		}
	}
}

func TestImportZotero7RealArXivEndToEnd(t *testing.T) {
	arxivDir := strings.TrimSpace(os.Getenv("ARMARI_ARXIV_E2E_DIR"))
	if arxivDir == "" {
		t.Skip("set ARMARI_ARXIV_E2E_DIR to a directory with real arXiv PDFs to run")
	}
	attentionSrc := filepath.Join(arxivDir, "1706.03762.pdf")
	if _, err := os.Stat(attentionSrc); err != nil {
		t.Skipf("1706.03762.pdf not found in %s: %v", arxivDir, err)
	}

	dataDir := t.TempDir()
	attDir := filepath.Join(dataDir, "storage", "ATTKEY01")
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	dstPDF := filepath.Join(attDir, "attention.pdf")
	if err := copyFileReadOnly(attentionSrc, dstPDF); err != nil {
		t.Fatalf("copy arXiv PDF: %v", err)
	}
	sqlitePath := filepath.Join(dataDir, "zotero.sqlite")
	createFullZotero7FixtureDB(t, sqlitePath)
	hashBefore := fileSHA256(t, sqlitePath)

	res, err := ImportZoteroSQLite(context.Background(), sqlitePath, ZoteroImportOptions{DataDir: dataDir})
	if err != nil {
		t.Fatalf("ImportZoteroSQLite(real arXiv): %v", err)
	}
	if fileSHA256(t, sqlitePath) != hashBefore {
		t.Fatalf("zotero.sqlite modified during real arXiv E2E test")
	}
	if len(res.Items) != 2 || len(res.Items[0].Attachments) < 1 || len(res.Items[0].Attachments[0].Annotations) != 4 {
		t.Fatalf("unexpected real arXiv Zotero import counts: items=%d", len(res.Items))
	}
	for _, za := range res.Items[0].Attachments[0].Annotations {
		if !za.CoordsInPage56 {
			t.Errorf("annotation %s was not converted to §5.6 coordinates on real arXiv PDF", za.ZoteroKey)
		}
	}
	t.Logf("E2E Zotero7 + real arXiv 1706.03762.pdf PASS: items=%d collections=%d annots=%d warnings=%v",
		len(res.Items), len(res.Collections), len(res.Items[0].Attachments[0].Annotations), res.Warnings)
}

func TestZoteroAttachmentPathConfinementRejectsKeyTraversalSymlinksAndBackslashes(t *testing.T) {
	outsideDir := t.TempDir()
	secretPath := filepath.Join(outsideDir, "secret.pdf")
	if err := os.WriteFile(secretPath, buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write secret pdf: %v", err)
	}

	dataDir := t.TempDir()
	linkedBase := t.TempDir()

	// Valid stored PDF + symlink escape inside storage/ATTNORM1/
	normStorageDir := filepath.Join(dataDir, "storage", "ATTNORM1")
	if err := os.MkdirAll(normStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	validStored := filepath.Join(normStorageDir, "ok.pdf")
	if err := os.WriteFile(validStored, buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write valid stored pdf: %v", err)
	}
	symStorage := filepath.Join(normStorageDir, "escape.pdf")
	if err := os.Symlink(secretPath, symStorage); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Valid linked PDF in nested subdir (tested with Windows backslash) + symlink escape in linkedBase.
	subLinkedDir := filepath.Join(linkedBase, "sub")
	if err := os.MkdirAll(subLinkedDir, 0o755); err != nil {
		t.Fatalf("mkdir linked sub: %v", err)
	}
	validLinked := filepath.Join(subLinkedDir, "My Paper.pdf")
	if err := os.WriteFile(validLinked, buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write linked pdf: %v", err)
	}
	symLinked := filepath.Join(linkedBase, "escape-linked.pdf")
	if err := os.Symlink(secretPath, symLinked); err != nil {
		t.Fatalf("symlink linked: %v", err)
	}

	// 1. Untrusted items.key directory traversal ("../../outside") MUST be rejected.
	relKeyToOutside, err := filepath.Rel(filepath.Join(dataDir, "storage"), outsideDir)
	if err != nil {
		t.Fatalf("rel: %v", err)
	}
	if p, _, _, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, relKeyToOutside, "storage:secret.pdf", "application/pdf", 0); p != "" || ex {
		t.Fatalf("expected items.key traversal %q to be rejected, got resolved=%q exists=%v", relKeyToOutside, p, ex)
	}
	// 2. Absolute path inside storage: MUST be rejected.
	if p, _, _, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "ATTNORM1", "storage:"+secretPath, "application/pdf", 0); p != "" || ex {
		t.Fatalf("expected absolute storage: path to be rejected, got resolved=%q exists=%v", p, ex)
	}
	// 3. Backslash traversal inside storage: MUST be rejected.
	if p, _, _, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "ATTNORM1", `storage:..\..\outside\secret.pdf`, "application/pdf", 0); p != "" || ex {
		t.Fatalf("expected backslash traversal in storage: to be rejected, got resolved=%q exists=%v", p, ex)
	}
	// 4. Symlink escape inside storage/<key>/ MUST be rejected.
	if p, _, _, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "ATTNORM1", "storage:escape.pdf", "application/pdf", 0); p != "" || ex {
		t.Fatalf("expected storage symlink escape to be rejected, got resolved=%q exists=%v", p, ex)
	}
	// 5. Valid stored file inside storage/<key>/ MUST resolve.
	if p, mode, isPDF, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "ATTNORM1", "storage:ok.pdf", "application/pdf", 0); p != validStored || mode != model.LinkManaged || !isPDF || !ex {
		t.Fatalf("valid stored PDF failed: p=%q mode=%q isPDF=%v exists=%v", p, mode, isPDF, ex)
	}
	// 6. Symlink escape inside LinkedAttachmentBaseDir MUST be rejected.
	if p, _, _, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "LNK1", "attachments:escape-linked.pdf", "application/pdf", 2); p != "" || ex {
		t.Fatalf("expected linkedBase symlink escape to be rejected, got resolved=%q exists=%v", p, ex)
	}
	// 7. Windows backslash subpath inside LinkedAttachmentBaseDir MUST resolve.
	if p, mode, isPDF, ex := resolveZoteroAttachmentPath(dataDir, linkedBase, "LNK2", `attachments:sub\My Paper.pdf`, "application/pdf", 2); p != validLinked || mode != model.LinkLinked || !isPDF || !ex {
		t.Fatalf("Windows backslash linked subpath failed: p=%q want=%q mode=%q isPDF=%v exists=%v", p, validLinked, mode, isPDF, ex)
	}

	// 8. CSV FILE:// case-insensitivity + percent-encoding + unconfined relative paths.
	fileURI := "FILE://" + strings.ReplaceAll(filepath.ToSlash(validLinked), " ", "%20")
	attURI := buildCSVAttachment("k1", fileURI, ZoteroImportOptions{})
	if attURI.ResolvedPath != validLinked || !attURI.Exists || !attURI.IsPDF {
		t.Fatalf("CSV FILE:// URI failed: got resolved=%q exists=%v want=%q", attURI.ResolvedPath, attURI.Exists, validLinked)
	}
	// Unconfined relative path without LinkedAttachmentBaseDir MUST NOT resolve.
	attRelNoBase := buildCSVAttachment("k2", "../../etc/passwd", ZoteroImportOptions{})
	if attRelNoBase.ResolvedPath != "" || attRelNoBase.Exists {
		t.Fatalf("expected unconfined relative CSV path to be rejected, got %+v", attRelNoBase)
	}
	// Confined relative path with LinkedAttachmentBaseDir succeeds for valid file and rejects symlink escape.
	attRelOK := buildCSVAttachment("k3", `sub\My Paper.pdf`, ZoteroImportOptions{LinkedAttachmentBaseDir: linkedBase})
	if attRelOK.ResolvedPath != validLinked || !attRelOK.Exists {
		t.Fatalf("expected confined relative CSV path to resolve, got %+v", attRelOK)
	}
	attRelSym := buildCSVAttachment("k4", "escape-linked.pdf", ZoteroImportOptions{LinkedAttachmentBaseDir: linkedBase})
	if attRelSym.ResolvedPath != "" || attRelSym.Exists {
		t.Fatalf("expected CSV symlink escape inside LinkedAttachmentBaseDir to be rejected, got %+v", attRelSym)
	}
}

func TestZotero7SyncedSettingsCombinedTablesStandalonePDFAndTrashIsolation(t *testing.T) {
	dataDir := t.TempDir()
	standaloneDir := filepath.Join(dataDir, "storage", "STANDPDF")
	if err := os.MkdirAll(standaloneDir, 0o755); err != nil {
		t.Fatalf("mkdir standalone storage: %v", err)
	}
	if err := os.WriteFile(filepath.Join(standaloneDir, "standalone.pdf"), buildZoteroTestPDF(), 0o600); err != nil {
		t.Fatalf("write standalone pdf: %v", err)
	}

	sqlitePath := filepath.Join(dataDir, "zotero.sqlite")
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	schema := `
CREATE TABLE libraries (libraryID INTEGER PRIMARY KEY, type TEXT NOT NULL);
CREATE TABLE itemTypes (itemTypeID INTEGER PRIMARY KEY, typeName TEXT NOT NULL);
CREATE TABLE itemTypesCombined (itemTypeID INTEGER PRIMARY KEY, typeName TEXT NOT NULL);
CREATE TABLE fields (fieldID INTEGER PRIMARY KEY, fieldName TEXT NOT NULL);
CREATE TABLE fieldsCombined (fieldID INTEGER PRIMARY KEY, fieldName TEXT NOT NULL);
CREATE TABLE creatorTypes (creatorTypeID INTEGER PRIMARY KEY, creatorType TEXT NOT NULL);
CREATE TABLE items (itemID INTEGER PRIMARY KEY, itemTypeID INT NOT NULL, dateAdded TIMESTAMP NOT NULL, dateModified TIMESTAMP NOT NULL, libraryID INT NOT NULL, key TEXT NOT NULL);
CREATE TABLE deletedItems (itemID INTEGER PRIMARY KEY, dateDeleted TIMESTAMP);
CREATE TABLE itemDataValues (valueID INTEGER PRIMARY KEY, value);
CREATE TABLE itemData (itemID INT NOT NULL, fieldID INT NOT NULL, valueID INT NOT NULL, PRIMARY KEY (itemID, fieldID));
CREATE TABLE creators (creatorID INTEGER PRIMARY KEY, firstName TEXT, lastName TEXT, fieldMode INT DEFAULT 0);
CREATE TABLE itemCreators (itemID INT NOT NULL, creatorID INT NOT NULL, creatorTypeID INT NOT NULL, orderIndex INT NOT NULL);
CREATE TABLE collections (collectionID INTEGER PRIMARY KEY, collectionName TEXT NOT NULL, parentCollectionID INT, libraryID INT NOT NULL, key TEXT NOT NULL);
CREATE TABLE deletedCollections (collectionID INTEGER PRIMARY KEY);
CREATE TABLE collectionItems (collectionID INT NOT NULL, itemID INT NOT NULL, orderIndex INT DEFAULT 0);
CREATE TABLE tags (tagID INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE itemTags (itemID INT NOT NULL, tagID INT NOT NULL, type INT NOT NULL DEFAULT 0);
CREATE TABLE syncedSettings (setting TEXT NOT NULL, libraryID INT NOT NULL, value TEXT, PRIMARY KEY (setting, libraryID));
CREATE TABLE itemNotes (itemID INTEGER PRIMARY KEY, parentItemID INT, note TEXT, title TEXT);
CREATE TABLE itemAttachments (itemID INTEGER PRIMARY KEY, parentItemID INT, linkMode INT, contentType TEXT, path TEXT);
CREATE TABLE itemAnnotations (itemID INTEGER PRIMARY KEY, parentItemID INT NOT NULL, type INT NOT NULL, authorName TEXT, text TEXT, comment TEXT, color TEXT, pageLabel TEXT, sortIndex TEXT, position TEXT, isExternal INT DEFAULT 0);
`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		t.Fatalf("create schema: %v", err)
	}
	seed := `
INSERT INTO libraries VALUES (1, 'user'), (2, 'group');
INSERT INTO itemTypes VALUES (1, 'journalArticle'), (14, 'attachment'), (28, 'note'), (36, 'annotation');
INSERT INTO itemTypesCombined VALUES (1, 'journalArticle'), (14, 'attachment'), (28, 'note'), (36, 'annotation'), (99, 'preprint');
INSERT INTO fields VALUES (1, 'title');
-- archiveID exists only in fieldsCombined (matching real Zotero 7 custom/combined fields).
INSERT INTO fieldsCombined VALUES (1, 'title'), (50, 'archiveID');
INSERT INTO creatorTypes VALUES (1, 'author');

-- Collections: ActiveRoot, TrashedParent (deleted), ChildOfTrashedParent, GrandchildOfTrashedParent
INSERT INTO collections VALUES
  (1, 'ActiveRoot', NULL, 1, 'COLACT01'),
  (2, 'TrashedParent', NULL, 1, 'COLTR002'),
  (3, 'ChildOfTrashedParent', 2, 1, 'COLCH003'),
  (4, 'GrandchildOfTrashedParent', 3, 1, 'COLGC004');
INSERT INTO deletedCollections VALUES (2);

INSERT INTO items VALUES
  (100, 99, '2025-01-01 00:00:00', '2025-01-01 00:00:00', 1, 'PREP0001'),
  (102, 1,  '2025-01-01 00:00:00', '2025-01-01 00:00:00', 1, 'TRASHED1'),
  (103, 1,  '2025-01-01 00:00:00', '2025-01-01 00:00:00', 2, 'GROUP001'),
  -- Child note of trashed paper 102 (NOT itself in deletedItems)
  (205, 28, '2025-01-02 00:00:00', '2025-01-02 00:00:00', 1, 'TRNOTE01'),
  -- True standalone note
  (206, 28, '2025-01-02 00:00:00', '2025-01-02 00:00:00', 1, 'REALST01'),
  -- Top-level standalone PDF attachment (parentItemID IS NULL) + its child note + highlight + ink annotation
  (310, 14, '2025-01-03 00:00:00', '2025-01-03 00:00:00', 1, 'STANDPDF'),
  (207, 28, '2025-01-03 00:05:00', '2025-01-03 00:05:00', 1, 'STPDFN01'),
  (410, 36, '2025-01-03 00:10:00', '2025-01-03 00:10:00', 1, 'STANHL01'),
  (411, 36, '2025-01-03 00:11:00', '2025-01-03 00:11:00', 1, 'ANNINK01');

INSERT INTO deletedItems VALUES (102, '2025-02-01 00:00:00');

INSERT INTO itemDataValues VALUES
  (1, 'Preprint From Combined Type'),
  (2, 'arXiv:2301.01234'),
  (3, 'Trashed Paper'),
  (4, 'Group Paper'),
  (5, 'Standalone Draft PDF');
INSERT INTO itemData VALUES
  (100, 1, 1), (100, 50, 2),
  (102, 1, 3),
  (103, 1, 4),
  (310, 1, 5);

INSERT INTO collectionItems VALUES (1, 310, 0);

INSERT INTO tags VALUES (1, 'Important'), (2, '必读'), (3, 'TrashLeakTag'), (4, 'GroupLeakTag');
INSERT INTO itemTags VALUES (100, 1, 0), (310, 2, 0), (102, 3, 0), (103, 4, 0), (205, 3, 0);
INSERT INTO syncedSettings VALUES
  ('tagColors', 1, '[{"name":"Important","color":"#ff6666"},{"name":"必读","color":"#2ea8e5"}]'),
  ('tagColors', 2, '[{"name":"Important","color":"#000000"}]');

INSERT INTO itemNotes VALUES
  (205, 102, '<p>Trashed child note must not leak</p>', 'Trashed child note'),
  (206, NULL, '<p>Genuine standalone note</p>', 'Genuine standalone'),
  (207, 310, '<p>Note on standalone PDF</p>', 'Standalone PDF note');

INSERT INTO itemAttachments VALUES
  (310, NULL, 0, 'application/pdf', 'storage:standalone.pdf');

INSERT INTO itemAnnotations VALUES
  (410, 310, 1, 'Alice', 'Highlight on standalone PDF', 'Read section 2', '#ffd400', '1', '00000|000050|00001', '{"pageIndex":0,"rects":[[72,680,220,700]]}', 0),
  (411, 310, 4, 'Alice', '', 'Ink sketch', '#2ea8e5', '1', '00000|000120|00001', '{"pageIndex":0,"paths":[[100,600,150,620,200,650]]}', 0);
`
	if _, err := db.Exec(seed); err != nil {
		db.Close()
		t.Fatalf("seed db: %v", err)
	}
	db.Close()

	res, err := ImportZoteroSQLite(context.Background(), sqlitePath, ZoteroImportOptions{DataDir: dataDir})
	if err != nil {
		t.Fatalf("ImportZoteroSQLite: %v", err)
	}

	// 1. syncedSettings tag colors preserved (and group library color did NOT overwrite user color).
	tagMap := map[string]ZoteroTag{}
	for _, tg := range res.Tags {
		tagMap[tg.Name] = tg
	}
	if tagMap["Important"].Color != "#ff6666" || tagMap["必读"].Color != "#2ea8e5" {
		t.Fatalf("syncedSettings tagColors lost: %+v", res.Tags)
	}
	// 2. Trash & group library tag isolation.
	if _, leaked := tagMap["TrashLeakTag"]; leaked {
		t.Fatalf("TrashLeakTag leaked into res.Tags: %+v", res.Tags)
	}
	if _, leaked := tagMap["GroupLeakTag"]; leaked {
		t.Fatalf("GroupLeakTag leaked into res.Tags: %+v", res.Tags)
	}
	// 3. Trashed parent collection & its descendants excluded.
	if len(res.Collections) != 1 || res.Collections[0].Name != "ActiveRoot" {
		t.Fatalf("trashed subcollections leaked: %+v", res.Collections)
	}
	// 4. Trashed paper's child note must NOT leak into StandaloneNotes.
	if len(res.StandaloneNotes) != 1 || res.StandaloneNotes[0].ZoteroKey != "REALST01" {
		t.Fatalf("trashed child note leaked into StandaloneNotes: %+v", res.StandaloneNotes)
	}
	// 5. Expect 2 items: preprint from itemTypesCombined/fieldsCombined + promoted standalone PDF attachment!
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 items (preprint + standalone PDF), got %d: %+v", len(res.Items), res.Items)
	}
	prep := res.Items[0]
	if prep.Paper.Type != "preprint" || prep.Paper.ArXivID != "2301.01234" {
		t.Fatalf("combined itemType/field lost: type=%q arxiv=%q", prep.Paper.Type, prep.Paper.ArXivID)
	}
	stand := res.Items[1]
	if stand.ZoteroKey != "STANDPDF" || stand.Paper.Status != model.StatusDraft || stand.Paper.Title != "Standalone Draft PDF" {
		t.Fatalf("standalone PDF item unexpected: %+v", stand)
	}
	if len(stand.CollectionKeys) != 1 || len(stand.Tags) != 1 || len(stand.Notes) != 1 {
		t.Fatalf("standalone PDF missing cols/tags/notes: cols=%v tags=%v notes=%v", stand.CollectionKeys, stand.Tags, stand.Notes)
	}
	if len(stand.Attachments) != 1 || len(stand.Attachments[0].Annotations) != 2 {
		t.Fatalf("standalone PDF attachments/annotations lost: %+v", stand.Attachments)
	}
	var foundInk bool
	for _, za := range stand.Attachments[0].Annotations {
		if strings.Contains(za.Annotation.SortIndex, "|") {
			t.Errorf("annotation %s has non-canonical pipe SortIndex %q", za.ZoteroKey, za.Annotation.SortIndex)
		}
		if za.ZoteroKey == "ANNINK01" {
			foundInk = true
			if len(za.Annotation.Rects) != 1 || !za.CoordsInPage56 {
				t.Fatalf("ink annotation lost geometry: rects=%v converted=%v", za.Annotation.Rects, za.CoordsInPage56)
			}
			// Path points (100,600)-(200,650) on MediaBox [0 0 612 792] Rotate 0 -> §5.6 [100, 142, 200, 192].
			r := za.Annotation.Rects[0]
			want := model.Rect{100, 142, 200, 192}
			for i := 0; i < 4; i++ {
				if math.Abs(r[i]-want[i]) >= 0.5 {
					t.Errorf("ink rect[%d] = %.2f, want %.2f", i, r[i], want[i])
				}
			}
		}
	}
	if !foundInk {
		t.Fatalf("missing ink annotation ANNINK01")
	}
}

func TestZoteroSnapshotErrorsOnUnreadableSidecarsHTMLControlCharsAndCSVCreators(t *testing.T) {
	// 1. Unreadable -wal MUST fail (never silently read stale main DB).
	dir := t.TempDir()
	sqlitePath := filepath.Join(dir, "zotero.sqlite")
	createFullZotero7FixtureDB(t, sqlitePath)

	walPath := sqlitePath + "-wal"
	if err := os.WriteFile(walPath, []byte("wal-bytes"), 0o000); err != nil {
		t.Fatalf("write unreadable wal: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(walPath, 0o600) })

	if os.Geteuid() != 0 {
		if _, err := ImportZoteroSQLite(context.Background(), sqlitePath, ZoteroImportOptions{DataDir: dir}); !errors.Is(err, ErrInvalidZoteroDB) {
			t.Fatalf("expected ErrInvalidZoteroDB on unreadable -wal, got %v", err)
		}
	}
	_ = os.Chmod(walPath, 0o600)
	_ = os.Remove(walPath)

	// 2. Unreadable -journal MUST fail.
	journalPath := sqlitePath + "-journal"
	if err := os.WriteFile(journalPath, []byte("journal-bytes"), 0o000); err != nil {
		t.Fatalf("write unreadable journal: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(journalPath, 0o600) })
	if os.Geteuid() != 0 {
		if _, err := ImportZoteroSQLite(context.Background(), sqlitePath, ZoteroImportOptions{DataDir: dir}); !errors.Is(err, ErrInvalidZoteroDB) {
			t.Fatalf("expected ErrInvalidZoteroDB on unreadable -journal, got %v", err)
		}
	}

	// 3. HTML control-char obfuscation in href MUST be stripped, while valid URLs escape parens/spaces.
	rawHTML := `<p><a href="java&#x09;script:alert(1)">badtab</a> <a href="java&#x0a;script:alert(2)">badnl</a> <a href="data:text/html,evil">baddata</a> <a href="https://example.org/a (b)">good</a></p>`
	md := HTMLToMarkdown(rawHTML)
	for _, bad := range []string{"javascript", "java\tscript", "alert(", "data:text"} {
		if strings.Contains(strings.ToLower(md), bad) {
			t.Fatalf("unsafe scheme leaked into Markdown: %q", md)
		}
	}
	if !strings.Contains(md, "badtab") || !strings.Contains(md, "[good](https://example.org/a%20%28b%29)") {
		t.Fatalf("unexpected sanitized Markdown: %q", md)
	}

	// 4. Paperlib CJK comma-separated authors split into 2 creators; Zotero institutional author stays Literal.
	pCSV := "title,authors,pubTime,pubType\n\"中文论文\",\"林知远, 张明\",2024,0\n"
	pRes, err := ParseZoteroCSV(pCSV, ZoteroImportOptions{})
	if err != nil {
		t.Fatalf("ParseZoteroCSV(paperlib CJK): %v", err)
	}
	if len(pRes.Items) != 1 || len(pRes.Items[0].Paper.Creators) != 2 ||
		pRes.Items[0].Paper.Creators[0].Literal != "林知远" || pRes.Items[0].Paper.Creators[1].Literal != "张明" {
		t.Fatalf("Paperlib CJK creators wrong: %+v", pRes.Items[0].Paper.Creators)
	}

	zCSV := "Key,Item Type,Author,Title\nK1,report,\"World Health Organization; Vaswani, Ashish\",Global Report\n"
	zRes, err := ParseZoteroCSV(zCSV, ZoteroImportOptions{})
	if err != nil {
		t.Fatalf("ParseZoteroCSV(zotero institutional): %v", err)
	}
	if len(zRes.Items) != 1 || len(zRes.Items[0].Paper.Creators) != 2 ||
		zRes.Items[0].Paper.Creators[0].Literal != "World Health Organization" ||
		zRes.Items[0].Paper.Creators[1].Family != "Vaswani" {
		t.Fatalf("Zotero institutional creator wrong: %+v", zRes.Items[0].Paper.Creators)
	}
}

func createFullZotero7FixtureDB(t *testing.T, sqlitePath string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open fixture sqlite: %v", err)
	}
	defer db.Close()

	schema := `
CREATE TABLE libraries (libraryID INTEGER PRIMARY KEY, type TEXT NOT NULL);
CREATE TABLE itemTypes (itemTypeID INTEGER PRIMARY KEY, typeName TEXT NOT NULL);
CREATE TABLE fields (fieldID INTEGER PRIMARY KEY, fieldName TEXT NOT NULL);
CREATE TABLE creatorTypes (creatorTypeID INTEGER PRIMARY KEY, creatorType TEXT NOT NULL);
CREATE TABLE items (
  itemID INTEGER PRIMARY KEY,
  itemTypeID INT NOT NULL,
  dateAdded TIMESTAMP NOT NULL,
  dateModified TIMESTAMP NOT NULL,
  libraryID INT NOT NULL,
  key TEXT NOT NULL
);
CREATE TABLE deletedItems (itemID INTEGER PRIMARY KEY, dateDeleted TIMESTAMP);
CREATE TABLE itemDataValues (valueID INTEGER PRIMARY KEY, value);
CREATE TABLE itemData (itemID INT NOT NULL, fieldID INT NOT NULL, valueID INT NOT NULL, PRIMARY KEY (itemID, fieldID));
CREATE TABLE creators (creatorID INTEGER PRIMARY KEY, firstName TEXT, lastName TEXT, fieldMode INT DEFAULT 0);
CREATE TABLE itemCreators (itemID INT NOT NULL, creatorID INT NOT NULL, creatorTypeID INT NOT NULL, orderIndex INT NOT NULL);
CREATE TABLE collections (collectionID INTEGER PRIMARY KEY, collectionName TEXT NOT NULL, parentCollectionID INT, libraryID INT NOT NULL, key TEXT NOT NULL);
CREATE TABLE deletedCollections (collectionID INTEGER PRIMARY KEY);
CREATE TABLE collectionItems (collectionID INT NOT NULL, itemID INT NOT NULL, orderIndex INT DEFAULT 0);
CREATE TABLE tags (tagID INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE itemTags (itemID INT NOT NULL, tagID INT NOT NULL, type INT NOT NULL DEFAULT 0);
CREATE TABLE settings (setting TEXT NOT NULL, key TEXT NOT NULL, value TEXT, PRIMARY KEY (setting, key));
CREATE TABLE itemNotes (itemID INTEGER PRIMARY KEY, parentItemID INT, note TEXT, title TEXT);
CREATE TABLE itemAttachments (itemID INTEGER PRIMARY KEY, parentItemID INT, linkMode INT, contentType TEXT, path TEXT);
CREATE TABLE itemAnnotations (
  itemID INTEGER PRIMARY KEY,
  parentItemID INT NOT NULL,
  type INT NOT NULL,
  authorName TEXT,
  text TEXT,
  comment TEXT,
  color TEXT,
  pageLabel TEXT,
  sortIndex TEXT,
  position TEXT,
  isExternal INT DEFAULT 0
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("create zotero schema: %v", err)
	}

	seed := `
INSERT INTO libraries VALUES (1, 'user'), (2, 'group');
INSERT INTO itemTypes VALUES
  (1, 'journalArticle'),
  (2, 'conferencePaper'),
  (14, 'attachment'),
  (28, 'note'),
  (36, 'annotation');
INSERT INTO fields VALUES
  (1, 'title'),
  (2, 'abstractNote'),
  (3, 'date'),
  (4, 'publicationTitle'),
  (5, 'proceedingsTitle'),
  (6, 'DOI'),
  (7, 'url'),
  (8, 'pages'),
  (9, 'volume'),
  (10, 'issue'),
  (11, 'language'),
  (12, 'extra'),
  (13, 'journalAbbreviation');
INSERT INTO creatorTypes VALUES (1, 'author'), (2, 'editor'), (3, 'translator');

-- Collections: AI -> NLP -> Attention, plus 1 deleted collection
INSERT INTO collections VALUES
  (10, 'AI', NULL, 1, 'COLAI001'),
  (11, 'NLP', 10, 1, 'COLNLP02'),
  (12, 'Attention', 11, 1, 'COLATT03'),
  (13, 'TrashFolder', NULL, 1, 'COLDEL04');
INSERT INTO deletedCollections VALUES (13);

-- Top-level items
INSERT INTO items VALUES
  (100, 2, '2024-01-10 08:00:00', '2024-02-15 09:30:00', 1, 'PAPEREN1'),
  (101, 1, '2024-03-01 12:00:00', '2024-03-02 12:00:00', 1, 'PAPERZH1'),
  (102, 1, '2024-03-05 00:00:00', '2024-03-05 00:00:00', 1, 'DELETED1'),
  (103, 1, '2024-03-06 00:00:00', '2024-03-06 00:00:00', 2, 'GROUP001'),
  -- Notes
  (200, 28, '2024-01-11 10:00:00', '2024-01-11 10:00:00', 1, 'NOTEEN01'),
  (201, 28, '2024-01-12 10:00:00', '2024-01-12 10:00:00', 1, 'NOTEST01'),
  -- Attachments
  (300, 14, '2024-01-10 08:01:00', '2024-01-10 08:01:00', 1, 'ATTKEY01'),
  (301, 14, '2024-01-10 08:02:00', '2024-01-10 08:02:00', 1, 'ATTEVIL1'),
  (302, 14, '2024-03-01 12:01:00', '2024-03-01 12:01:00', 1, 'ATTZH001'),
  -- Annotations (4 active + 1 deleted)
  (400, 36, '2024-01-15 10:00:00', '2024-01-15 10:00:00', 1, 'ANNROT90'),
  (401, 36, '2024-01-15 10:01:00', '2024-01-15 10:01:00', 1, 'ANNUL001'),
  (402, 36, '2024-01-15 10:02:00', '2024-01-15 10:02:00', 1, 'ANNNOTE1'),
  (403, 36, '2024-01-15 10:03:00', '2024-01-15 10:03:00', 1, 'ANNIMG01'),
  (404, 36, '2024-01-15 10:04:00', '2024-01-15 10:04:00', 1, 'ANNDEL01');

INSERT INTO deletedItems VALUES (102, '2024-04-01 00:00:00'), (404, '2024-04-01 00:00:00');

-- Field values
INSERT INTO itemDataValues VALUES
  (1, 'Attention Is All You Need'),
  (2, 'The dominant sequence transduction models are based on complex recurrent or convolutional neural networks.'),
  (3, '2017-12-06 2017-12-06'),
  (4, 'Advances in Neural Information Processing Systems'),
  (5, '10.48550/arXiv.1706.03762'),
  (6, 'https://arxiv.org/abs/1706.03762'),
  (7, '5998-6008'),
  (8, '30'),
  (9, 'en'),
  (10, 'Citation Key: vaswani2017attention
PMID: 99887766
Custom Note: keep me'),
  (11, '基于注意力机制的神经机器翻译研究'),
  (12, '本文系统梳理了基于注意力机制的神经机器翻译方法。'),
  (13, '2023-05-00 May 2023'),
  (14, '计算机学报'),
  (15, 'zh-CN'),
  (16, 'Deleted Paper Should Not Appear'),
  (17, 'Group Library Paper'),
  (18, 'attention.pdf');

INSERT INTO itemData VALUES
  (100, 1, 1), (100, 2, 2), (100, 3, 3), (100, 5, 4), (100, 6, 5),
  (100, 7, 6), (100, 8, 7), (100, 9, 8), (100, 11, 9), (100, 12, 10),
  (101, 1, 11), (101, 2, 12), (101, 3, 13), (101, 4, 14), (101, 11, 15),
  (102, 1, 16),
  (103, 1, 17),
  (300, 1, 18);

-- Creators
INSERT INTO creators VALUES
  (1, 'Ashish', 'Vaswani', 0),
  (2, 'Isabelle', 'Guyon', 0),
  (3, '', 'Google Research', 1),
  (4, '知远', '林', 0),
  (5, '明', '张', 0);
INSERT INTO itemCreators VALUES
  (100, 1, 1, 0),
  (100, 2, 2, 1),
  (100, 3, 1, 2),
  (101, 4, 1, 0),
  (101, 5, 3, 1);

-- Collection memberships
INSERT INTO collectionItems VALUES (12, 100, 0), (11, 101, 0);

-- Tags + colors
INSERT INTO tags VALUES (1, 'Transformer'), (2, 'deep-learning'), (3, '机器翻译');
INSERT INTO itemTags VALUES (100, 1, 0), (100, 2, 1), (101, 3, 0);
INSERT INTO settings VALUES ('tagColors', '1', '[{"name":"Transformer","color":"#ff6666"},{"name":"机器翻译","color":"#2ea8e5"}]');

-- Notes
INSERT INTO itemNotes VALUES
  (200, 100, '<h1>Key Takeaways</h1><p><strong>Self-attention</strong> replaces recurrence.</p><ul><li>Multi-head</li></ul><script>alert(1)</script><a href="javascript:evil()">x</a>', 'Key Takeaways'),
  (201, NULL, '<p>Reading list for Q1</p>', 'Reading list');

-- Attachments
INSERT INTO itemAttachments VALUES
  (300, 100, 0, 'application/pdf', 'storage:attention.pdf'),
  (301, 100, 0, 'application/pdf', 'storage:../../etc/passwd'),
  (302, 101, 2, 'application/pdf', 'attachments:zh-paper.pdf');

-- Zotero 7 PDF annotations (page 1 is rotated 90 deg with CropBox [50 60 550 760])
INSERT INTO itemAnnotations VALUES
  (400, 300, 1, 'Alice', 'Scaled Dot-Product Attention', 'Core formula', '#ffd400', '2', '00001|000100|00001', '{"pageIndex":1,"rects":[[120,200,220,300]],"rotation":90}', 0),
  (401, 300, 5, 'Alice', 'Multi-Head Attention', 'Check dims', '#2ea8e5', '1', '00000|000050|00001', '{"pageIndex":0,"rects":[[72,680,260,700]]}', 0),
  (402, 300, 2, 'Alice', '', 'Compare with RNN complexity', '#5fb236', '1', '00000|000080|00001', '{"pageIndex":0,"rects":[[400,650,420,670]]}', 0),
  (403, 300, 3, 'Alice', '', 'Architecture diagram', '#ff6666', '1', '00000|000090|00001', '{"pageIndex":0,"rects":[[100,300,400,500]]}', 0),
  (404, 300, 1, 'Alice', 'Deleted highlight', '', '#ffd400', '1', '00000|000010|00001', '{"pageIndex":0,"rects":[[72,700,150,720]]}', 0);
`
	if _, err := db.Exec(seed); err != nil {
		t.Fatalf("seed zotero db: %v", err)
	}
}

func buildZoteroTestPDF() []byte {
	stream0 := "BT /F1 12 Tf 72 700 Td (Page 0 Attention) Tj ET\n"
	stream1 := "BT /F1 12 Tf 120 220 Td (Page 1 Rotated 90) Tj ET\n"
	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R 5 0 R] /Count 2 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [0 0 612 792] /Rotate 0 /Resources << /Font << /F1 7 0 R >> >> /Contents 4 0 R >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream0), stream0),
		"5 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [50 60 550 760] /Rotate 90 /Resources << /Font << /F1 7 0 R >> >> /Contents 6 0 R >>\nendobj\n",
		fmt.Sprintf("6 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream1), stream1),
		"7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = buf.Len()
		buf.WriteString(obj)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
