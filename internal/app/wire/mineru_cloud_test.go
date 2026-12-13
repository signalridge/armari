package wire_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// mineruTestLayout is a small middle.json (layout.json of the result archive).
const mineruTestLayout = `{"_version_name":"2.1.0","pdf_info":[{"page_idx":0,"page_size":[612,792],"para_blocks":[
{"type":"title","level":1,"bbox":[72,60,540,96],"lines":[{"spans":[{"type":"text","content":"Cloud Parsed Paper"}]}]},
{"type":"text","bbox":[72,150,540,210],"lines":[{"spans":[{"type":"text","content":"Our method runs in the cloud and the body text is long enough to count as a real document."}]}]}]}]}`

const (
	mineruTestToken = "tok-LIVE-SECRET-xyz"
	mineruAPIHost   = "mineru.net"
	mineruOSSHost   = "oss-bucket.storage-example.test"
	mineruCDNHost   = "cdn.storage-example.test"
)

// mineruWorld stands in for the internet: every request reaches one TLS test
// server, but under its real host name, which the fake routes on and records.
// That way the privacy layer sees mineru.net and two other hosts, as in production.
type mineruWorld struct {
	srv *httptest.Server

	mu       sync.Mutex
	reqs     []mineruReq
	redirect string // when set, the CDN answers with a redirect to this URL
	layout   []byte
	running  bool // the poll answers "running" forever
	// createBody, when set, replaces the batch-create answer (an API error envelope).
	createBody string
	noLayout   bool // the result archive has no layout.json or content_list.json
	// afterCreate runs once the batch-create answer is built, before the client sees it.
	afterCreate func()
}

type mineruReq struct{ Host, Method, Path, Auth string }

func newMineruWorld(t *testing.T) *mineruWorld {
	t.Helper()
	w := &mineruWorld{}
	w.layout = []byte(mineruTestLayout)

	w.srv = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		host := r.Host
		switch {
		case host == mineruAPIHost && r.Method == http.MethodPost && r.URL.Path == "/api/v4/file-urls/batch":
			w.mu.Lock()
			hook := w.afterCreate
			w.mu.Unlock()
			if hook != nil {
				hook()
			}
			w.mu.Lock()
			body := w.createBody
			w.mu.Unlock()
			if body != "" {
				_, _ = rw.Write([]byte(body))
				return
			}
			_, _ = fmt.Fprintf(rw, `{"code":0,"msg":"ok","data":{"batch_id":"b-1","file_urls":["https://%s/upload/x?sig=S"]}}`, mineruOSSHost)
		case host == mineruAPIHost && r.Method == http.MethodGet && r.URL.Path == "/api/v4/extract-results/batch/b-1":
			w.mu.Lock()
			running := w.running
			w.mu.Unlock()
			if running {
				_, _ = rw.Write([]byte(`{"code":0,"msg":"ok","data":{"batch_id":"b-1","extract_result":[{"file_name":"paper.pdf","state":"running"}]}}`))
				return
			}
			_, _ = fmt.Fprintf(rw, `{"code":0,"msg":"ok","data":{"batch_id":"b-1","extract_result":[{"file_name":"paper.pdf","state":"done","full_zip_url":"https://%s/result.zip"}]}}`, mineruCDNHost)
		case host == mineruOSSHost && r.Method == http.MethodPut:
			rw.WriteHeader(http.StatusOK)
		case host == mineruCDNHost && r.URL.Path == "/result.zip":
			w.mu.Lock()
			redirect := w.redirect
			w.mu.Unlock()
			if redirect != "" {
				http.Redirect(rw, r, redirect, http.StatusFound)
				return
			}
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			name := "layout.json"
			w.mu.Lock()
			if w.noLayout {
				name = "full.md"
			}
			w.mu.Unlock()
			f, _ := zw.Create(name)
			_, _ = f.Write(w.layout)
			_ = zw.Close()
			_, _ = rw.Write(buf.Bytes())
		default:
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(w.srv.Close)
	return w
}

// RoundTrip sends the request to the fake under its original Host.
func (w *mineruWorld) RoundTrip(req *http.Request) (*http.Response, error) {
	w.mu.Lock()
	w.reqs = append(w.reqs, mineruReq{Host: req.URL.Hostname(), Method: req.Method, Path: req.URL.Path, Auth: req.Header.Get("Authorization")})
	w.mu.Unlock()
	out := req.Clone(req.Context())
	out.Host = req.URL.Host
	out.URL.Host = w.srv.Listener.Addr().String()
	return w.srv.Client().Transport.RoundTrip(out)
}

func (w *mineruWorld) requests() []mineruReq {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]mineruReq(nil), w.reqs...)
}

