package ops_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
)

// Spec 8.7 first row: offline and no_upstream both stop metadata enrichment and PDF download, but a
// refusal has to say which of the two the library is in, because the fix differs (no_upstream is
// the mode that still lets the owner read remotely). Both modes are the same privacy policy except
// for the NoUpstream marker the wire layer sets from the effective network mode.
func TestEnrichmentAndPDFDownloadNameTheBlockingNetworkMode(t *testing.T) {
	cases := []struct {
		name       string
		noUpstream bool
		want       string
		notWant    string
		is         error
	}{
		{name: "offline", want: "network mode is offline", notWant: "no_upstream", is: privacy.ErrOffline},
		{name: "no_upstream", noUpstream: true, want: "network mode is no_upstream", notWant: "network mode is offline", is: privacy.ErrNoUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := privacy.DefaultPolicy(privacy.ModeOffline)
			pol.NoUpstream = tc.noUpstream
			h := newFullHarness(t, harnessOpts{Privacy: privacy.NewManager(pol)})
			online := localOwnerOnlineCaller()

			// Metadata enrichment: candidates are blocked, and the reason names the mode.
			needsReview, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
				Title: "Needs Enrichment", DOI: "10.1000/needs-enrichment", Status: model.StatusNeedsReview,
			})
			if err != nil {
				t.Fatalf("paper.create: %v", err)
			}
			cands, cErr := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, online, "metadata.candidates", ops.MetadataCandidatesIn{
				Selector: op.Selector{ID: needsReview.ID},
			})
			if cErr != nil {
				t.Fatalf("metadata.candidates: %v", cErr)
			}
			if !strings.Contains(cands.BlockedReason, tc.want) || strings.Contains(cands.BlockedReason, tc.notWant) {
				t.Fatalf("blockedReason = %q, want it to say %q and not %q", cands.BlockedReason, tc.want, tc.notWant)
			}

			// PDF download: refused with policyDenied naming the mode, nothing queued.
			oa, err := invokeOp[ops.PaperGetOut](t, h.Reg, online, "paper.create", ops.PaperCreateIn{
				Title: "Open Access Paper",
				Extra: map[string]any{
					model.ExtraKeyOpenAccessPDFURL: "https://repo.example.org/open.pdf",
					model.ExtraKeyOpenAccessEvidence: map[string]any{
						"url":       "https://repo.example.org/open.pdf",
						"source":    "semanticscholar",
						"criterion": model.OAEvidenceSemanticScholarOA,
					},
				},
			})
			if err != nil {
				t.Fatalf("paper.create OA: %v", err)
			}
			_, dlErr := invokeOp[ops.PaperDownloadPDFOut](t, h.Reg, online, "paper.download-pdf", ops.PaperDownloadPDFIn{
				Selector: op.Selector{ID: oa.ID},
			})
			if dlErr == nil || dlErr.Code != errs.CodePolicyDenied {
				t.Fatalf("paper.download-pdf = %v, want policyDenied", dlErr)
			}
			if !strings.Contains(dlErr.Message, tc.want) || strings.Contains(dlErr.Message, tc.notWant) {
				t.Fatalf("download denial = %q, want it to say %q and not %q", dlErr.Message, tc.want, tc.notWant)
			}
			if dlErr.Cause != nil && !errors.Is(dlErr.Cause, tc.is) {
				t.Fatalf("denial cause %v does not match %v", dlErr.Cause, tc.is)
			}
			// no_upstream is also an offline denial for callers that only test errors.Is(ErrOffline).
			if tc.noUpstream && dlErr.Cause != nil && !errors.Is(dlErr.Cause, privacy.ErrOffline) {
				t.Fatalf("no_upstream denial must still match ErrOffline: %v", dlErr.Cause)
			}
		})
	}
}
