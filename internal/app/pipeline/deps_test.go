package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/testkit"
)

// fakeHost is a minimal pipeline.Host for exercising stages without app/wire.
type fakeHost struct{ libDir string }

func (h fakeHost) LibraryDir(context.Context) (string, error) { return h.libDir, nil }
func (fakeHost) Notifier() library.Notifier                   { return nil }
func (fakeHost) SearcherInstance() *search.Searcher           { return nil }
func (fakeHost) VecIndex() *vindex.Flat                       { return nil }
func (fakeHost) EmbedModelID() string                         { return "" }
func (fakeHost) EnqueueEmbedTx(context.Context, *sql.Tx, EmbedJobArgs, int) error {
	return nil
}
func (fakeHost) BackgroundEmbedPriority() int { return 3 }
func (fakeHost) KnownEmbedSpecsTx(context.Context, *sql.Tx) []embed.ModelSpec {
	return nil
}
func (fakeHost) LLM() (llm.LLM, string)                                  { return nil, "" }
func (fakeHost) BuildScrapers(context.Context) []scrape.Scraper          { return nil }
func (fakeHost) LibraryFilenameTemplate(context.Context) (string, error) { return "{title}", nil }
func (fakeHost) RetractionChecker() *retraction.Checker                  { return nil }
func (fakeHost) Logger() *slog.Logger                                    { return slog.Default() }

func newTestDeps(t *testing.T) (Deps, *testkit.SeededLibrary) {
	t.Helper()
	lib := testkit.NewLibrary(t, testkit.LibraryConfig{NumPapers: 3})
	return Deps{
		DB:      lib.DB,
		Library: lib.Library,
		Host:    fakeHost{libDir: lib.LibraryDir},
	}, lib
}

func TestDepsComputeRefRematchDiffsRunsAgainstRealLibrary(t *testing.T) {
	d, _ := newTestDeps(t)
	stats, diffs, err := d.ComputeRefRematchDiffs(context.Background())
	if err != nil {
		t.Fatalf("ComputeRefRematchDiffs: %v", err)
	}
	if len(diffs) != 0 || stats.Total != 0 {
		t.Fatalf("expected no references to rematch, got stats=%+v diffs=%d", stats, len(diffs))
	}
}

func TestDepsResolvePaperPDFReportsMissingAttachment(t *testing.T) {
	d, lib := newTestDeps(t)
	paper, err := d.Library.GetPaper(context.Background(), lib.Papers[0].Paper.ID)
	if err != nil {
		t.Fatalf("GetPaper: %v", err)
	}
	paper.Attachments = nil
	if _, _, err := d.resolvePaperPDF(context.Background(), paper, ""); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("resolvePaperPDF without attachments = %v, want files.ErrNotFound", err)
	}
}

type stubBlockingParser struct {
	called chan struct{}
}

func (p stubBlockingParser) Name() string                            { return "builtin" }
func (p stubBlockingParser) Version(context.Context) (string, error) { return "test", nil }
func (p stubBlockingParser) ConfigHash() string                      { return "test" }
func (p stubBlockingParser) Capabilities() parse.Capabilities        { return parse.Capabilities{} }
func (p stubBlockingParser) Available(context.Context) bool          { return true }
func (p stubBlockingParser) Parse(_ context.Context, _ string) (*parse.Result, error) {
	if p.called != nil {
		close(p.called)
	}
	return nil, errors.New("stop after reaching parser")
}

func TestParseStageRespectsLibraryRootLock(t *testing.T) {
	d, lib := newTestDeps(t)
	paper := lib.Papers[0].Paper
	attRel := "papers/01/" + paper.ID + "/main.pdf"
	attAbs := filepath.Join(lib.LibraryDir, filepath.FromSlash(attRel))
	if err := os.MkdirAll(filepath.Dir(attAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attAbs, []byte("%PDF-1.4\n% test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attID := "att-root-lock-test"
	if err := d.DB.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', 'deadbeef', 16, 1000, 'ok', 1000)
		`, attID, paper.ID, attRel)
		return err
	}); err != nil {
		t.Fatalf("seed attachment: %v", err)
	}

	called := make(chan struct{})
	unlock := d.DB.LockLibraryRoot()
	done := make(chan error, 1)
	job := &river.Job[ParseBuiltinJobArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Kind: KindParseBuiltin},
		Args:   ParseBuiltinJobArgs{PaperID: paper.ID, AttachmentID: attID, AttachmentSHA256: "deadbeef"},
	}
	go func() {
		done <- runParseWithParser(
			d,
			context.Background(),
			job,
			paper.ID,
			attID,
			1,
			stubBlockingParser{called: called},
			false,
			"",
			0,
		)
	}()

	select {
	case <-called:
		unlock()
		t.Fatal("runParseWithParser accessed library root while LockLibraryRoot was held")
	case err := <-done:
		unlock()
		t.Fatalf("runParseWithParser exited early while LockLibraryRoot was held: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	unlock()

	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("runParseWithParser did not run after LockLibraryRoot was released")
	}
	<-done
}