func (w *mineruWorld) count(host string) int {
	n := 0
	for _, r := range w.requests() {
		if r.Host == host {
			n++
		}
	}
	return n
}

type mineruRig struct {
	c     *wire.Container
	world *mineruWorld
	wake  <-chan struct{}
}

type rigOpt func(*wire.ContainerOptions, *mineruWorld)

func withJobTimeout(d time.Duration) rigOpt {
	return func(o *wire.ContainerOptions, _ *mineruWorld) { o.MinerUCloudJobTimeout = d }
}

func withWorld(f func(*mineruWorld)) rigOpt {
	return func(_ *wire.ContainerOptions, w *mineruWorld) { f(w) }
}

func newMineruRig(t *testing.T, mode device.NetworkMode, approve bool, opts ...rigOpt) *mineruRig {
	t.Helper()
	ctx := testContext(t)
	world := newMineruWorld(t)
	wake := newJobWakeHook()
	copts := wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: world,
		Callbacks:     wire.EventCallbacks{OnJobsProgress: wake.Callback},
	}
	for _, o := range opts {
		o(&copts, world)
	}
	c, err := wire.Open(ctx, nil, copts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	setTestNetworkMode(t, ctx, c, mode)
	if err := c.Secrets.Set(ctx, secret.SlotMinerUAPIToken, mineruTestToken); err != nil {
		t.Fatal(err)
	}
	applyTestConfig(t, ctx, c, map[string]any{
		"services.mineru.enabled": true,
		"services.mineru.mode":    "cloud",
	})
	if approve {
		approveTestOutbound(t, ctx, c, device.PurposeParse, parse.DefaultMinerUCloudURL)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	return &mineruRig{c: c, world: world, wake: wake.ch}
}

// runLayout imports the sample PDF into a new paper, enqueues the layout parse
// and waits for the job to end. It returns the job's final status.
func (r *mineruRig) runLayout(t *testing.T, private bool) (string, string) {
	t.Helper()
	j, _ := r.runLayoutJob(t, private)
	return j.Status, j.Error
}

// runLayoutJob is runLayout that returns the final job and the attachment it parsed.
func (r *mineruRig) runLayoutJob(t *testing.T, private bool) (model.Job, *model.Attachment) {
	t.Helper()
	ctx := testContext(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Cloud Parse Paper", Private: private}
	if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	att := attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	r.startLayoutJob(t, p.ID, att)
	return r.waitLayoutJob(t, p.ID, att), att
}

func (r *mineruRig) startLayoutJob(t *testing.T, paperID string, att *model.Attachment) {
	t.Helper()
	ctx := testContext(t)
	if _, err := sched.Enqueue(ctx, r.c.Sched, pipeline.ParseLayoutJobArgs{
		PaperID: paperID, AttachmentID: att.ID, AttachmentSHA256: att.SHA256, Parser: "layout",
	}, sched.JobMeta{PaperID: paperID, DocKey: paperID, DedupeKey: sched.DedupeKey(pipeline.KindParseLayout, att.ID, att.SHA256)}, nil); err != nil {
		t.Fatal(err)
	}
}

func (r *mineruRig) waitLayoutJob(t *testing.T, paperID string, _ *model.Attachment) model.Job {
	t.Helper()
	ctx := testContext(t)
	var j model.Job
	waitUntil(t, ctx, r.wake, "layout job to end", func() (bool, error) {
		views, err := r.c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Limit: 50})
		if err != nil {
			return false, err
		}
		for _, v := range views {
			if m := wire.SchedViewToModel(v); m.Kind == model.JobParseLayout {
				switch m.Status {
				case model.JobDone, model.JobSkipped, model.JobFailed:
					j = m
					return true, nil
				}
			}
		}
		return false, nil
	})
	return j
}

