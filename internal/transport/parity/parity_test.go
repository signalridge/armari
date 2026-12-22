// Package parity_test verifies that every registered operation produces
// identical results and error codes across all four armari transports
// (Desktop, CLI, MCP, HTTP) against one shared temporary SQLite library
// (M-A-21, spec.md §11.5).
package parity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/desktop"
)

type parityCase struct {
	name             string
	profile          op.Caller
	inputJSON        string
	isolatedMutating bool
	cliArgs          []string // optional explicit CLI flags/positional args to also test flag derivation
	wantErr          errs.Code
	verify           func(t *testing.T, bodyJSON string)
}

var (
	uuidV7Re      = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
	riverJobRe    = regexp.MustCompile(`^river:\d+$`)
	loopbackPort  = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)
	volatileKeysM = map[string]bool{
		"addedAt":        true,
		"candidateToken": true,
		"checked_at":     true,
		"createdAt":      true,
		"durationMs":     true,
		"finishedAt":     true,
		"jobId":          true,
		"mtime":          true,
		"openUrl":        true,
		"path":           true,
		"planToken":      true,
		"seq":            true,
		"sha256":         true,
		"source":         true,
		"updatedAt":      true,
	}
)

func scrubVolatileJSON(t *testing.T, raw string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("scrubVolatileJSON decode: %v", err)
	}
	var clean func(x any) any
	clean = func(x any) any {
		switch tv := x.(type) {
		case map[string]any:
			out := make(map[string]any, len(tv))
			for k, val := range tv {
				if volatileKeysM[k] {
					out[k] = "<VOLATILE>"
					continue
				}
				out[k] = clean(val)
			}
			return out
		case []any:
			out := make([]any, len(tv))
			for i, item := range tv {
				out[i] = clean(item)
			}
			return out
		case string:
			s := uuidV7Re.ReplaceAllString(tv, "<UUID>")
			s = riverJobRe.ReplaceAllString(s, "river:<ID>")
			return loopbackPort.ReplaceAllString(s, "http://127.0.0.1:<PORT>")
		default:
			return x
		}
	}
	b, err := op.Marshal(clean(v))
	if err != nil {
		t.Fatalf("scrubVolatileJSON marshal: %v", err)
	}
	return string(b)
}

func assertOutcomesAgree(t *testing.T, opName, caseName string, outcomes []transportOutcome, wantErr errs.Code) {
	t.Helper()
	if len(outcomes) == 0 {
		t.Fatalf("%s/%s: expected at least 1 enabled transport, got 0", opName, caseName)
	}
	ref := outcomes[0]
	for _, o := range outcomes[1:] {
		if o.ok != ref.ok {
			t.Fatalf("%s/%s parity mismatch: %s ok=%v (err=%s) vs %s ok=%v (err=%s)",
				opName, caseName, ref.surface, ref.ok, ref.errCode, o.surface, o.ok, o.errCode)
		}
		if ref.ok {
			if tcNormalizedEqual := o.bodyJSON == ref.bodyJSON; !tcNormalizedEqual {
				t.Fatalf("%s/%s JSON mismatch between %s and %s:\n%s: %s\n%s: %s",
					opName, caseName, ref.surface, o.surface, ref.surface, ref.bodyJSON, o.surface, o.bodyJSON)
			}
			if o.binaryMIME != ref.binaryMIME || !bytes.Equal(o.binaryData, ref.binaryData) {
				t.Fatalf("%s/%s binary attachment mismatch between %s (mime=%q len=%d) and %s (mime=%q len=%d)",
					opName, caseName, ref.surface, ref.binaryMIME, len(ref.binaryData), o.surface, o.binaryMIME, len(o.binaryData))
			}
		} else {
			if o.errCode != ref.errCode {
				t.Fatalf("%s/%s error code mismatch: %s=%s vs %s=%s",
					opName, caseName, ref.surface, ref.errCode, o.surface, o.errCode)
			}
		}
	}
	for _, o := range outcomes {
		if wantErr == "" && !o.ok {
			t.Fatalf("%s/%s (%s): positive case failed with errCode=%s", opName, caseName, o.surface, o.errCode)
		}
		if o.surface == "cli" && !o.ok {
			wantErrVal := errs.New(o.errCode, "")
			if o.commitState != "" {
				wantErrVal = wantErrVal.WithCommitState(o.commitState)
			}
			wantExit := errs.CLIExitCode(wantErrVal)
			if o.exitCode != wantExit {
				t.Fatalf("%s/%s CLI exit code=%d, want %d for errCode=%s commitState=%s", opName, caseName, o.exitCode, wantExit, o.errCode, o.commitState)
			}
		}
		if o.surface == "http" && !o.ok {
			wantStatus, wantChallenge := errs.HTTPStatus(errs.New(o.errCode, ""))
			if o.httpCode != wantStatus {
				t.Fatalf("%s/%s HTTP status=%d, want %d for errCode=%s", opName, caseName, o.httpCode, wantStatus, o.errCode)
			}
			if wantChallenge && o.httpAuth == "" {
				t.Fatalf("%s/%s HTTP missing WWW-Authenticate challenge for %s", opName, caseName, o.errCode)
			}
			if !wantChallenge && o.httpAuth != "" {
				t.Fatalf("%s/%s HTTP must not emit WWW-Authenticate for %s, got %q", opName, caseName, o.errCode, o.httpAuth)
			}
		}
	}
}

