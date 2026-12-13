package wire_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

// TestAttachmentParseOpPrivacyGate drives attachment.parse through the real ops deps
// (Container.layoutParserForOps) against the cloud MinerU rig.
func TestAttachmentParseOpPrivacyGate(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	ctx := testContext(t)
	reg, caller := newTestOpRegistry(t, ctx, r.c)

	newAttachment := func(private bool) *model.Attachment {
		p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Parse Gate Paper", Private: private}
		if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		return attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	}
	layoutJobs := func() int {
		var n int
		if err := r.c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ?`, model.JobParseLayout).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	invoke := func(in ops.AttachmentParseIn) (ops.AttachmentParseOut, error) {
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		res, err := reg.Invoke(ctx, caller, "attachment.parse", raw)
		if err != nil {
			return ops.AttachmentParseOut{}, err
		}
		var out ops.AttachmentParseOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatal(err)
		}
		return out, nil
	}
	wantCode := func(err error, code errs.Code) {
		t.Helper()
		if e, ok := errs.As(err); !ok || e.Code != code {
			t.Fatalf("err = %v, want code %v", err, code)
		}
	}

	// A private paper never goes to a non-loopback (cloud) service, even an approved one.
	priv := newAttachment(true)
	_, err := invoke(ops.AttachmentParseIn{ID: priv.ID})
	wantCode(err, errs.CodePolicyDenied)
	if layoutJobs() != 0 {
		t.Fatal("a denied private paper queued a job")
	}

	pub := newAttachment(false)

	// A dry run reports the remote service and queues nothing.
	dry, err := invoke(ops.AttachmentParseIn{WriteOpts: ops.WriteOpts{DryRun: true}, ID: pub.ID})
	if err != nil || !dry.DryRun || !dry.Remote || dry.Job != nil || dry.Service != string(parse.ServiceMinerU) {
		t.Fatalf("dry run: out=%+v err=%v", dry, err)
	}
	if layoutJobs() != 0 {
		t.Fatal("dry run queued a job")
	}

	// An approved public paper queues exactly one parse.layout job.
	out, err := invoke(ops.AttachmentParseIn{ID: pub.ID})
	if err != nil || out.Job == nil || out.Job.Kind != model.JobParseLayout || !out.Remote {
		t.Fatalf("approved public paper: out=%+v err=%v", out, err)
	}
	if layoutJobs() != 1 {
		t.Fatalf("layout jobs = %d, want 1", layoutJobs())
	}

	// Revoking the approval after the service came up denies the next request.
	if _, err := r.c.Device.RevokeOutboundByTarget(ctx, r.c.LibraryID, device.PurposeParse, parse.DefaultMinerUCloudURL); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(ops.AttachmentParseIn{ID: pub.ID})
	wantCode(err, errs.CodePolicyDenied)
	if layoutJobs() != 1 {
		t.Fatalf("an unapproved cloud service queued a job: %d", layoutJobs())
	}
}

// TestAttachmentParsePinnedServiceIsNotReplaced checks that a parse.layout job pinned to a
// service that is no longer available is skipped, instead of going to another service.
func TestAttachmentParsePinnedServiceIsNotReplaced(t *testing.T) {
	r := newMineruRig(t, device.NetworkIdentifiersAndTitle, true)
	ctx := testContext(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Pinned"}
	if err := r.c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	att := attachTestPDF(t, ctx, r.c, p.ID, filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	// The job was pinned to PaddleOCR, which is not enabled; MinerU is, but must not be used.
	if _, err := sched.Enqueue(ctx, r.c.Sched, pipeline.ParseLayoutJobArgs{
		PaperID: p.ID, AttachmentID: att.ID, AttachmentSHA256: att.SHA256, Parser: string(parse.ServicePaddleOCR),
	}, sched.JobMeta{PaperID: p.ID, DocKey: p.ID, DedupeKey: sched.DedupeKey(pipeline.KindParseLayout, att.ID, att.SHA256)}, nil); err != nil {
		t.Fatal(err)
	}
	if j := r.waitLayoutJob(t, p.ID, att); j.Status != model.JobSkipped {
		t.Fatalf("pinned job = %s %q, want skipped", j.Status, j.Error)
	}
	if n := len(r.world.requests()); n != 0 {
		t.Fatalf("the pinned service is unavailable, yet %d requests went to another service", n)
	}
}