func (r *mineruRig) parsedDocs(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.c.DB.Reader().QueryRowContext(testContext(t), `SELECT COUNT(*) FROM parsed_docs WHERE parser = 'mineru' AND status = 'ok'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMinerUCloudEndToEndAuditsEveryHostAndKeepsTokenOnTheAPIOrigin(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	st, ok := r.c.ServiceMgr.Status(parse.ServiceMinerU)
	if !ok || st.Mode != parse.ServiceModeCloud || !st.Available || !st.Confirmed || st.URL != parse.DefaultMinerUCloudURL {
		t.Fatalf("status = %+v", st)
	}
	if got := len(r.world.requests()); got != 0 {
		t.Fatalf("configuring and probing sent %d requests, want 0", got)
	}

	if status, msg := r.runLayout(t, false); status != model.JobDone {
		t.Fatalf("job = %s %q, want done", status, msg)
	}
	if r.parsedDocs(t) != 1 {
		t.Fatal("no parsed mineru document was saved")
	}
	api, oss, cdn := r.world.count(mineruAPIHost), r.world.count(mineruOSSHost), r.world.count(mineruCDNHost)
	if api < 2 || oss != 1 || cdn != 1 {
		t.Fatalf("requests api=%d oss=%d cdn=%d", api, oss, cdn)
	}
	for _, q := range r.world.requests() {
		hasAuth := q.Auth != ""
		if (q.Host == mineruAPIHost) != hasAuth {
			t.Fatalf("request %+v: Authorization only belongs on the API origin", q)
		}
		if hasAuth && q.Auth != "Bearer "+mineruTestToken {
			t.Fatalf("request %+v carries the wrong credential", q)
		}
	}
}

func TestMinerUCloudOfflineSendsNothing(t *testing.T) {
	r := newMineruRig(t, device.NetworkOffline, true)
	if status, _ := r.runLayout(t, false); status != model.JobSkipped {
		t.Fatalf("offline job = %s, want skipped", status)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("offline mode sent %d requests, want 0", n)
	}
	if r.parsedDocs(t) != 0 {
		t.Fatal("nothing may be parsed")
	}
}

func TestMinerUCloudPrivatePaperIsNeverSent(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	if status, _ := r.runLayout(t, true); status != model.JobSkipped {
		t.Fatalf("private paper job = %s, want skipped", status)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("a private paper caused %d requests, want 0", n)
	}
}

func TestMinerUCloudNeedsUserApprovalFirst(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, false)
	st, _ := r.c.ServiceMgr.Status(parse.ServiceMinerU)
	// Configure refuses an unapproved non-loopback origin, so the service stays
	// at its disabled local default.
	if st.Available || st.Enabled || st.Mode == parse.ServiceModeCloud {
		t.Fatalf("an unapproved cloud service must not be available: %+v", st)
	}
	if status, _ := r.runLayout(t, false); status != model.JobSkipped {
		t.Fatalf("unapproved job = %s, want skipped", status)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("no approval, yet %d requests were sent", n)
	}
}

func TestMinerUCloudRevokedApprovalStopsRequests(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	ctx := testContext(t)
	if _, err := r.c.Device.RevokeOutboundByTarget(ctx, r.c.LibraryID, device.PurposeParse, parse.DefaultMinerUCloudURL); err != nil {
		t.Fatal(err)
	}
	if err := r.c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := r.runLayout(t, false); status != model.JobSkipped {
		t.Fatalf("job after revoke = %s, want skipped", status)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("revoked approval, yet %d requests were sent", n)
	}
}

// The batch is created before the PDF is uploaded. A revoke in between must
// stop the upload: the presigned host is not the approved origin, so the
// per-request privacy check alone would not notice.
func TestMinerUCloudRevokeBetweenBatchCreateAndUploadSendsNoPDF(t *testing.T) {
	var rig *mineruRig
	rig = newMineruRig(t, device.NetworkIdentifiersAndTitle, true, withWorld(func(w *mineruWorld) {
		w.afterCreate = func() {
			ctx := testContext(t)
			if _, err := rig.c.Device.RevokeOutboundByTarget(ctx, rig.c.LibraryID, device.PurposeParse, parse.DefaultMinerUCloudURL); err != nil {
				t.Error(err)
			}
		}
	}))
	status, _ := rig.runLayout(t, false)
	if status != model.JobSkipped {
		t.Fatalf("job = %s, want skipped after the revoke", status)
	}
	if n := rig.world.count(mineruOSSHost); n != 0 {
		t.Fatalf("%d requests reached the upload host after the revoke", n)
	}
	if n := rig.world.count(mineruCDNHost); n != 0 {
		t.Fatalf("%d requests reached the download host", n)
	}
	if rig.parsedDocs(t) != 0 {
		t.Fatal("nothing may be parsed")
	}
}

// The cloud zip's layout.json may be the old pdf_info shape (documented today)
// or a docvortex.middle document; the job completes either way.
func TestMinerUCloudJobCompletesWithADocvortexLayout(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "domain", "parse", "testdata", "mineru", "v4-middle.json"))
	if err != nil {
		t.Fatal(err)
	}
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true, withWorld(func(w *mineruWorld) { w.layout = raw }))
	if status, msg := r.runLayout(t, false); status != model.JobDone {
		t.Fatalf("job = %s %q, want done", status, msg)
	}
	if r.parsedDocs(t) != 1 {
		t.Fatal("no parsed mineru document was saved")
	}
}

func TestMinerUCloudMissingTokenIsNotAvailable(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	ctx := testContext(t)
	if err := r.c.Secrets.Delete(ctx, secret.SlotMinerUAPIToken); err != nil {
		t.Fatal(err)
	}
	if err := r.c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ := r.c.ServiceMgr.Status(parse.ServiceMinerU)
	if st.Available || !strings.Contains(st.Error, "token") {
		t.Fatalf("status = %+v, want unavailable with a token message", st)
	}
	if status, _ := r.runLayout(t, false); status != model.JobSkipped {
		t.Fatalf("job = %s, want skipped", status)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("no token, yet %d requests were sent", n)
	}
}

func TestMinerUCloudRedirectToAnUnnamedHostIsRefused(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	r.world.mu.Lock()
	r.world.redirect = "https://attacker.example/steal"
	r.world.mu.Unlock()
	if status, _ := r.runLayout(t, false); status == model.JobDone {
		t.Fatal("a redirect to a host nobody authorized must not complete the job")
	}
	if n := r.world.count("attacker.example"); n != 0 {
		t.Fatalf("%d requests reached the unauthorized host", n)
	}
	for _, q := range r.world.requests() {
		if q.Host != mineruAPIHost && q.Auth != "" {
			t.Fatalf("credential leaked to %+v", q)
		}
	}
}

// quiet waits long enough for any scheduler retry (the default first backoff
// is a few seconds) to show up, then returns.
func quiet() { time.Sleep(8 * time.Second) }

func TestMinerUCloudTimeoutNeverUploadsTwice(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true,
		withJobTimeout(3*time.Second),
		withWorld(func(w *mineruWorld) { w.running = true }))
	status, msg := r.runLayout(t, false)
	if status != model.JobFailed {
		t.Fatalf("job = %s %q, want failed (final)", status, msg)
	}
	quiet()
	if creates, puts := r.creates(), r.world.count(mineruOSSHost); creates != 1 || puts != 1 {
		t.Fatalf("after a cloud timeout: %d batch creates and %d uploads across all attempts, want 1 and 1", creates, puts)
	}
}

func TestMinerUCloudResultFailureAfterDoneNeverUploadsTwice(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true,
		withWorld(func(w *mineruWorld) { w.noLayout = true }))
	status, msg := r.runLayout(t, false)
	if status != model.JobFailed {
		t.Fatalf("job = %s %q, want failed (final)", status, msg)
	}
	quiet()
	if creates, puts := r.creates(), r.world.count(mineruOSSHost); creates != 1 || puts != 1 {
		t.Fatalf("after an unusable result: %d batch creates and %d uploads across all attempts, want 1 and 1", creates, puts)
	}
}

func (r *mineruRig) creates() int {
	n := 0
	for _, q := range r.world.requests() {
		if q.Host == mineruAPIHost && q.Method == http.MethodPost && strings.HasSuffix(q.Path, "/file-urls/batch") {
			n++
		}
	}
	return n
}

// The UI order is: turn MinerU on, choose cloud, save the token, then click
// Approve. Approving alone must activate the cloud backend, with no restart and
// no other config change.
func TestMinerUCloudApprovalActivatesWithoutRestart(t *testing.T) {
	ctx := testContext(t)
	world := newMineruWorld(t)
	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir: t.TempDir(), LibraryDir: t.TempDir(), Secrets: newTestSecrets(),
		HTTPTransport: world, Callbacks: wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	rt, err := c.StartRuntime(ctx, wire.RuntimeOptions{WatchDBInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	r := &mineruRig{c: c, world: world, wake: wake.ch}
	reg, caller := newTestOpRegistry(t, ctx, c)

	invokeTestOp[ops.SettingApplyIn, ops.SettingApplyOut](t, ctx, reg, caller, "setting.apply", ops.SettingApplyIn{
		Changes:          map[string]any{"services.mineru.enabled": true, "services.mineru.mode": "cloud"},
		ExpectedRevision: c.Config.Snapshot().Revision,
	})
	invokeTestOp[ops.SecretSetIn, ops.SecretSetOut](t, ctx, reg, caller, "secret.set", ops.SecretSetIn{
		Slot: secret.SlotMinerUAPIToken, Value: mineruTestToken,
	})
	if st, _ := c.ServiceMgr.Status(parse.ServiceMinerU); st.Available {
		t.Fatalf("available before approval: %+v", st)
	}
	invokeTestOp[ops.ApprovalGrantIn, ops.ApprovalGrantOut](t, ctx, reg, caller, "approval.grant", ops.ApprovalGrantIn{
		Purpose: device.PurposeParse, TargetURL: parse.DefaultMinerUCloudURL,
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := c.ServiceMgr.Status(parse.ServiceMinerU)
		if st.Available && st.Mode == parse.ServiceModeCloud {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("approval did not activate the cloud backend: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status, msg := r.runLayout(t, false); status != model.JobDone {
		t.Fatalf("job = %s %q, want done", status, msg)
	}
}

// §8.7 row "MinerU cloud token": a token the service rejects is the user's to fix, so the job ends
// as needs_user (not skipped, not retried) and no PDF is uploaded.
func TestMinerUCloudRejectedTokenEndsTheJobAsNeedsUser(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true,
		withWorld(func(w *mineruWorld) { w.createBody = `{"code":"A0211","msg":"token expired"}` }))
	j, _ := r.runLayoutJob(t, false)
	if j.Status != model.JobFailed || j.ErrorClass != model.ErrNeedsUser {
		t.Fatalf("job = %s class=%q err=%q, want failed with needs_user", j.Status, j.ErrorClass, j.Error)
	}
	if puts := r.world.count(mineruOSSHost); puts != 0 {
		t.Fatalf("a rejected token still uploaded the PDF %d times", puts)
	}
}

// Spec §8.3: a scanned PDF (has_text_layer = 0) shows "needs OCR" until a layout parse produces text;
// after that the attachment reports a text layer, so the notice goes away.
func TestLayoutParseGivesAScannedPDFATextLayer(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	ctx := testContext(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Scanned"}
	if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	att := attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	if _, err := r.c.DB.Writer().ExecContext(ctx, `UPDATE attachments SET has_text_layer = 0 WHERE id = ?`, att.ID); err != nil {
		t.Fatal(err)
	}
	r.startLayoutJob(t, p.ID, att)
	if j := r.waitLayoutJob(t, p.ID, att); j.Status != model.JobDone {
		t.Fatalf("layout job = %s %q, want done", j.Status, j.Error)
	}
	var htl sql.NullInt64
	if err := r.c.DB.Reader().QueryRowContext(ctx, `SELECT has_text_layer FROM attachments WHERE id = ?`, att.ID).Scan(&htl); err != nil {
		t.Fatal(err)
	}
	if !htl.Valid || htl.Int64 != 1 {
		t.Fatalf("has_text_layer after the layout parse = %+v, want 1", htl)
	}
}

// §8.7 row "MinerU cloud daily quota": when the batch-create call answers "daily quota used up" the
// layout job is deferred (snoozed about an hour, no attempt spent, nothing uploaded, the provider
// paused) rather than failed, and once the quota is back and the due time has passed the same job
// runs again and finishes. The scheduler reads the wall clock, so "a day later" is staged by
// resuming the provider pool and moving the job's due time into the past.
func TestMinerUCloudDailyQuotaDefersTheJobAndRetriesLater(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true,
		withWorld(func(w *mineruWorld) { w.createBody = `{"code":"-60018","msg":"daily quota used up"}` }))
	ctx := testContext(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Quota Paper"}
	if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	att := attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	r.startLayoutJob(t, p.ID, att)

	type snap struct {
		state     string
		attempt   int
		dueInSecs float64
	}
	read := func() (snap, bool) {
		var s snap
		err := r.c.DB.Reader().QueryRowContext(ctx,
			`SELECT state, attempt, (julianday(scheduled_at) - julianday('now')) * 86400 FROM river_job WHERE kind = ?`,
			model.JobParseLayout).Scan(&s.state, &s.attempt, &s.dueInSecs)
		return s, err == nil
	}

	var deferred snap
	waitUntil(t, ctx, r.wake, "quota-deferred layout job", func() (bool, error) {
		s, ok := read()
		if ok && s.dueInSecs > 600 && (s.state == "scheduled" || s.state == "available") {
			deferred = s
			return true, nil
		}
		if ok && (s.state == "cancelled" || s.state == "discarded" || s.state == "completed") {
			t.Fatalf("quota exhaustion ended the job as %q instead of deferring it", s.state)
		}
		return false, nil
	})
	if deferred.dueInSecs < 3000 || deferred.dueInSecs > 3700 {
		t.Fatalf("job due in %.0fs, want about the 1h quota wait", deferred.dueInSecs)
	}
	if deferred.attempt > 1 {
		t.Fatalf("a deferral spent retry attempts: attempt = %d", deferred.attempt)
	}
	if puts := r.world.count(mineruOSSHost); puts != 0 {
		t.Fatalf("a quota refusal still uploaded the PDF %d times", puts)
	}
	if r.parsedDocs(t) != 0 {
		t.Fatal("a quota refusal produced a parsed document")
	}
	until, paused := r.c.Sched.Pool().PausedUntil("parse:" + string(parse.ServiceMinerU))
	if !paused || time.Until(until) < 50*time.Minute {
		t.Fatalf("mineru pool paused=%v until=%v, want paused for about an hour", paused, until)
	}

	// The next day: quota is back, the pause has lapsed and the job is due.
	r.world.mu.Lock()
	r.world.createBody = ""
	r.world.mu.Unlock()
	r.c.Sched.Pool().Resume("parse:" + string(parse.ServiceMinerU))
	if _, err := r.c.DB.Writer().ExecContext(ctx,
		`UPDATE river_job SET state = 'available', scheduled_at = datetime('now', 'subsec', '-1 second') WHERE kind = ?`,
		model.JobParseLayout); err != nil {
		t.Fatal(err)
	}
	if j := r.waitLayoutJob(t, p.ID, att); j.Status != model.JobDone {
		t.Fatalf("job after the quota returned = %s %q, want done", j.Status, j.Error)
	}
	if puts := r.world.count(mineruOSSHost); puts != 1 {
		t.Fatalf("PDF uploads = %d, want exactly 1 (only the retry uploads)", puts)
	}
	if r.parsedDocs(t) != 1 {
		t.Fatalf("parsed docs = %d, want 1", r.parsedDocs(t))
	}
}