func assertDisabledSurfacesDenied(t *testing.T, h *parityHarness, ctx context.Context, entry *op.Operation, tc parityCase) {
	t.Helper()
	h.setProfile(tc.profile)

	if !isSurfaceAllowed(entry.Spec.Surfaces.Desktop, tc.profile) {
		o := h.invokeDesktop(ctx, entry.Spec.Name, tc.inputJSON)
		if o.ok || o.errCode != errs.CodePolicyDenied {
			t.Fatalf("%s/%s disabled desktop surface expected policyDenied, got ok=%v err=%s", entry.Spec.Name, tc.name, o.ok, o.errCode)
		}
	}
	if !isSurfaceAllowed(entry.Spec.Surfaces.HTTP, tc.profile) {
		o := h.invokeHTTP(ctx, entry.Spec.Name, tc.inputJSON)
		if o.ok || o.errCode != errs.CodePolicyDenied {
			t.Fatalf("%s/%s disabled http surface expected policyDenied, got ok=%v err=%s", entry.Spec.Name, tc.name, o.ok, o.errCode)
		}
	}
	if !isSurfaceAllowed(entry.Spec.Surfaces.CLI, tc.profile) {
		if entry.Spec.Surfaces.CLI.Mode == op.SurfaceOff {
			o := h.invokeCLI(ctx, entry.Spec.Name, tc.inputJSON, nil)
			if o.ok || o.exitCode != 2 {
				t.Fatalf("%s/%s off CLI surface expected exit 2, got ok=%v exit=%d", entry.Spec.Name, tc.name, o.ok, o.exitCode)
			}
		} else {
			_, err := h.reg.Invoke(ctx, h.profileFor(op.TransportCLI), entry.Spec.Name, []byte(tc.inputJSON))
			if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
				t.Fatalf("%s/%s localOnly CLI for remote expected policyDenied, got %v", entry.Spec.Name, tc.name, err)
			}
		}
	}
	if !isSurfaceAllowed(entry.Spec.Surfaces.MCP, tc.profile) && entry.Spec.MCPTool != "" {
		_, err := h.reg.Invoke(ctx, h.profileFor(op.TransportMCPHTTP), entry.Spec.Name, []byte(tc.inputJSON))
		if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("%s/%s disabled MCP surface expected policyDenied, got %v", entry.Spec.Name, tc.name, err)
		}
	}
}

