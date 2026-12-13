package wire

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// A parse job that runs while its file is still under the pending name (publish
// failed or the process died between commit and publish) publishes the verified
// copy itself and parses it, however old the pending file is.
func TestParseRecoversAPendingFileItself(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	libDir := t.TempDir()
	c, err := Open(ctx, nil, ContainerOptions{DataDir: t.TempDir(), LibraryDir: libDir, Secrets: secret.NewStore(secret.NewMemoryBackend())})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	rawPDF, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "pending_parse.pdf")
	if err := os.WriteFile(src, rawPDF, 0o600); err != nil {
		t.Fatal(err)
	}
	item := mustImportTestFileInternal(t, ctx, c, src)
	att, err := files.GetAttachment(ctx, c.DB, item.AttachmentID)
	if err != nil {
		t.Fatal(err)
	}
	abs, err := files.ResolvePath(*att, libDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `DELETE FROM river_job`)
		_, err := tx.ExecContext(ctx, `DELETE FROM sched_jobs WHERE paper_id = ?`, item.PaperID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(abs, abs+files.PendingSuffix); err != nil {
		t.Fatal(err)
	}

	// The pending copy is older than any wait one could pick: the parse still
	// verifies and publishes it itself instead of failing.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(abs+files.PendingSuffix, old, old); err != nil {
		t.Fatal(err)
	}
	args := pipeline.ParseBuiltinJobArgs{PaperID: item.PaperID, AttachmentID: att.ID, AttachmentSHA256: att.SHA256, Parser: "builtin"}
	res, err := sched.Enqueue(ctx, c.Sched, args, sched.JobMeta{PaperID: item.PaperID, DocKey: item.PaperID, DedupeKey: "parse-pending"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := runJobViaSched(t, ctx, c, res.Job.ID); v.State != "completed" {
		t.Fatalf("job state = %q (%s), want completed", v.State, v.LastError)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("the pending file was not published: %v", err)
	}
	var docs int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM parsed_docs WHERE attachment_id = ?`, att.ID).Scan(&docs)
	if docs == 0 {
		t.Fatal("no parsed doc after the pending file was published")
	}
}
