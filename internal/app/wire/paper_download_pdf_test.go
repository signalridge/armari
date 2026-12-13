package wire_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
)

func invokeWireOpR4[Out any](t *testing.T, reg *op.Registry, caller op.Caller, name string, payload any) Out {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	res, err := reg.Invoke(context.Background(), caller, name, raw)
	if err != nil {
		t.Fatalf("invoke %s failed: %v", name, err)
	}
	var out Out
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", name, err)
	}
	return out
}

func TestRegression_PaperDownloadPDF_ClearsCancelMarkerAndRecordsPrivacyDeniedReason(t *testing.T) {
	ctx := testContext(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://insecure.example.invalid/paper.pdf", http.StatusFound)
	}))
	defer srv.Close()

	wake := newJobWakeHook()
	ctr, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		HTTPTransport: srv.Client().Transport,
		Callbacks:     wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	defer func() { _ = ctr.Close(context.Background()) }()

	ctr.Privacy = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	reg := op.NewRegistry()
	if err := ctr.RegisterOps(ctx, reg, wire.OpsDepsOptions{}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	p := invokeWireOpR4[ops.PaperGetOut](t, reg, caller, "paper.create", ops.PaperCreateIn{
		Title: "OA Paper",
		Extra: map[string]any{
			model.ExtraKeyOpenAccessPDFURL: srv.URL + "/open.pdf",
			model.ExtraKeyOpenAccessEvidence: map[string]any{
				"url":       srv.URL + "/open.pdf",
				"source":    "openalex",
				"criterion": model.OAEvidenceOpenAlexBestOALocation,
			},
		},
	})

	if _, cErr := ctr.Sched.CancelByPaper(ctx, p.ID); cErr != nil {
		t.Fatalf("CancelByPaper: %v", cErr)
	}

	dlAfterCancel := invokeWireOpR4[ops.PaperDownloadPDFOut](t, reg, caller, "paper.download-pdf", ops.PaperDownloadPDFIn{
		Selector: op.Selector{ID: p.ID},
	})
	if !dlAfterCancel.Queued || dlAfterCancel.Job == nil || dlAfterCancel.Job.ID == "" {
		t.Fatalf("expected paper.download-pdf to clear cancel marker and enqueue real Job, got %+v", dlAfterCancel)
	}

	// Simulate privacy mode downgrade before runner processes fetch_pdf -> must record fetch_pdf_reason=privacy_denied.
	ctr.Privacy.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	if err := ctr.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	waitJobStatus(t, ctx, ctr, wake.ch, p.ID, model.JobFetchPDF, model.JobSkipped)

	gotPaper := invokeWireOpR4[ops.PaperGetOut](t, reg, caller, "paper.get", ops.PaperGetIn{
		Selector: op.Selector{ID: p.ID},
	})
	if gotPaper.Extra["fetch_pdf_reason"] != scrape.FetchReasonPrivacyDenied {
		t.Fatalf("expected fetch_pdf_reason=%q after privacy denial, got %#v",
			scrape.FetchReasonPrivacyDenied, gotPaper.Extra["fetch_pdf_reason"])
	}
}