func TestAllRegisteredOpsFourTransportParity(t *testing.T) {
	h := newParityHarness(t, nil)
	ctx := context.Background()

	pub := h.seeded.Papers[0].Paper
	priv := h.seeded.Papers[1].Paper
	sharedPrefix := h.seeded.Papers[0].Attachments[0].SHA256[:12]

	seedParityExtras := func(target *parityHarness) {
		seedCaller := localOwnerProfile()
		seedCaller.Transport = op.TransportDesktop
		seedInvoke := func(opName string, in any, dst any) {
			raw, _ := op.Marshal(in)
			res, err := target.reg.Invoke(ctx, seedCaller, opName, raw)
			if err != nil {
				t.Fatalf("seed %s: %v", opName, err)
			}
			if dst != nil {
				if err := json.Unmarshal(res.JSON, dst); err != nil {
					t.Fatalf("unmarshal seed %s: %v", opName, err)
				}
			}
		}
		targetAttID := target.seeded.Papers[0].Attachments[0].ID

		var seededConfirm, seededUpdate, seededAttachPaper ops.PaperGetOut
		seedInvoke("paper.create", ops.PaperCreateIn{Title: "Parity Confirm Target"}, &seededConfirm)
		seedInvoke("paper.create", ops.PaperCreateIn{Title: "Parity Update Target"}, &seededUpdate)
		seedInvoke("paper.create", ops.PaperCreateIn{Title: "Parity Attach Target"}, &seededAttachPaper)

		var seededNote ops.NoteItemView
		seedInvoke("note.create", ops.NoteCreateIn{Selector: op.Selector{ID: seededAttachPaper.ID}, BodyMD: "Seeded parity note"}, &seededNote)
		var seededSF ops.SmartFilterView
		seedInvoke("smart-filter.create", ops.SmartFilterCreateIn{Name: "Parity Seed SF", Query: "tag:ml"}, &seededSF)
		var seededAnn ops.AnnotationView
		seedInvoke("annotation.create", ops.AnnotationCreateIn{
			AttachmentID: targetAttID,
			Type:         "highlight",
			Text:         "Seeded parity annotation",
			Page:         1,
		}, &seededAnn)
		var seededLinked, seededRelink, seededMD, seededRealPDF ops.AttachmentDetailView
		seedInvoke("attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: seededAttachPaper.ID},
			Path:     filepath.Join(target.importDir, "real_sample.pdf"),
			Role:     "main",
			LinkMode: "managed",
		}, &seededRealPDF)
		seedInvoke("attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: seededAttachPaper.ID},
			Path:     filepath.Join(target.importDir, "convert.pdf"),
			Role:     "other",
			LinkMode: "linked",
		}, &seededLinked)
		seedInvoke("attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: seededAttachPaper.ID},
			Path:     filepath.Join(target.importDir, "relink.pdf"),
			Role:     "other",
			LinkMode: "linked",
		}, &seededRelink)
		seedInvoke("attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: seededAttachPaper.ID},
			Path:     filepath.Join(target.importDir, "sample.md"),
			Role:     "other",
			LinkMode: "linked",
		}, &seededMD)

		target.sampleNoteID = seededNote.ID
		target.sampleTagID = target.seeded.Tags[0].ID
		target.sampleColID = target.seeded.Collections[0].ID
		target.sampleSmartFiltID = seededSF.ID
		target.sampleAttID = targetAttID
		target.sampleRealPDFAttID = seededRealPDF.ID
		target.sampleLinkedAttID = seededLinked.ID
		target.sampleRelinkAttID = seededRelink.ID
		target.sampleMDAttID = seededMD.ID
		target.sampleAnnID = seededAnn.ID
		target.sampleTrashID = target.seeded.Papers[2].Paper.ID
		target.sampleMergeSrcID = target.seeded.Papers[2].Paper.ID
		target.sampleConfirmID = seededConfirm.ID
		target.sampleUpdateID = seededUpdate.ID
		target.sampleAttachID = seededAttachPaper.ID

		// Seed subscription, feed entry, extraction, and jobs so all formerly
		// unwired domains execute real positive parity checks across all 4 transports.
		var seededSub struct {
			Subscription struct {
				ID string `json:"id"`
			} `json:"subscription"`
		}
		seedInvoke("subscription.create", map[string]any{
			"requestId": "seed-parity-sub",
			"name":      "Parity Seed Feed",
			"kind":      "rss",
			"feedUrl":   target.siteURL + "/feed.xml",
		}, &seededSub)
		target.sampleSubID = seededSub.Subscription.ID

		entryID := "parity-feed-entry-1"
		if _, err := target.seeded.DB.Writer().ExecContext(ctx, `
			INSERT INTO feed_entries (id, subscription_id, external_id, title, abstract, authors, url, published_at, fetched_at)
			VALUES (?, ?, 'guid-1', 'Parity Feed Paper', 'Feed abstract', '[]', 'https://example.org/feed-1', 1700000000000, 1700000000000)
		`, entryID, target.sampleSubID); err != nil {
			t.Fatalf("seed feed_entries: %v", err)
		}
		target.sampleFeedEntryID = entryID

		// Seed one extraction + edit for pub.ID so extraction.* and extraction-edit.* run positively.
		pubID := target.seeded.Papers[0].Paper.ID
		if _, err := target.seeded.DB.Writer().ExecContext(ctx, `
			INSERT INTO extractions (id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at)
			VALUES ('parity-ext-1', ?, 'paper_card', 1, 'test-model', 'parity-hash-1', '{"problem":"Parity problem","method":"Parity method","findings":["Finding A"]}', '[]', 1700000000000)
		`, pubID); err != nil {
			t.Fatalf("seed extraction: %v", err)
		}
		if _, err := target.seeded.DB.Writer().ExecContext(ctx, `
			INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, 'paper_card', 'problem', 'set', '"Edited problem"', 1, 1700000000000)
		`, pubID); err != nil {
			t.Fatalf("seed extraction_edit: %v", err)
		}

		// Seed three River jobs (completed for get/wait, available for cancel, discarded for retry).
		if _, err := target.seeded.DB.Writer().ExecContext(ctx, `
			INSERT INTO river_job (id, state, attempt, max_attempts, created_at, finalized_at, scheduled_at, priority, args, kind, queue, metadata, errors)
			VALUES
				(9001, 'completed', 1, 3, '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z', 1, '{"paperId":"`+pubID+`"}', 'identify', 'local', '{}', '[]'),
				(9002, 'available', 0, 3, '2026-01-01T00:00:00Z', NULL, '2026-01-01T00:00:00Z', 1, '{"paperId":"`+pubID+`"}', 'identify', 'local', '{}', '[]'),
				(9003, 'discarded', 3, 3, '2026-01-01T00:00:00Z', '2026-01-01T00:00:02Z', '2026-01-01T00:00:00Z', 1, '{"paperId":"`+pubID+`"}', 'identify', 'local', '{}', '[]')
		`); err != nil {
			t.Fatalf("seed river_job: %v", err)
		}
		if _, err := target.seeded.DB.Writer().ExecContext(ctx, `
			INSERT INTO sched_jobs (river_job_id, kind, paper_id, doc_key, dedupe_key, created_at, updated_at)
			VALUES
				(9001, 'identify', ?, ?, 'parity-job-done', 1700000000000, 1700000000000),
				(9002, 'identify', ?, ?, 'parity-job-avail', 1700000000000, 1700000000000),
				(9003, 'identify', ?, ?, 'parity-job-failed', 1700000000000, 1700000000000)
		`, pubID, pubID, pubID, pubID, pubID, pubID); err != nil {
			t.Fatalf("seed sched_jobs: %v", err)
		}
		target.sampleDoneJobID = "river:9001"
		target.sampleCancelJobID = "river:9002"
		target.sampleRetryJobID = "river:9003"

		var seededMetaTarget ops.PaperGetOut
		seedInvoke("paper.create", ops.PaperCreateIn{Title: "Parity Metadata Target"}, &seededMetaTarget)
		target.sampleMetaTargetID = seededMetaTarget.ID

		var candOut struct {
			Candidates []struct {
				CandidateToken string `json:"candidateToken"`
			} `json:"candidates"`
		}
		seedInvoke("metadata.candidates", map[string]any{
			"selector":   map[string]any{"id": target.sampleMetaTargetID},
			"queryTitle": "Parity Applied Title",
		}, &candOut)
		if len(candOut.Candidates) > 0 {
			target.sampleCandidateToken = candOut.Candidates[0].CandidateToken
		}
	}
	seedParityExtras(h)

	// Per-surface isolated harnesses for non-dryRun mutating ops so one shared DB
	// doesn't produce false revisionConflict/alreadyExists or alter paper.list totals.
	mutHarnesses := make(map[string]*parityHarness)
	getMutHarness := func(surface string) *parityHarness {
		if mh, ok := mutHarnesses[surface]; ok {
			return mh
		}
		mh := newParityHarness(t, nil)
		seedParityExtras(mh)
		desktop.SetOps(h.reg, nil) // restore main harness as default desktop runtime
		mutHarnesses[surface] = mh
		return mh
	}

	// Rich per-op scenarios; any newly added op NOT in this map still gets
	// automatic schema-synthesized positive + invalidArgument coverage below.
	richCases := map[string][]parityCase{
		"paper.get": {
			{
				name:      "local_owner_by_id",
				profile:   localOwnerProfile(),
				inputJSON: `{"selector":{"id":"` + pub.ID + `"}}`,
				cliArgs:   []string{pub.ID},
				verify: func(t *testing.T, bodyJSON string) {
					var got ops.PaperGetOut
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil {
						t.Fatalf("decode PaperGetOut: %v", err)
					}
					if got.ID != pub.ID || got.Title != pub.Title || len(got.Attachments) == 0 || got.Attachments[0].Path == "" {
						t.Fatalf("unexpected local paper.get result: %+v", got)
					}
				},
			},
			{
				name:      "local_owner_by_doi",
				profile:   localOwnerProfile(),
				inputJSON: `{"selector":{"doi":"` + pub.DOI + `"}}`,
				cliArgs:   []string{"doi:" + pub.DOI},
				verify: func(t *testing.T, bodyJSON string) {
					var got ops.PaperGetOut
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil || got.ID != pub.ID {
						t.Fatalf("unexpected paper.get by doi: %s (%v)", bodyJSON, err)
					}
				},
			},
			{
				name:      "missing_not_found",
				profile:   localOwnerProfile(),
				inputJSON: `{"selector":{"id":"00000000-0000-0000-0000-000000000000"}}`,
				cliArgs:   []string{"00000000-0000-0000-0000-000000000000"},
				wantErr:   errs.CodeNotFound,
			},
			{
				name:      "shared_sha256_local_ambiguous",
				profile:   localOwnerProfile(),
				inputJSON: `{"selector":{"sha256":"` + sharedPrefix + `"}}`,
				cliArgs:   []string{"sha256:" + sharedPrefix},
				wantErr:   errs.CodeAmbiguousSelector,
			},
			{
				name:      "remote_private_hidden_as_not_found",
				profile:   remoteReadProfile(),
				inputJSON: `{"selector":{"id":"` + priv.ID + `"}}`,
				wantErr:   errs.CodeNotFound,
			},
			{
				name:      "remote_shared_sha256_public_only_no_paths_no_notes",
				profile:   remoteReadProfile(),
				inputJSON: `{"selector":{"sha256":"` + sharedPrefix + `"}}`,
				verify: func(t *testing.T, bodyJSON string) {
					var got ops.PaperGetOut
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil {
						t.Fatalf("decode remote PaperGetOut: %v", err)
					}
					if got.ID != pub.ID || len(got.Attachments) == 0 || got.Attachments[0].Path != "" {
						t.Fatalf("unexpected remote paper.get result: %+v", got)
					}
				},
			},
		},
		"paper.restore": {
			{
				name:      "dry_run_with_trash_permission",
				profile:   localTrashOwnerProfile(),
				inputJSON: `{"dryRun":true,"selector":{"id":"` + h.seeded.Papers[2].Paper.ID + `"}}`,
			},
		},
		"paper.purge": {
			{
				name:      "dry_run_with_trash_permission",
				profile:   localTrashOwnerProfile(),
				inputJSON: `{"dryRun":true,"selector":{"id":"` + h.seeded.Papers[2].Paper.ID + `"}}`,
			},
		},
		"paper.list": {
			{
				name:      "local_owner_paginated_sorted",
				profile:   localOwnerProfile(),
				inputJSON: `{"sort":"addedDesc","page":{"limit":1}}`,
				cliArgs:   []string{"--sort", "addedDesc", "--limit", "1"},
				verify: func(t *testing.T, bodyJSON string) {
					var got op.PageResult[ops.PaperSummaryView]
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil || len(got.Data) != 1 {
						t.Fatalf("expected 1 paper row, got %s (%v)", bodyJSON, err)
					}
				},
			},
			{
				name:      "local_owner_filter_tag",
				profile:   localOwnerProfile(),
				inputJSON: `{"scope":{"filter":"tag:ml"}}`,
				cliArgs:   []string{"--filter", "tag:ml"},
				verify: func(t *testing.T, bodyJSON string) {
					var got op.PageResult[ops.PaperSummaryView]
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil || len(got.Data) == 0 {
						t.Fatalf("expected >=1 ml paper row, got %s (%v)", bodyJSON, err)
					}
				},
			},
			{
				name:      "explicit_empty_ids_scope",
				profile:   localOwnerProfile(),
				inputJSON: `{"scope":{"ids":[]}}`,
				verify: func(t *testing.T, bodyJSON string) {
					var got op.PageResult[ops.PaperSummaryView]
					if err := json.Unmarshal([]byte(bodyJSON), &got); err != nil || len(got.Data) != 0 {
						t.Fatalf("expected 0 rows for explicit empty ids, got %s (%v)", bodyJSON, err)
					}
				},
			},
			{
				name:      "remote_trash_policy_denied",
				profile:   remoteReadProfile(),
				inputJSON: `{"onlyDeleted":true}`,
				wantErr:   errs.CodePolicyDenied,
			},
			{
				name:      "budget_too_small",
				profile:   localOwnerProfile(),
				inputJSON: `{"budget":{"maxBytes":10}}`,
				cliArgs:   []string{"--max-bytes", "10"},
				wantErr:   errs.CodeBudgetTooSmall,
			},
		},
	}

	registered := h.reg.List()
	if len(registered) == 0 {
		t.Fatal("expected registered operations in registry")
	}

	for _, entry := range registered {
		entry := entry
		t.Run(entry.Spec.Name, func(t *testing.T) {
			cases := append([]parityCase(nil), richCases[entry.Spec.Name]...)

			// Every registered op is wired with real container backends; zero ops
			// expect CodeUnavailable. Only host-GUI-dialog ops (which require
			// caller.Host.Dialogs == true) return CodeUnsupported when invoked
			// through non-dialog transports (CLI/HTTP/MCP).
			dialogOnlyUnsupported := map[string]bool{
				"attachment.open":   true,
				"attachment.reveal": true,
				"import.clipboard":  true,
			}
			policyDeniedSmoke := map[string]bool{
				"paper.purge":   true,
				"paper.restore": true,
			}
			volatileReadOps := map[string]bool{
				"discover.search":     true,
				"llm.test":            true,
				"metadata.candidates": true,
				"scrape.site":         true,
				"service.probe":       true,
			}
			isolatedMutatingOps := map[string]bool{
				"annotation.create":       true,
				"annotation.update":       true,
				"attachment.check":        true,
				"attachment.convert":      true,
				"attachment.download":     true,
				"attachment.import":       true,
				"attachment.relink":       true,
				"attachment.rename":       true,
				"citation-style.add":      true,
				"citation-style.remove":   true,
				"collection.create":       true,
				"collection.move":         true,
				"collection.update":       true,
				"extraction-edit.add":     true,
				"extraction-edit.discard": true,
				"extraction-edit.keep":    true,
				"extraction-edit.remove":  true,
				"extraction-edit.set":     true,
				"extraction.confirm":      true,
				"extraction.run":          true,
				"feed.update":             true,
				"import.bibliography":     true,
				"import.file":             true,
				"import.identifier":       true,
				"import.text":             true,
				"job.cancel":              true,
				"job.pause":               true,
				"job.resume":              true,
				"job.retry":               true,
				"metadata.apply":          true,
				"note.create":             true,
				"note.from-attachment":    true,
				"note.update":             true,
				"paper.confirm":           true,
				"paper.create":            true,
				"paper.refresh":           true,
				"paper.update":            true,
				"reference.rematch":       true,
				"scrape.run":              true,
				"smart-filter.create":     true,
				"smart-filter.update":     true,
				"subscription.create":     true,
				"subscription.refresh":    true,
				"subscription.update":     true,
				"sync.run":                true,
				"tag.create":              true,
				"tag.update":              true,
			}

			// Generic automatic cases applied to EVERY op in the registry so new
			// newly added ops are verified across all four transports automatically.
			synthInput := synthesizeOpInputForHarness(h, entry, pub.ID, pub.CitationKey)
			smokeProfile := localOwnerProfile()
			var smokeErr errs.Code
			if dialogOnlyUnsupported[entry.Spec.Name] {
				smokeProfile.Host.Dialogs = false
				smokeErr = errs.CodeUnsupported
			} else if policyDeniedSmoke[entry.Spec.Name] {
				smokeErr = errs.CodePolicyDenied
			} else if entry.Spec.Name == "discover-auth.begin" {
				// Offline privacy mode refuses the sign-in before any request.
				smokeErr = errs.CodePolicyDenied
			} else if entry.Spec.Name == "discover-auth.wait" {
				smokeErr = errs.CodeNotFound
			}
			cases = append(cases,
				parityCase{
					name:             "auto_schema_smoke",
					profile:          smokeProfile,
					inputJSON:        synthInput,
					isolatedMutating: isolatedMutatingOps[entry.Spec.Name],
					wantErr:          smokeErr,
				},
				parityCase{
					name:      "auto_unknown_field_rejected",
					profile:   localOwnerProfile(),
					inputJSON: `{"__unknownParityProbe":true}`,
					wantErr:   errs.CodeInvalidArgument,
				},
			)

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					targetFor := func(surface string) (*parityHarness, string) {
						if !tc.isolatedMutating {
							return h, tc.inputJSON
						}
						mh := getMutHarness(surface)
						mh.setProfile(tc.profile)
						inJSON := synthesizeOpInputForHarness(mh, entry, mh.seeded.Papers[0].Paper.ID, mh.seeded.Papers[0].Paper.CitationKey)
						return mh, inJSON
					}
					h.setProfile(tc.profile)

					var outcomes []transportOutcome
					var rawBodies []string
					validateAndAppend := func(o transportOutcome) {
						if (tc.isolatedMutating || volatileReadOps[entry.Spec.Name]) && o.ok {
							rawBodies = append(rawBodies, o.bodyJSON)
							o.bodyJSON = scrubVolatileJSON(t, o.bodyJSON)
						}
						outcomes = append(outcomes, o)
					}
					// CLI and Desktop are always local transports; remote profiles exercise
					// remote HTTP and remote MCP HTTP surfaces.
					if !tc.profile.IsRemote() && isSurfaceAllowed(entry.Spec.Surfaces.Desktop, tc.profile) {
						mh, inJSON := targetFor("desktop")
						if mh != h {
							desktop.SetOps(mh.reg, nil)
							defer desktop.SetOps(h.reg, nil)
						}
						validateAndAppend(mh.invokeDesktop(ctx, entry.Spec.Name, inJSON))
					}
					if !tc.profile.IsRemote() && isSurfaceAllowed(entry.Spec.Surfaces.CLI, tc.profile) {
						mh, inJSON := targetFor("cli")
						validateAndAppend(mh.invokeCLI(ctx, entry.Spec.Name, inJSON, tc.cliArgs))
					}
					if isSurfaceAllowed(entry.Spec.Surfaces.MCP, tc.profile) && entry.Spec.MCPTool != "" {
						mh, inJSON := targetFor("mcp")
						validateAndAppend(mh.invokeMCP(ctx, entry, inJSON))
					}
					if isSurfaceAllowed(entry.Spec.Surfaces.HTTP, tc.profile) {
						mh, inJSON := targetFor("http")
						validateAndAppend(mh.invokeHTTP(ctx, entry.Spec.Name, inJSON))
					}

					assertOutcomesAgree(t, entry.Spec.Name, tc.name, outcomes, tc.wantErr)
					assertDisabledSurfacesDenied(t, h, ctx, entry, tc)

					if tc.wantErr != "" {
						for _, o := range outcomes {
							if o.ok || o.errCode != tc.wantErr {
								t.Fatalf("%s/%s (%s): got ok=%v errCode=%s, want %s",
									entry.Spec.Name, tc.name, o.surface, o.ok, o.errCode, tc.wantErr)
							}
						}
					} else {
						refBody := outcomes[0].bodyJSON
						if len(rawBodies) > 0 {
							refBody = rawBodies[0]
						}
						if tc.verify != nil {
							tc.verify(t, refBody)
						} else if strings.TrimSpace(refBody) == "" || strings.TrimSpace(refBody) == "null" {
							t.Fatalf("%s/%s: expected non-empty JSON result, got %q", entry.Spec.Name, tc.name, refBody)
						} else if entry.OutputSchema() != nil {
							resolved, rerr := entry.OutputSchema().Resolve(nil)
							if rerr == nil {
								var decoded any
								if err := json.Unmarshal([]byte(refBody), &decoded); err == nil {
									if verr := resolved.Validate(decoded); verr != nil {
										t.Fatalf("%s/%s output failed OutputSchema validation: %v\nbody=%s", entry.Spec.Name, tc.name, verr, refBody)
									}
								}
							}
						}
					}

					// Remote responses must never leak local paths or private paper IDs (M-A-21, M-R-09, M-R-10).
					if tc.profile.IsRemote() {
						for _, o := range outcomes {
							if strings.Contains(o.bodyJSON, h.seeded.LibraryDir) {
								t.Fatalf("%s/%s (%s) leaked local LibraryDir to remote: %s",
									entry.Spec.Name, tc.name, o.surface, o.bodyJSON)
							}
							if strings.Contains(o.bodyJSON, priv.ID) {
								t.Fatalf("%s/%s (%s) leaked private paper ID to remote: %s",
									entry.Spec.Name, tc.name, o.surface, o.bodyJSON)
							}
						}
					}
				})
			}
		})
	}
}

