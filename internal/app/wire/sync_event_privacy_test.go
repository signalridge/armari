package wire

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/event"
)

// A sync cycle that imported papers, or an attachment download, must not send
// remote viewers an ID-less public paper event: the change may be about
// private papers only (M-R-09). Imports stay local-only, downloads name their
// paper so the bus classifies it.
func TestSyncPaperEventsNeverLeakPrivateChanges(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i, row := range []struct {
			id      string
			private int
		}{{"pub", 0}, {"priv", 1}} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
				VALUES (?, ?, 'ok', 'article', 'T', 2024, ?, ?, 1000, 1000)`,
				row.id, i+1, "k"+row.id, row.private); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 1, 1, 'remote', 1000)`,
				"att-"+row.id, row.id, "p/"+row.id+".pdf", "sha"+row.id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The background creator repair reads c.Events; stop it before the test
	// swaps the bus so the replacement cannot race with that goroutine.
	c.stopCreatorNormalization()
	view := c.Events.Scoped("lib-test")
	view.SetPrivacyClassifier(c.classifyEventPrivacy)
	c.Events = view
	sub := c.Events.Subscribe(16)
	defer sub.Close()
	next := func() event.Envelope {
		t.Helper()
		select {
		case env := <-sub.C():
			return env
		case <-time.After(3 * time.Second):
			t.Fatal("no event")
			return event.Envelope{}
		}
	}

	c.publishSyncImported(nil)
	if env := next(); env.Domain != event.DomainPaper || !env.Private || len(env.IDs) != 0 {
		t.Fatalf("sync import event without ids = %+v, want a local-only ID-less paper event", env)
	}
	// An imported update to a public paper must reach remote viewers even when
	// its updated_at is older than the local maximum (the watermark would miss it).
	c.publishSyncImported([]string{"pub"})
	if env := next(); env.Private || len(env.IDs) != 1 || env.IDs[0] != "pub" {
		t.Fatalf("public import event = %+v, want public naming pub", env)
	}
	c.publishSyncImported([]string{"priv"})
	if env := next(); !env.Private {
		t.Fatalf("private import event reached remote callers: %+v", env)
	}

	c.publishAttachmentChanged(ctx, "att-priv")
	if env := next(); !env.Private {
		t.Fatalf("private paper's attachment download event reached remote callers: %+v", env)
	}
	c.publishAttachmentChanged(ctx, "att-pub")
	if env := next(); env.Private || len(env.IDs) != 1 || env.IDs[0] != "pub" {
		t.Fatalf("public paper's attachment download event = %+v, want public with the paper id", env)
	}
	c.publishAttachmentChanged(ctx, "att-unknown")
	if env := next(); !env.Private {
		t.Fatalf("unresolvable attachment must stay local-only: %+v", env)
	}
}
