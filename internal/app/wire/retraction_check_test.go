package wire_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/retraction"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// retractionTransport answers Crossref and OpenAlex lookups from the recorded
// fixtures of the retraction package and counts the requests per DOI.
type retractionTransport struct {
	t        *testing.T
	mu       sync.Mutex
	hits     map[string]int
	override map[string]string // DOI -> Crossref fixture name
}

func (rt *retractionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	doi, fixture := "", ""
	switch req.URL.Host {
	case "api.crossref.org":
		doi = strings.TrimPrefix(req.URL.Path, "/works/")
		fixture = map[string]string{
			"10.1021/am300292v":            "crossref_retracted.json",
			"10.1088/1361-6595/aaebdb":     "crossref_corrected.json",
			"10.1038/s41467-024-44824-z":   "crossref_clean.json",
			"10.1371/journal.pone.0085625": "crossref_concern.json",
		}[doi]
		rt.mu.Lock()
		if f, ok := rt.override[doi]; ok {
			fixture = f
		}
		rt.mu.Unlock()
	case "api.openalex.org":
		doi = strings.TrimPrefix(req.URL.Path, "/works/https://doi.org/")
		fixture = map[string]string{
			"10.1021/am300292v":          "openalex_retracted.json",
			"10.1038/s41467-024-44824-z": "openalex_clean.json",
		}[doi]
		rt.mu.Lock()
		if f, ok := rt.override["oa:"+doi]; ok {
			fixture = f
		}
		rt.mu.Unlock()
	default:
		rt.t.Errorf("unexpected host %s", req.URL.Host)
	}
	rt.mu.Lock()
	rt.hits[doi]++
	rt.mu.Unlock()
	status, body := http.StatusOK, ""
	if fixture == "" {
		status, body = http.StatusOK, `{"id":"https://openalex.org/W1","is_retracted":false}`
		if req.URL.Host == "api.crossref.org" {
			status, body = http.StatusNotFound, `{"status":"failed"}`
		}
	} else {
		b, err := os.ReadFile(filepath.Join("..", "..", "domain", "retraction", "testdata", fixture))
		if err != nil {
			rt.t.Fatalf("fixture %s: %v", fixture, err)
		}
		body = string(b)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (rt *retractionTransport) total() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	n := 0
	for _, v := range rt.hits {
		n += v
	}
	return n
}

func (rt *retractionTransport) hitsFor(doi string) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.hits[doi]
}

func newRetractionContainer(t *testing.T, rt http.RoundTripper) (*wire.Container, <-chan struct{}) {
	t.Helper()
	ctx := testContext(t)
	dataDir := t.TempDir()
	libDir := t.TempDir()
	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	binding, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Retraction Lib",
		DBPath:        filepath.Join(dataDir, "armari.db"),
		AttachmentDir: libDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		Config:        cfgMgr,
		Device:        devStore,
		LibraryID:     binding.ID,
		HTTPTransport: rt,
		Callbacks:     wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	return c, wake.ch
}