func TestParitySingleSurfaceExemptionAndLocalOnlyDenial(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		recorded []string
	)
	h := newParityHarness(t, func(reg *op.Registry, _ *testkit.SeededLibrary) {
		// Single-surface exemption: only Desktop is enabled (e.g. OS dialog op).
		if err := op.Register(reg, op.Spec{
			Name: "dialog.pick",
			Surfaces: op.Surfaces{
				CLI:     op.Off(op.ReasonDesktopOnly),
				MCP:     op.Off(op.ReasonDesktopOnly),
				Desktop: op.On(),
				HTTP:    op.Off(op.ReasonDesktopOnly),
			},
			Effect: op.EffectRead,
		}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
			return map[string]bool{"picked": true}, nil
		}); err != nil {
			t.Fatal(err)
		}

		// LocalOnly write op that records persisted side effect per transport.
		if err := op.Register(reg, op.Spec{
			Name: "tag.touch",
			Surfaces: op.Surfaces{
				CLI:     op.LocalOnly(),
				MCP:     op.LocalOnly(),
				Desktop: op.LocalOnly(),
				HTTP:    op.LocalOnly(),
			},
			MCPTool: "touch_tag",
			Effect:  op.EffectWrite,
		}, func(_ context.Context, caller op.Caller, in struct {
			op.WriteMeta
			Name string `json:"name"`
		}) (map[string]string, error) {
			mu.Lock()
			recorded = append(recorded, string(caller.Transport)+":"+in.Name)
			mu.Unlock()
			return map[string]string{"touched": in.Name}, nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Shipped desktop.Ops{}.Invoke binding matches HTTP and CLI for paper.get.
	pubID := h.seeded.Papers[0].Paper.ID
	opsOutStr, err := (desktop.Ops{}).Invoke(ctx, "paper.get", `{"selector":{"id":"`+pubID+`"}}`)
	if err != nil {
		t.Fatalf("desktop.Ops.Invoke paper.get: %v", err)
	}
	opsCanon := canonicalJSON(t, []byte(opsOutStr))
	cliOut := h.invokeCLI(ctx, "paper.get", `{"selector":{"id":"`+pubID+`"}}`, []string{pubID})
	if !cliOut.ok || cliOut.bodyJSON != opsCanon {
		t.Fatalf("desktop.Ops.Invoke vs CLI mismatch:\ndesktop: %s\ncli: %s", opsCanon, cliOut.bodyJSON)
	}

	// Single-surface op succeeds on Desktop and is denied on disabled surfaces.
	eSingle, _ := h.reg.Get("dialog.pick")
	tcSingle := parityCase{
		name:      "desktop_only",
		profile:   localOwnerProfile(),
		inputJSON: `{}`,
	}
	oDesktop := h.invokeDesktop(ctx, eSingle.Spec.Name, tcSingle.inputJSON)
	assertOutcomesAgree(t, eSingle.Spec.Name, tcSingle.name, []transportOutcome{oDesktop}, "")
	assertDisabledSurfacesDenied(t, h, ctx, eSingle, tcSingle)

	// LocalOnly op succeeds locally across all four surfaces, and is denied remotely.
	eLocal, _ := h.reg.Get("tag.touch")
	tcRemote := parityCase{
		name:      "remote_denied",
		profile:   remoteReadProfile(),
		inputJSON: `{"name":"ml"}`,
	}
	assertDisabledSurfacesDenied(t, h, ctx, eLocal, tcRemote)

	h.setProfile(localOwnerProfile())
	outcomes := []transportOutcome{
		h.invokeDesktop(ctx, eLocal.Spec.Name, `{"name":"ml"}`),
		h.invokeCLI(ctx, eLocal.Spec.Name, `{"name":"ml"}`, nil),
		h.invokeMCP(ctx, eLocal, `{"name":"ml"}`),
		h.invokeHTTP(ctx, eLocal.Spec.Name, `{"name":"ml"}`),
	}
	assertOutcomesAgree(t, eLocal.Spec.Name, "local_all", outcomes, "")
	if !strings.Contains(outcomes[0].bodyJSON, `"touched":"ml"`) {
		t.Fatalf("unexpected local write outcome: %s", outcomes[0].bodyJSON)
	}
	mu.Lock()
	gotRecorded := len(recorded)
	mu.Unlock()
	if gotRecorded != 4 {
		t.Fatalf("expected 4 side-effect writes across all 4 transports, got %d (%v)", gotRecorded, recorded)
	}
}
