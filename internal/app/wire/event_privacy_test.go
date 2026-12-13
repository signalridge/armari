package wire

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
)

// Events about private papers and the jobs of private work are classified
// private (so remote callers never see them); public ones are not; anything
// that cannot be resolved counts as private (M-R-09).
func TestClassifyEventPrivacy(t *testing.T) {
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
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	jobID := func(args any, paper string) string {
		t.Helper()
		var id int64
		switch a := args.(type) {
		case pipeline.IdentifyJobArgs:
			res, err := sched.Enqueue(ctx, c.Sched, a, sched.JobMeta{PaperID: paper}, nil)
			if err != nil {
				t.Fatalf("enqueue identify: %v", err)
			}
			id = res.Job.ID
		case pipeline.ImportZoteroJobArgs:
			res, err := sched.Enqueue(ctx, c.Sched, a, sched.JobMeta{}, nil)
			if err != nil {
				t.Fatalf("enqueue import: %v", err)
			}
			id = res.Job.ID
		}
		return fmt.Sprintf("river:%d", id)
	}
	pubJob := jobID(pipeline.IdentifyJobArgs{PaperID: "pub"}, "pub")
	privJob := jobID(pipeline.IdentifyJobArgs{PaperID: "priv"}, "priv")
	privImport := jobID(pipeline.ImportZoteroJobArgs{Path: "x", Private: true}, "")
	pubImport := jobID(pipeline.ImportZoteroJobArgs{Path: "y"}, "")

	got := c.classifyEventPrivacy(event.DomainPaper, []string{"pub", "priv", "gone"})
	if got["pub"] || !got["priv"] || !got["gone"] {
		t.Fatalf("paper classification = %v, want priv and unresolvable 'gone' private, pub public", got)
	}
	got = c.classifyEventPrivacy(event.DomainJob, []string{pubJob, privJob, privImport, pubImport, "river:99999", "queue", "paper:priv", "paper:pub"})
	want := map[string]bool{privJob: true, privImport: true, "river:99999": true, "paper:priv": true}
	for _, id := range []string{pubJob, privJob, privImport, pubImport, "river:99999", "queue", "paper:priv", "paper:pub"} {
		if got[id] != want[id] {
			t.Errorf("job classification of %q = %v, want %v (all: %v)", id, got[id], want[id], got)
		}
	}
}

// A job-less progress batch (a paper-level cancel or retry, a progress
// callback) still reaches the bus with its subjects, so private work can be
// recognised instead of falling back to an unclassified public tick.
func TestProgressEventCarriesSubjects(t *testing.T) {
	ev := schedBatchToModelProgress(sched.ProgressBatchEvent{
		Type:     "batch",
		JobIDs:   []string{"river:9", "paper:p1"},
		PaperIDs: []string{"p1"},
	})
	want := map[string]bool{"river:9": true, "paper:p1": true}
	for _, s := range ev.Subjects {
		delete(want, s)
	}
	if len(want) != 0 || ev.Job != nil {
		t.Fatalf("Subjects = %v, missing %v", ev.Subjects, want)
	}
}

// A bulk retry of more than 64 jobs (the bus keeps at most 64 ids per
// envelope) is still classified by its jobs: only private work sends nothing
// remote, and a mix with a public job sends exactly one ID-less public tick.
func TestLargeBulkJobBatchesStayPrivateWhenAllJobsArePrivate(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	// One identify job per paper: private papers' jobs are private.
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		for i := 0; i <= 90; i++ {
			private := 1
			if i == 90 {
				private = 0
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, year, citation_key, private, added_at, updated_at)
				VALUES (?, ?, 'ok', 'article', 'T', 2024, ?, ?, 1000, 1000)`,
				fmt.Sprintf("bulk-%d", i), i+1, fmt.Sprintf("kbulk%d", i), private); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	enqueue := func(paper string) string {
		res, err := sched.Enqueue(ctx, c.Sched, pipeline.IdentifyJobArgs{PaperID: paper}, sched.JobMeta{PaperID: paper}, nil)
		if err != nil {
			t.Fatalf("enqueue %s: %v", paper, err)
		}
		return fmt.Sprintf("river:%d", res.Job.ID)
	}
	var privJobs []string
	for i := 0; i < 90; i++ {
		privJobs = append(privJobs, enqueue(fmt.Sprintf("bulk-%d", i)))
	}
	pubJob := enqueue("bulk-90")
	seen := map[string]bool{pubJob: true}
	for _, id := range privJobs {
		seen[id] = true
	}
	if len(seen) != 91 {
		t.Fatalf("expected 91 distinct jobs, got %d (enqueue deduplicated some)", len(seen))
	}

	// The classifier lives on a library-scoped view of the bus.
	view := c.Events.Scoped("lib-test")
	view.SetPrivacyClassifier(c.classifyEventPrivacy)
	sub := c.Events.Subscribe(16)
	defer sub.Close()
	drain := func() (public, private int) {
		for {
			select {
			case env := <-sub.C():
				if env.Domain != event.DomainJob {
					continue
				}
				if env.Private {
					private++
				} else {
					public++
				}
			default:
				return
			}
		}
	}

	ev := schedBatchToModelProgress(sched.ProgressBatchEvent{Type: "batch", JobIDs: privJobs})
	view.PublishAbout(event.DomainJob, ev.Subjects)
	if pub, priv := drain(); pub != 0 || priv != 1 {
		t.Fatalf("90 private jobs: public=%d private=%d, want 0 public and 1 private envelope", pub, priv)
	}

	ev = schedBatchToModelProgress(sched.ProgressBatchEvent{Type: "batch", JobIDs: append(append([]string(nil), privJobs...), pubJob)})
	view.PublishAbout(event.DomainJob, ev.Subjects)
	if pub, priv := drain(); pub != 1 || priv != 0 {
		t.Fatalf("90 private + 1 public: public=%d private=%d, want exactly one ID-less public tick", pub, priv)
	}
}
