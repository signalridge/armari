package ops

import (
	"context"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

// Sync downloads and conflict resolutions publish paper events that name their
// papers (so private ones classify away from remote callers) and never fall
// back to an ID-less public event (M-R-09).
func TestSyncPaperEventsNameTheirPapersAndStayLocalWhenUnknown(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
		 VALUES ('p1', 1, 'ok', 'article', 'T', 2024, 'k1', 0, 1000, 1000)`,
		`INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		 VALUES ('a1', 'p1', 'main', 'managed', 'p/a1.pdf', 'application/pdf', 'sha1', 1, 1, 'remote', 1000)`,
		`INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
		 VALUES ('p2', 2, 'ok', 'article', 'T', 2024, 'k2', 1, 1000, 1000)`,
		`INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		 VALUES ('a2', 'p2', 'main', 'managed', 'p/a2.pdf', 'application/pdf', 'sha2', 1, 1, 'remote', 1000)`,
		`INSERT INTO notes (id, paper_id, body_md, created_at, updated_at) VALUES ('n2', 'p2', 'x', 1, 1)`,
		`INSERT INTO remotes (id, kind, url, enabled, created_at) VALUES ('r1', 'git', 'https://example.invalid/x.git', 1, 1000)`,
		`INSERT INTO sync_conflicts (remote_id, entity, entity_id, discarded_from, created_at) VALUES ('r1', 'paper', 'p1', 'remote', 1000)`,
		`INSERT INTO sync_conflicts (remote_id, entity, entity_id, discarded_from, created_at) VALUES ('r1', 'collection', 'c1', 'remote', 1000)`,
		`INSERT INTO sync_conflicts (remote_id, entity, entity_id, discarded_from, created_at) VALUES ('r1', 'note', 'n2', 'remote', 1000)`,
	} {
		if _, err := db.Writer().ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	bus := event.NewBus(event.Options{}).Scoped("lib-test")
	bus.SetPrivacyClassifier(func(_ event.Domain, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range ids {
			if id == "p2" {
				out[id] = true
			}
		}
		return out
	})
	sub := bus.Subscribe(16)
	defer sub.Close()
	deps := SyncDeps{CommonDeps: CommonDeps{DB: db, Events: bus}}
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

	deps.publishAttachmentPapers(ctx, []string{"a1"})
	if env := next(); env.Private || len(env.IDs) != 1 || env.IDs[0] != "p1" {
		t.Fatalf("attachment download event = %+v, want public naming p1", env)
	}
	deps.publishAttachmentPapers(ctx, []string{"missing"})
	if env := next(); !env.Private {
		t.Fatalf("unresolvable attachment event must be local-only: %+v", env)
	}
	if got := deps.conflictPaperID(ctx, 1); got != "p1" {
		t.Fatalf("conflictPaperID(paper conflict) = %q, want p1", got)
	}
	if got := deps.conflictPaperID(ctx, 2); got != "" {
		t.Fatalf("conflictPaperID(collection conflict) = %q, want empty", got)
	}
	if got := deps.conflictPaperID(ctx, 3); got != "p2" {
		t.Fatalf("conflictPaperID(note conflict) = %q, want p2", got)
	}
	deps.publishSyncPaperChange(deps.conflictPaperID(ctx, 3))
	if env := next(); !env.Private {
		t.Fatalf("private paper's note conflict event reached remote callers: %+v", env)
	}
	deps.publishAttachmentPapers(ctx, []string{"a2"})
	if env := next(); !env.Private {
		t.Fatalf("private paper's attachment download event reached remote callers: %+v", env)
	}
	deps.publishSyncPaperChange(deps.conflictPaperID(ctx, 2))
	if env := next(); !env.Private {
		t.Fatalf("non-paper conflict event must be local-only: %+v", env)
	}
}
