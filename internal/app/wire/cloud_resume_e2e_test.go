package wire_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

// A cloud parse interrupted while polling (here: the user goes offline, so the
// privacy layer denies the poll) is deferred with its remote batch id stored.
// Run again once allowed, the same job polls that batch: one create, one
// upload, and the id is gone after the result was used.
func TestMinerUCloudPollDeniedDefersAndRerunResumesWithoutUploadingAgain(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true,
		withWorld(func(w *mineruWorld) { w.running = true }))
	ctx := testContext(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Cloud Resume Paper"}
	if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	att := attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	r.startLayoutJob(t, p.ID, att)

	until := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	polls := func() int {
		n := 0
		for _, q := range r.world.requests() {
			if q.Host == mineruAPIHost && q.Method == "GET" {
				n++
			}
		}
		return n
	}
	stored := func() int {
		var n int
		_ = r.c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_parse_jobs`).Scan(&n)
		return n
	}
	until("the upload and a first poll", func() bool { return r.world.count(mineruOSSHost) == 1 && polls() > 0 })
	if stored() != 1 {
		t.Fatalf("stored remote ids = %d, want 1 after the upload", stored())
	}

	setTestNetworkMode(t, ctx, r.c, device.NetworkOffline)
	var jobID int64
	until("the job to be deferred", func() bool {
		views, err := r.c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: p.ID, Limit: 50})
		if err != nil {
			return false
		}
		for _, v := range views {
			if m := wire.SchedViewToModel(v); m.Kind == model.JobParseLayout && m.Status != model.JobRunning && m.Status != model.JobFailed && m.Status != model.JobDone {
				jobID = v.ID
				return true
			}
		}
		return false
	})
	if stored() != 1 {
		t.Fatalf("the remote id must survive the pause, stored = %d", stored())
	}

	// A manual rerun while still offline is skipped (nothing may leave) and the
	// id stays for the next allowed run.
	if err := r.c.Sched.RetryJob(ctx, jobID); err != nil {
		t.Fatal(err)
	}
	if j := r.waitLayoutJob(t, p.ID, att); j.Status != model.JobSkipped {
		t.Fatalf("rerun while offline = %s %q, want skipped", j.Status, j.Error)
	}
	if stored() != 1 {
		t.Fatalf("the remote id must survive a skipped rerun, stored = %d", stored())
	}

	setTestNetworkMode(t, ctx, r.c, device.NetworkIdentifiersAndTitle)
	r.world.mu.Lock()
	r.world.running = false
	r.world.mu.Unlock()
	if err := r.c.Sched.RetryJob(ctx, jobID); err != nil {
		t.Fatal(err)
	}
	j := r.waitLayoutJob(t, p.ID, att)
	if j.Status != model.JobDone {
		t.Fatalf("job = %s %q, want done", j.Status, j.Error)
	}
	if creates, puts := r.creates(), r.world.count(mineruOSSHost); creates != 1 || puts != 1 {
		t.Fatalf("%d batch creates and %d uploads, want 1 and 1", creates, puts)
	}
	if r.parsedDocs(t) != 1 || stored() != 0 {
		t.Fatalf("parsed docs = %d, stored ids = %d, want 1 and 0", r.parsedDocs(t), stored())
	}
}