func runRetractionSweep(t *testing.T, ctx context.Context, c *wire.Container, wake <-chan struct{}, force bool) {
	t.Helper()
	var id int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.RetractionCheckJobArgs{Force: force}, sched.JobMeta{DocKey: "maintenance:retraction_check"}, nil)
		if err != nil {
			return err
		}
		id = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "retraction sweep", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, id)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})
	waitUntil(t, ctx, wake, "retraction jobs terminal", func() (bool, error) {
		var active int
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM river_job WHERE kind = 'retraction_check' AND state IN ('available','pending','running','retryable','scheduled')`).Scan(&active)
		return active == 0, err
	})
}

func TestRetractionCheckSweepRecordsStatusAndHonoursPrivacy(t *testing.T) {
	ctx := testContext(t)
	rt := &retractionTransport{t: t, hits: map[string]int{}, override: map[string]string{}}
	c, wake := newRetractionContainer(t, rt)

	mk := func(title, doi string, private bool) string {
		p := model.Paper{Status: model.StatusOK, Type: "article", Title: title, DOI: doi, Private: private}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	idRetracted := mk("Retracted Paper", "10.1021/am300292v", false)
	idCorrected := mk("Corrected Paper", "10.1088/1361-6595/aaebdb", false)
	idClean := mk("Clean Paper", "10.1038/s41467-024-44824-z", false)
	idPrivate := mk("Private Paper", "10.1371/journal.pone.0085625", true)
	idNoDOI := mk("No DOI Paper", "", false)

	cleanBefore, err := c.Library.GetPaper(ctx, idClean)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	runRetractionSweep(t, ctx, c, wake, false)

	if rt.hitsFor("10.1371/journal.pone.0085625") != 0 {
		t.Fatalf("a private paper must never be looked up")
	}
	for id, status := range map[string]string{idRetracted: retraction.StatusRetracted, idCorrected: retraction.StatusCorrected} {
		p, err := c.Library.GetPaper(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		res, ok := retraction.ParseExtra(p.Extra)
		if !ok || res.Status != status || res.DOI != p.DOI {
			t.Fatalf("paper %s: retraction = %+v ok=%v, want status %s for its DOI", id, res, ok, status)
		}
	}
	// A clean result stores nothing, so the first check leaves the paper untouched.
	clean, err := c.Library.GetPaper(ctx, idClean)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := retraction.ParseExtra(clean.Extra); ok {
		t.Fatalf("a clean paper must carry no stored result")
	}
	if clean.UpdatedAt != cleanBefore.UpdatedAt {
		t.Fatalf("first check touched the paper: updated_at %d->%d", cleanBefore.UpdatedAt, clean.UpdatedAt)
	}
	for _, id := range []string{idRetracted, idCorrected, idClean} {
		if _, ok, err := pipeline.LastRetractionCheckAt(ctx, c.DB, id); err != nil || !ok {
			t.Fatalf("paper %s: no check watermark (ok=%v err=%v)", id, ok, err)
		}
	}
	for _, id := range []string{idPrivate, idNoDOI} {
		p, err := c.Library.GetPaper(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := retraction.ParseExtra(p.Extra); ok {
			t.Fatalf("paper %s must not carry a retraction result", id)
		}
	}

	// The ops surface exposes the typed view on detail and list.
	reg, caller := newTestOpRegistry(t, ctx, c)
	got := invokeTestOp[ops.PaperGetIn, ops.PaperGetOut](t, ctx, reg, caller, "paper.get", ops.PaperGetIn{Selector: op.Selector{ID: idRetracted}})
	if got.Retraction == nil || got.Retraction.Status != retraction.StatusRetracted {
		t.Fatalf("paper.get retraction = %+v", got.Retraction)
	}
	if len(got.Retraction.NoticeDOIs) == 0 || !strings.HasPrefix(got.Retraction.NoticeURL, "https://doi.org/10.") {
		t.Fatalf("paper.get must link the notice DOI: %+v", got.Retraction)
	}
	list := invokeTestOp[ops.PaperListIn, op.PageResult[ops.PaperSummaryView]](t, ctx, reg, caller, "paper.list", ops.PaperListIn{})
	seen := map[string]string{}
	for _, it := range list.Data {
		if it.Retraction != nil {
			seen[it.ID] = it.Retraction.Status
		}
	}
	if seen[idRetracted] != retraction.StatusRetracted || seen[idCorrected] != retraction.StatusCorrected || len(seen) != 2 {
		t.Fatalf("paper.list retraction views = %v", seen)
	}

	// A second sweep inside the recheck interval makes no request.
	before := rt.total()
	runRetractionSweep(t, ctx, c, wake, false)
	if rt.total() != before {
		t.Fatalf("recheck within the interval sent %d requests", rt.total()-before)
	}

	// Once due, a changed upstream outcome is picked up (retraction withdrawn upstream).
	rt.mu.Lock()
	rt.override["10.1021/am300292v"] = "crossref_clean.json"
	rt.override["oa:10.1021/am300292v"] = "openalex_clean.json"
	rt.mu.Unlock()
	if _, err := c.DB.Writer().ExecContext(ctx, `UPDATE retraction_checks SET checked_at = 1`); err != nil {
		t.Fatal(err)
	}
	runRetractionSweep(t, ctx, c, wake, false)
	if rt.total() == before {
		t.Fatalf("a due paper must be looked up again")
	}
	p, err := c.Library.GetPaper(ctx, idRetracted)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := retraction.ParseExtra(p.Extra); ok {
		t.Fatalf("a withdrawn retraction must be cleared")
	}

	// A changed DOI hides the old result at once and is rechecked without waiting
	// for the interval; a cleared DOI drops the stored result at the next sweep.
	newDOI := "10.1038/s41467-024-44824-z"
	if _, err := c.Library.UpdatePaper(ctx, idCorrected, library.PaperUpdate{DOI: &newDOI}); err != nil {
		t.Fatal(err)
	}
	got = invokeTestOp[ops.PaperGetIn, ops.PaperGetOut](t, ctx, reg, caller, "paper.get", ops.PaperGetIn{Selector: op.Selector{ID: idCorrected}})
	if got.Retraction != nil {
		t.Fatalf("a result computed for another DOI must be hidden: %+v", got.Retraction)
	}
	hitsNew := rt.hitsFor(newDOI)
	runRetractionSweep(t, ctx, c, wake, false)
	if rt.hitsFor(newDOI) == hitsNew {
		t.Fatalf("a changed DOI must be rechecked at the next sweep")
	}
	p, err = c.Library.GetPaper(ctx, idCorrected)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := retraction.ParseExtra(p.Extra); ok {
		t.Fatalf("the stale result of the old DOI must be cleared after the recheck")
	}

}

func TestRetractionClearedDOIDropsStoredResult(t *testing.T) {
	ctx := testContext(t)
	rt := &retractionTransport{t: t, hits: map[string]int{}, override: map[string]string{}}
	c, wake := newRetractionContainer(t, rt)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Retracted Paper", DOI: "10.1021/am300292v"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	runRetractionSweep(t, ctx, c, wake, false)
	got, _ := c.Library.GetPaper(ctx, p.ID)
	if _, ok := retraction.ParseExtra(got.Extra); !ok {
		t.Fatalf("expected a stored retraction")
	}
	empty := ""
	if _, err := c.Library.UpdatePaper(ctx, p.ID, library.PaperUpdate{DOI: &empty}); err != nil {
		t.Fatal(err)
	}
	before := rt.total()
	runRetractionSweep(t, ctx, c, wake, false)
	got, _ = c.Library.GetPaper(ctx, p.ID)
	if _, ok := retraction.ParseExtra(got.Extra); ok {
		t.Fatalf("clearing the DOI must clear the stored result")
	}
	if rt.total() != before {
		t.Fatalf("a paper without DOI must not be looked up")
	}
}

func TestRetractionCheckSendsNothingWhenOffline(t *testing.T) {
	ctx := testContext(t)
	rt := &retractionTransport{t: t, hits: map[string]int{}, override: map[string]string{}}
	c, wake := newRetractionContainer(t, rt)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Offline Paper", DOI: "10.1021/am300292v"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	runRetractionSweep(t, ctx, c, wake, true)
	if n := rt.total(); n != 0 {
		t.Fatalf("offline mode sent %d requests", n)
	}
	got, err := c.Library.GetPaper(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := retraction.ParseExtra(got.Extra); ok {
		t.Fatalf("offline sweep must not record a result")
	}
}
