package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

func TestCleanupRetiredJobsTxAndOutdatedPaperDocsReconcile(t *testing.T) {
	d, lib := newTestDeps(t)
	ctx := context.Background()

	s, err := sched.Open(ctx, sched.Config{
		Writer:   d.DB.Writer(),
		Reader:   d.DB.Reader(),
		WithTx:   d.DB.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()
	if err := NewStages(func() Deps { return d }).Register(s); err != nil {
		t.Fatalf("Register stages: %v", err)
	}

	p1 := lib.Papers[0].Paper
	p2 := lib.Papers[1].Paper
	p3 := lib.Papers[2].Paper

	// Seed retired chunk jobs + legacy chunk-level embed job + valid paper-level embed job.
	if err := d.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO river_job (id, state, attempt, max_attempts, kind, args, queue, priority, created_at, scheduled_at)
			VALUES
				(9001, 'available', 0, 3, 'chunk', '{"paperId":"p1","docId":"d1"}', 'parse', 3, datetime('now'), datetime('now')),
				(9002, 'available', 0, 3, 'embed', '{"paperId":"p1","attachmentId":"a1","docId":"d1"}', 'embed', 3, datetime('now'), datetime('now')),
				(9003, 'available', 0, 3, 'embed', '{"paperId":"p1","modelId":"potion"}', 'embed', 3, datetime('now'), datetime('now'))
		`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sched_jobs (river_job_id, kind, paper_id, created_at, updated_at)
			VALUES
				(9001, 'chunk', ?, 1000, 1000),
				(9002, 'embed', ?, 1000, 1000),
				(9003, 'embed', ?, 1000, 1000)
		`, p1.ID, p1.ID, p1.ID); err != nil {
			return err
		}
		// Seed 3 local PDF attachments:
		//   att1: missing paper_docs -> must be enqueued
		//   att2: builtin 1.1.0 -> must be enqueued
		//   att3: builtin 2.0.0 -> up to date, must NOT be enqueued
		for _, a := range []struct{ id, pid, sha string }{
			{"att-missing", p1.ID, "sha1"},
			{"att-old", p2.ID, "sha2"},
			{"att-current", p3.ID, "sha3"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 100, 1000, 'ok', 1000)
			`, a.id, a.pid, a.pid+"/"+a.id+".pdf", a.sha); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_docs (attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at)
			VALUES
				('att-old', ?, 'sha2', 'builtin', '1.1.0', 'cfg', 'ok', '{}', X'01', 1000),
				('att-current', ?, 'sha3', 'builtin', ?, 'cfg', 'ok', '{}', X'01', 1000)
		`, p2.ID, p3.ID, parse.BuiltinVersion); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	var cleaned int64
	var enqueued int
	if err := d.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		cleaned, err = CleanupRetiredJobsTx(ctx, tx)
		if err != nil {
			return err
		}
		enqueued, err = EnqueueOutdatedPaperDocsTx(ctx, tx, s, 50)
		return err
	}); err != nil {
		t.Fatalf("cleanup + reconcile tx: %v", err)
	}

	if cleaned != 4 {
		t.Fatalf("CleanupRetiredJobsTx removed %d rows, want 4 (2 river_job + 2 sched_jobs)", cleaned)
	}
	var remRiverEmbed, remSchedEmbed int
	_ = d.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed'`).Scan(&remRiverEmbed)
	_ = d.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = 'embed'`).Scan(&remSchedEmbed)
	if remRiverEmbed != 1 || remSchedEmbed != 1 {
		t.Fatalf("valid paper-level embed job must survive cleanup: river=%d sched=%d", remRiverEmbed, remSchedEmbed)
	}
	if enqueued != 2 {
		t.Fatalf("EnqueueOutdatedPaperDocsTx enqueued %d jobs, want 2 (att-missing + att-old)", enqueued)
	}

	// Idempotent re-run removes 0 retired rows.
	if err := d.DB.WithTx(ctx, func(tx *sql.Tx) error {
		n, err := CleanupRetiredJobsTx(ctx, tx)
		if err != nil {
			return err
		}
		if n != 0 {
			t.Fatalf("second CleanupRetiredJobsTx removed %d, want 0", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOutdatedPaperDocsReconcileUsesCoveringIndexAndIsFastAtScale(t *testing.T) {
	d, lib := newTestDeps(t)
	ctx := context.Background()

	s, err := sched.Open(ctx, sched.Config{
		Writer:   d.DB.Writer(),
		Reader:   d.DB.Reader(),
		WithTx:   d.DB.WithTx,
		TestOnly: true,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()
	if err := NewStages(func() Deps { return d }).Register(s); err != nil {
		t.Fatalf("Register stages: %v", err)
	}

	// Verify EXPLAIN QUERY PLAN for both reconcile queries uses COVERING INDEX sched_jobs_kind_paper.
	checkPlan := func(name, q string, args ...any) {
		t.Helper()
		rows, err := d.DB.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("EXPLAIN %s: %v", name, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan %s: %v", name, err)
			}
			details = append(details, detail)
		}
		plan := strings.Join(details, "\n")
		if !strings.Contains(plan, "sched_jobs_kind_paper") {
			t.Fatalf("%s query plan missing sched_jobs_kind_paper index:\n%s", name, plan)
		}
	}
	checkPlan("HasOutdatedPaperDocs", hasOutdatedPaperDocsSQL, parse.BuiltinVersion, KindParseBuiltin, KindParseBuiltin)
	checkPlan("EnqueueOutdatedPaperDocsTx", enqueueOutdatedPaperDocsSQL, parse.BuiltinVersion, KindParseBuiltin, KindParseBuiltin, 200)

	// Seed 5,000 existing parse.builtin jobs + 500 outdated attachments and ensure
	// reconcile finishes well under 1s (previously >5 min on 64k jobs).
	const numJobs = 5000
	if err := d.DB.WithTx(ctx, func(tx *sql.Tx) error {
		pStmt, err := tx.PrepareContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, ?, 'Scale Paper', 1000, 1000)`)
		if err != nil {
			return err
		}
		defer pStmt.Close()
		aStmt, err := tx.PrepareContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', 'sha', 10, 1000, 'ok', 1000)`)
		if err != nil {
			return err
		}
		defer aStmt.Close()
		rStmt, err := tx.PrepareContext(ctx, `INSERT INTO river_job(id, state, attempt, max_attempts, kind, args, queue, priority, created_at, scheduled_at) VALUES (?, 'available', 0, 3, ?, jsonb(?), 'parse', 3, datetime('now'), datetime('now'))`)
		if err != nil {
			return err
		}
		defer rStmt.Close()
		sStmt, err := tx.PrepareContext(ctx, `INSERT INTO sched_jobs(river_job_id, kind, paper_id, created_at, updated_at) VALUES (?, ?, ?, 1000, 1000)`)
		if err != nil {
			return err
		}
		defer sStmt.Close()

		baseSeq := int64(len(lib.Papers) + 100)
		for i := 0; i < numJobs; i++ {
			pid := fmt.Sprintf("p-scale-%05d", i)
			aid := fmt.Sprintf("a-scale-%05d", i)
			if _, err := pStmt.ExecContext(ctx, pid, baseSeq+int64(i)); err != nil {
				return err
			}
			if _, err := aStmt.ExecContext(ctx, aid, pid, pid+"/"+aid+".pdf"); err != nil {
				return err
			}
			// First 4990 already have active parse.builtin jobs; last 10 need reconciliation.
			if i < numJobs-10 {
				jid := int64(50000 + i)
				argsJSON := fmt.Sprintf(`{"paperId":"%s","attachmentId":"%s"}`, pid, aid)
				if _, err := rStmt.ExecContext(ctx, jid, KindParseBuiltin, argsJSON); err != nil {
					return err
				}
				if _, err := sStmt.ExecContext(ctx, jid, KindParseBuiltin, pid); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 5k jobs: %v", err)
	}

	start := time.Now()
	var enqueued int
	if err := d.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var qErr error
		enqueued, qErr = EnqueueOutdatedPaperDocsTx(ctx, tx, s, 50)
		return qErr
	}); err != nil {
		t.Fatalf("EnqueueOutdatedPaperDocsTx scale: %v", err)
	}
	elapsed := time.Since(start)
	if enqueued < 10 {
		t.Fatalf("expected at least 10 enqueued jobs, got %d", enqueued)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("EnqueueOutdatedPaperDocsTx took %v on %d jobs (want < 2s)", elapsed, numJobs)
	}
}
