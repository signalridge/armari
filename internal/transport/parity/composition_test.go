package parity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/desktop"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

type compositionRootFixtures struct {
	paperID         string
	paper2ID        string
	trashPaperID    string
	citeKey         string
	attID           string
	realPDFAttID    string
	linkedAttID     string
	relinkAttID     string
	mdAttID         string
	noteID          string
	annID           string
	tagID           string
	colID           string
	col2ID          string
	sfID            string
	subID           string
	subUpdateID     string
	feedEntryID     string
	doneJobID       string
	cancelJobID     string
	retryJobID      string
	approvalID      string
	libraryID       string
	libraryDir      string
	cfgRev          string
	samplePDF       string
	relinkTarget    string
	sampleBib       string
	sampleCSL       string
	sampleZoteroCSV string
	exportAnnotPDF  string
	col2BibPath     string
	skillsDir       string
	confirmPaper    string
	updatePaper     string
	attachPaper     string
	metaPaper       string
	tokenID         string
	revokeTokenID   string
	passkeyID       string
	oauthClientID   string
	syncRemoteID    string
	syncConflictID  int64
}

// TestProductionCompositionRootAllOpsWired builds the single production
// composition root, resident.Host, in its two production configurations
// (headless `armari serve`, and the desktop runtime which adds the shell,
// clipboard and locale capabilities) against a parity-seeded temporary
// library and asserts that every registered
// operation passes pre-dispatch validation, enters its real handler, and never
// fails with CodeUnavailable (missing dependency) or pre-dispatch rejection.
func TestProductionCompositionRootAllOpsWired(t *testing.T) {
	ctx := context.Background()

	type rootCase struct {
		name      string
		transport op.Transport
		build     func(t *testing.T, dataDir, libDir, cfgPath string) (*op.Registry, *store.DB, string, string, string, func())
	}

	roots := []rootCase{
		{
			name:      "resident_host_headless",
			transport: op.TransportCLI,
			build: func(t *testing.T, dataDir, libDir, cfgPath string) (*op.Registry, *store.DB, string, string, string, func()) {
				bus := event.NewBus(event.Options{})
				cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
				if err != nil {
					t.Fatalf("config.Open: %v", err)
				}
				secStore := secret.NewStore(secret.NewMemoryBackend())
				_ = secStore.Set(ctx, secret.SlotLLMAPIKey, "composition-test-secret")
				exePath, _ := os.Executable()
				libRouter, err := resident.NewHost(ctx, dataDir, libDir, "1.0.0-test", resident.HostOptions{
					CfgMgr:       cfgMgr,
					SecStore:     secStore,
					Bus:          bus,
					MCPCLIPath:   exePath,
					MCPConfigGen: mcpserver.GenerateClientSnippetDTOs,
					Headless:     true,
					StartRuntime: true,
				})
				if err != nil {
					_ = cfgMgr.Close()
					t.Fatalf("resident.NewHost: %v", err)
				}
				lib, err := libRouter.Resolve(ctx, "")
				if err != nil {
					libRouter.CloseAll()
					_ = cfgMgr.Close()
					t.Fatalf("libRouter.Resolve: %v", err)
				}
				var approvalID string
				if lib.Container.Device != nil {
					if rec, aerr := lib.Container.Device.ApproveOutbound(ctx, lib.Container.LibraryID, "llm", "https://api.example.com"); aerr == nil {
						approvalID = rec.ID
					}
				}
				cleanup := func() {
					libRouter.CloseAll()
					_ = cfgMgr.Close()
				}
				return lib.Reg, lib.DB, lib.Container.LibraryID, cfgMgr.Snapshot().Revision, approvalID, cleanup
			},
		},
		{
			name:      "resident_host_desktop",
			transport: op.TransportDesktop,
			build: func(t *testing.T, dataDir, libDir, _ string) (*op.Registry, *store.DB, string, string, string, func()) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("ARMARI_CONFIG", "")
				t.Setenv("ARMARI_DATA_DIR", dataDir)
				t.Setenv("ARMARI_LIBRARY_DIR", libDir)
				t.Setenv("ARMARI_SECRET_STORE", "memory")

				rt := shell.NewDesktopRuntime(desktop.NewHostBridge())
				if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
					t.Fatalf("DesktopRuntime.Start: %v", err)
				}
				c := rt.Container()
				if c.Secrets != nil {
					_ = c.Secrets.Set(ctx, secret.SlotLLMAPIKey, "composition-test-secret")
				}
				var approvalID string
				if c.Device != nil {
					if rec, aerr := c.Device.ApproveOutbound(ctx, c.LibraryID, "llm", "https://api.example.com"); aerr == nil {
						approvalID = rec.ID
					}
				}
				cleanup := func() {
					stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = rt.Stop(stopCtx)
				}
				return rt.OpRegistry(), c.DB, c.LibraryID, c.Config.Snapshot().Revision, approvalID, cleanup
			},
		},
	}

	for _, rc := range roots {
		t.Run(rc.name, func(t *testing.T) {
			// Positive wiring test exercises all registered ops including sync;
			// opt into the remote_sync feature flag for this subtest.
			t.Setenv("ARMARI_FEATURE_REMOTE_SYNC", "1")
			tmp := t.TempDir()
			dataDir := filepath.Join(tmp, "data")
			libDir := filepath.Join(tmp, "lib")
			cfgPath := filepath.Join(tmp, "config.toml")

			db, err := store.Open(ctx, dataDir, store.Options{})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			seeded, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{
				NumPapers:           3,
				AttachmentsPerPaper: 1,
				WithNotes:           true,
				WithTags:            true,
				WithCollections:     true,
			})
			if err != nil {
				_ = db.Close()
				t.Fatalf("testkit.SeedLibrary: %v", err)
			}
			// Soft-delete the third paper with a recent timestamp so startup trash_purge
			// does not purge it and paper.restore / paper.purge operate on a live trash row.
			trashPaperID := seeded.Papers[2].Paper.ID
			if _, err := db.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = ? WHERE id = ?`, time.Now().UTC().UnixMilli(), trashPaperID); err != nil {
				_ = db.Close()
				t.Fatalf("mark trash paper: %v", err)
			}
			_ = db.Close()

			// Register a default library binding + auth fixtures in device.db so both serve
			// and desktop exercise real device-backed privacy, approval, token, passkey, and audit ops.
			dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
			if err != nil {
				t.Fatalf("device.Open: %v", err)
			}
			regLib, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
				Name:          "default",
				LibraryUUID:   testkit.LibraryUUIDAt(t, dataDir),
				DBPath:        filepath.Join(dataDir, "armari.db"),
				AttachmentDir: libDir,
			})
			if err != nil {
				_ = dev.Close()
				t.Fatalf("dev.RegisterLibrary: %v", err)
			}
			seedPAT, err := dev.IssuePAT(ctx, device.IssuePATInput{
				LibraryID: regLib.ID,
				Label:     "comp-parent-pat",
				Scopes:    []string{device.ScopeRead, device.ScopeContent},
				TTL:       30 * 24 * time.Hour,
			})
			if err != nil {
				_ = dev.Close()
				t.Fatalf("dev.IssuePAT parent: %v", err)
			}
			revokePAT, err := dev.IssuePAT(ctx, device.IssuePATInput{
				LibraryID: regLib.ID,
				Label:     "comp-revoke-pat",
				Scopes:    []string{device.ScopeRead},
				TTL:       30 * 24 * time.Hour,
			})
			if err != nil {
				_ = dev.Close()
				t.Fatalf("dev.IssuePAT revoke: %v", err)
			}
			ownerCredHash := device.HashToken("comp-owner-secret")
			if _, err := dev.SetOwnerCredentialHash(ctx, ownerCredHash); err != nil {
				_ = dev.Close()
				t.Fatalf("dev.SetOwnerCredentialHash: %v", err)
			}
			seedPK, err := dev.StorePasskey(ctx, device.StorePasskeyInput{
				CredentialID:   "comp-passkey-cred",
				OwnerCredHash:  ownerCredHash,
				Label:          "comp-passkey",
				CredentialJSON: []byte(`{"id":"Y29tcC1wYXNza2V5"}`),
			})
			if err != nil {
				_ = dev.Close()
				t.Fatalf("dev.StorePasskey: %v", err)
			}
			seedOAuthClient, err := dev.UpsertOAuthClient(ctx, device.OAuthClientRecord{
				ClientID:                "comp-oauth-client",
				Kind:                    device.OAuthClientPreregistered,
				Name:                    "Composition Root Seed Client",
				RedirectURIs:            []string{"https://example.invalid/oauth/callback"},
				TokenEndpointAuthMethod: "none",
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				Scopes:                  []string{device.ScopeRead, device.ScopeContent},
			})
			if err != nil {
				_ = dev.Close()
				t.Fatalf("dev.UpsertOAuthClient: %v", err)
			}
			if err := dev.RecordAudit(ctx, device.AuditEntry{
				LibraryID:   regLib.ID,
				Subject:     "pat:comp",
				OpName:      "paper.get",
				OutcomeCode: "ok",
			}); err != nil {
				_ = dev.Close()
				t.Fatalf("dev.RecordAudit: %v", err)
			}
			_ = dev.Close()

			samplePDF := filepath.Join(tmp, "sample.pdf")
			convertPDF := filepath.Join(tmp, "convert.pdf")
			relinkPDF := filepath.Join(tmp, "relink.pdf")
			relinkTarget := filepath.Join(tmp, "relink_target.pdf")
			sampleMD := filepath.Join(tmp, "sample.md")
			sampleBib := filepath.Join(tmp, "sample.bib")
			sampleCSLPath := filepath.Join(tmp, "sample.csl")
			seedUserStyles(t, filepath.Join(dataDir, "styles"))
			sampleZoteroCSV := filepath.Join(tmp, "sample_zotero.csv")
			realSamplePDF := filepath.Join(tmp, "real_sample.pdf")
			realPDFBytes, rErr := os.ReadFile(testkit.Fixture(t, "pdf/sample_paper.pdf"))
			if rErr != nil {
				t.Fatalf("read testdata/pdf/sample_paper.pdf: %v", rErr)
			}
			_ = os.WriteFile(realSamplePDF, realPDFBytes, 0o644)
			_ = os.WriteFile(samplePDF, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644)
			_ = os.WriteFile(convertPDF, []byte("%PDF-1.4\n% convert\n%%EOF\n"), 0o644)
			_ = os.WriteFile(relinkPDF, []byte("%PDF-1.4\n% relink\n%%EOF\n"), 0o644)
			_ = os.WriteFile(relinkTarget, []byte("%PDF-1.4\n% relink target\n%%EOF\n"), 0o644)
			_ = os.WriteFile(sampleMD, []byte("# Smoke Note\n\nBody.\n"), 0o644)
			_ = os.WriteFile(sampleCSLPath, []byte(sampleCSL("composition-style")), 0o644)
			_ = os.WriteFile(sampleBib, []byte("@article{smoke2026, title={Smoke Paper}, author={Doe, Jane}, year={2026}}\n"), 0o644)
			_ = os.WriteFile(sampleZoteroCSV, []byte("Key,Item Type,Publication Year,Author,Title,Publication Title,DOI,Manual Tags,Collections\nZSMOKE1,journalArticle,2026,\"Doe, Jane\",Zotero Smoke Paper,Nature,10.5555/zotero-smoke,ml,AI\n"), 0o644)

			reg, liveDB, libraryID, cfgRev, approvalID, cleanup := rc.build(t, dataDir, libDir, cfgPath)
			defer cleanup()

			entries := reg.List()
			if len(entries) < 80 {
				t.Fatalf("expected >= 80 registered ops, got %d", len(entries))
			}

			caller := op.Caller{
				Transport:    rc.transport,
				Locality:     op.LocalityLocal,
				LibraryID:    libraryID,
				Principal:    "owner",
				ClientID:     "composition-root-test",
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: rc.transport == op.TransportDesktop},
				AllowPrivate: true,
				AllowTrash:   true,
			}

			seedInvoke := func(name string, in any, dst any) {
				t.Helper()
				raw, merr := json.Marshal(in)
				if merr != nil {
					t.Fatalf("marshal seed %s: %v", name, merr)
				}
				res, ierr := reg.Invoke(ctx, caller, name, raw)
				if ierr != nil {
					t.Fatalf("seed %s failed: %v", name, ierr)
				}
				if dst != nil {
					if uerr := json.Unmarshal(res.JSON, dst); uerr != nil {
						t.Fatalf("unmarshal seed %s: %v", name, uerr)
					}
				}
			}

			pub := seeded.Papers[0].Paper
			pub2 := seeded.Papers[1].Paper
			att := seeded.Papers[0].Attachments[0]

			var confirmP, updateP, attachP, metaP ops.PaperGetOut
			seedInvoke("paper.create", ops.PaperCreateIn{Title: "Comp Confirm Target"}, &confirmP)
			seedInvoke("paper.create", ops.PaperCreateIn{Title: "Comp Update Target"}, &updateP)
			seedInvoke("paper.create", ops.PaperCreateIn{Title: "Comp Attach Target"}, &attachP)
			seedInvoke("paper.create", ops.PaperCreateIn{Title: "Comp Meta Target"}, &metaP)

			var seededNote ops.NoteItemView
			seedInvoke("note.create", ops.NoteCreateIn{Selector: op.Selector{ID: attachP.ID}, BodyMD: "Seeded comp note"}, &seededNote)
			var seededSF ops.SmartFilterView
			seedInvoke("smart-filter.create", ops.SmartFilterCreateIn{Name: "Comp Seed SF", Query: "tag:ml"}, &seededSF)
			var seededAnn ops.AnnotationView
			seedInvoke("annotation.create", ops.AnnotationCreateIn{
				AttachmentID: att.ID,
				Type:         "highlight",
				Text:         "Seeded comp annotation",
				Page:         1,
			}, &seededAnn)
			var seededLinked, seededRelink, seededMD, seededRealPDF ops.AttachmentDetailView
			seedInvoke("attachment.import", ops.AttachmentImportIn{
				Selector: op.Selector{ID: attachP.ID},
				Path:     realSamplePDF,
				Role:     "main",
				LinkMode: "managed",
			}, &seededRealPDF)
			seedInvoke("attachment.import", ops.AttachmentImportIn{
				Selector: op.Selector{ID: attachP.ID},
				Path:     convertPDF,
				Role:     "other",
				LinkMode: "linked",
			}, &seededLinked)
			seedInvoke("attachment.import", ops.AttachmentImportIn{
				Selector: op.Selector{ID: attachP.ID},
				Path:     relinkPDF,
				Role:     "other",
				LinkMode: "linked",
			}, &seededRelink)
			seedInvoke("attachment.import", ops.AttachmentImportIn{
				Selector: op.Selector{ID: attachP.ID},
				Path:     sampleMD,
				Role:     "other",
				LinkMode: "linked",
			}, &seededMD)

			var seededSub, seededSubUpdate struct {
				Subscription struct {
					ID string `json:"id"`
				} `json:"subscription"`
			}
			seedInvoke("subscription.create", map[string]any{
				"requestId": "comp-seed-sub",
				"name":      "Comp Seed Feed",
				"kind":      "rss",
				"feedUrl":   "https://example.invalid/feed.xml",
			}, &seededSub)
			seedInvoke("subscription.create", map[string]any{
				"requestId": "comp-seed-sub-update",
				"name":      "Comp Update Feed",
				"kind":      "rss",
				"feedUrl":   "https://example.invalid/feed-update.xml",
			}, &seededSubUpdate)
			seedInvoke("collection-bib.set", map[string]any{
				"requestId":    "comp-seed-colbib",
				"libraryId":    libraryID,
				"collectionId": seeded.Collections[0].ID,
				"targetPath":   filepath.Join(tmp, "seeded-col.bib"),
			}, nil)

			feedEntryID := "comp-feed-entry-1"
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO feed_entries (id, subscription_id, external_id, title, abstract, authors, url, published_at, fetched_at)
				VALUES (?, ?, 'guid-1', 'Comp Feed Paper', 'Feed abstract', '[]', 'https://example.invalid/feed-1', 1700000000000, 1700000000000)
			`, feedEntryID, seededSub.Subscription.ID); err != nil {
				t.Fatalf("seed feed_entries: %v", err)
			}
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO extractions (id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at)
				VALUES ('comp-ext-1', ?, 'paper_card', 1, 'test-model', 'comp-hash-1', '{"problem":"Comp problem","method":"Comp method","findings":["Finding A"]}', '[]', 1700000000000)
			`, pub.ID); err != nil {
				t.Fatalf("seed extraction: %v", err)
			}
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
				VALUES (?, 'paper_card', 'problem', 'set', '"Edited problem"', 1, 1700000000000)
			`, pub.ID); err != nil {
				t.Fatalf("seed extraction_edit: %v", err)
			}
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO refs (id, paper_id, ordinal, raw, title, year, doi, matched_paper_id)
				VALUES ('comp-ref-1', ?, 1, 'Seeded local reference to paper 2', ?, 2024, ?, ?)
			`, pub.ID, pub2.Title, pub2.DOI, pub2.ID); err != nil {
				t.Fatalf("seed refs: %v", err)
			}
			nowRFC3339 := time.Now().UTC().Format(time.RFC3339)
			nowMs := time.Now().UTC().UnixMilli()
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO river_job (id, state, attempt, max_attempts, created_at, finalized_at, scheduled_at, priority, args, kind, queue, metadata, errors)
				VALUES
					(9101, 'completed', 1, 3, ?, ?, ?, 1, '{"paperId":"`+pub.ID+`"}', 'identify', 'local', '{}', '[]'),
					(9102, 'available', 0, 3, ?, NULL, ?, 1, '{"paperId":"`+pub.ID+`"}', 'identify', 'local', '{}', '[]'),
					(9103, 'discarded', 3, 3, ?, ?, ?, 1, '{"paperId":"`+pub.ID+`"}', 'identify', 'local', '{}', '[]')
			`, nowRFC3339, nowRFC3339, nowRFC3339, nowRFC3339, nowRFC3339, nowRFC3339, nowRFC3339, nowRFC3339); err != nil {
				t.Fatalf("seed river_job: %v", err)
			}
			if _, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO sched_jobs (river_job_id, kind, paper_id, doc_key, dedupe_key, created_at, updated_at)
				VALUES
					(9101, 'identify', ?, ?, 'comp-job-done', ?, ?),
					(9102, 'identify', ?, ?, 'comp-job-avail', ?, ?),
					(9103, 'identify', ?, ?, 'comp-job-failed', ?, ?)
			`, pub.ID, pub.ID, nowMs, nowMs, pub.ID, pub.ID, nowMs, nowMs, pub.ID, pub.ID, nowMs, nowMs); err != nil {
				t.Fatalf("seed sched_jobs: %v", err)
			}

			var seededSyncRem struct {
				Remote struct {
					ID string `json:"id"`
				} `json:"remote"`
			}
			seedInvoke("sync-remote.create", map[string]any{
				"requestId": "comp-seed-sync-rem",
				"kind":      "webdav",
				"url":       "https://dav.example.com/comp-seed",
			}, &seededSyncRem)
			syncConflictRes, err := liveDB.Writer().ExecContext(ctx, `
				INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
				VALUES (?, 'paper', ?, 'title', 'Kept Title', 'Discarded Title', 'remote', ?)
			`, seededSyncRem.Remote.ID, pub.ID, nowMs)
			if err != nil {
				t.Fatalf("seed sync_conflicts: %v", err)
			}
			syncConflictID, err := syncConflictRes.LastInsertId()
			if err != nil {
				t.Fatalf("seed sync_conflicts lastInsertId: %v", err)
			}

			fx := compositionRootFixtures{
				paperID:         pub.ID,
				paper2ID:        pub2.ID,
				trashPaperID:    trashPaperID,
				citeKey:         pub.CitationKey,
				attID:           att.ID,
				realPDFAttID:    seededRealPDF.ID,
				linkedAttID:     seededLinked.ID,
				relinkAttID:     seededRelink.ID,
				mdAttID:         seededMD.ID,
				noteID:          seededNote.ID,
				annID:           seededAnn.ID,
				tagID:           seeded.Tags[0].ID,
				colID:           seeded.Collections[0].ID,
				col2ID:          seeded.Collections[1].ID,
				sfID:            seededSF.ID,
				subID:           seededSub.Subscription.ID,
				subUpdateID:     seededSubUpdate.Subscription.ID,
				feedEntryID:     feedEntryID,
				doneJobID:       "river:9101",
				cancelJobID:     "river:9102",
				retryJobID:      "river:9103",
				approvalID:      approvalID,
				libraryID:       libraryID,
				libraryDir:      libDir,
				cfgRev:          cfgRev,
				samplePDF:       samplePDF,
				relinkTarget:    relinkTarget,
				sampleBib:       sampleBib,
				sampleCSL:       sampleCSLPath,
				sampleZoteroCSV: sampleZoteroCSV,
				exportAnnotPDF:  filepath.Join(tmp, "comp-annotated.pdf"),
				col2BibPath:     filepath.Join(tmp, "dryrun-col2.bib"),
				skillsDir:       filepath.Join(tmp, "skills"),
				confirmPaper:    confirmP.ID,
				updatePaper:     updateP.ID,
				attachPaper:     attachP.ID,
				metaPaper:       metaP.ID,
				tokenID:         seedPAT.Record.ID,
				revokeTokenID:   revokePAT.Record.ID,
				passkeyID:       seedPK.ID,
				oauthClientID:   seedOAuthClient.ClientID,
				syncRemoteID:    seededSyncRem.Remote.ID,
				syncConflictID:  syncConflictID,
			}

			authOpsSeen := make(map[string]bool)
			invokedCount := 0
			invokedOps := make(map[string]bool, len(entries))
			for _, entry := range entries {
				if !compositionRootSurfaceAllowed(entry.Spec.Surfaces, rc.transport) {
					continue
				}
				invokedCount++
				invokedOps[entry.Spec.Name] = true
				rawInput := smokeInputForCompositionRoot(t, entry, fx)
				invRes, invErr := reg.Invoke(ctx, caller, entry.Spec.Name, rawInput)
				if invErr == nil {
					if strings.HasPrefix(entry.Spec.Name, "token.") ||
						strings.HasPrefix(entry.Spec.Name, "passkey.") ||
						strings.HasPrefix(entry.Spec.Name, "audit.") ||
						strings.HasPrefix(entry.Spec.Name, "oauth-client.") {
						authOpsSeen[entry.Spec.Name] = true
					}
					if entry.Spec.Name == "app.get" {
						var appOut ops.AppGetOut
						if uerr := json.Unmarshal(invRes.JSON, &appOut); uerr != nil {
							t.Fatalf("unmarshal app.get output: %v", uerr)
						}
						wantHeadless := rc.name == "resident_host_headless"
						if appOut.Capabilities.Headless != wantHeadless {
							t.Fatalf("%s app.get capabilities.headless = %v, want %v", rc.name, appOut.Capabilities.Headless, wantHeadless)
						}
					}
					continue
				}
				coded := errs.FromError(invErr)
				msg := coded.Message

				// 1. NEVER allow missing dependency (CodeUnavailable), except River job
				//    short-wait skips caused by offline mode or unconfigured LLM (which prove
				//    both the handler AND the real River worker executed end-to-end).
				if coded.Code == errs.CodeUnavailable && !isAllowedCompositionRootRuntimeSkip(entry.Spec.Name, coded) {
					t.Errorf("op %q returned CodeUnavailable (missing dependency): %v (input=%s)", entry.Spec.Name, invErr, string(rawInput))
					continue
				}
				// 2. NEVER allow any pre-dispatch rejection from op.Registry.Invoke.
				if strings.Contains(msg, "invalid operation input") ||
					strings.Contains(msg, "does not support dryRun") ||
					strings.Contains(msg, "expectedRevision is required") ||
					strings.Contains(msg, "unknown member") ||
					strings.Contains(msg, "missing required") {
					t.Errorf("op %q was rejected pre-dispatch (%s): %v (input=%s)", entry.Spec.Name, coded.Code, invErr, string(rawInput))
					continue
				}
				// 3. Only allow explicitly expected post-handler domain outcomes
				//    in an offline, headless test environment.
				if !isAllowedCompositionRootHandlerErr(entry.Spec.Name, coded) &&
					!isAllowedCompositionRootRuntimeSkip(entry.Spec.Name, coded) {
					t.Errorf("op %q returned unexpected error (%s): %v (input=%s)", entry.Spec.Name, coded.Code, invErr, string(rawInput))
				}
			}
			if invokedCount < 90 {
				t.Fatalf("expected >= 90 invoked ops for %s, got %d", rc.name, invokedCount)
			}
			for _, requiredOp := range []string{
				"discover.list",
				"discover.search",
				"subscription.list",
				"subscription.get",
				"subscription.create",
				"subscription.update",
				"subscription.delete",
				"subscription.refresh",
				"feed.list",
				"feed.update",
				"feed.add",
				"scrape.site",
				"scholar.search",
				"collection-bib.list",
				"collection-bib.get",
				"collection-bib.set",
				"collection-bib.delete",
				"collection-bib.sync",
				"skill.list",
				"skill.install",
				"skill.uninstall",
				"sync.get",
				"sync.run",
				"sync.download",
				"sync-remote.list",
				"sync-remote.create",
				"sync-remote.update",
				"sync-remote.delete",
				"sync-remote.check",
				"sync-conflict.list",
				"sync-conflict.resolve",
			} {
				if !invokedOps[requiredOp] {
					t.Errorf("required op %q was not invoked on %s", requiredOp, rc.name)
				}
			}
			var linkedPaperID string
			if err := liveDB.Reader().QueryRowContext(ctx, `SELECT COALESCE(paper_id, '') FROM feed_entries WHERE id = ?`, fx.feedEntryID).Scan(&linkedPaperID); err != nil {
				t.Fatalf("verify feed.add created library paper on %s: %v", rc.name, err)
			}
			if linkedPaperID == "" {
				t.Fatalf("expected feed.add through %s to link feed entry %s to a newly created paper", rc.name, fx.feedEntryID)
			}
			for _, authOp := range []string{
				"token.create", "token.issue", "token.list", "token.revoke",
				"passkey.list", "passkey.revoke", "passkey.bootstrap", "audit.list",
				"oauth-client.list", "oauth-client.create", "oauth-client.revoke",
			} {
				if !authOpsSeen[authOp] {
					t.Errorf("auth op %q was not invoked successfully through %s", authOp, rc.name)
				}
			}
		})
	}
}

// TestProductionCompositionRootSyncOnlineExecution verifies that in online+approved
// mode through the single production root (resident.Host) in both its
// headless and desktop configurations, sync-remote.check, sync.run (real River syncWorker),
// sync.download (real ProviderPool), and sync.get succeed end-to-end.
func TestProductionCompositionRootSyncOnlineExecution(t *testing.T) {
	ctx := context.Background()

	type rootCase struct {
		name      string
		transport op.Transport
		build     func(t *testing.T, dataDir, libDir, cfgPath string) (*op.Registry, string, func())
	}
	roots := []rootCase{
		{
			name:      "resident_host_headless",
			transport: op.TransportCLI,
			build: func(t *testing.T, dataDir, libDir, cfgPath string) (*op.Registry, string, func()) {
				bus := event.NewBus(event.Options{})
				cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
				if err != nil {
					t.Fatalf("config.Open: %v", err)
				}
				secStore := secret.NewStore(secret.NewMemoryBackend())
				exePath, _ := os.Executable()
				libRouter, err := resident.NewHost(ctx, dataDir, libDir, "1.0.0-test", resident.HostOptions{
					CfgMgr:       cfgMgr,
					SecStore:     secStore,
					Bus:          bus,
					MCPCLIPath:   exePath,
					MCPConfigGen: mcpserver.GenerateClientSnippetDTOs,
					Headless:     true,
					StartRuntime: true,
				})
				if err != nil {
					_ = cfgMgr.Close()
					t.Fatalf("resident.NewHost: %v", err)
				}
				lib, err := libRouter.Resolve(ctx, "")
				if err != nil {
					libRouter.CloseAll()
					_ = cfgMgr.Close()
					t.Fatalf("libRouter.Resolve: %v", err)
				}
				return lib.Reg, lib.Container.LibraryID, func() {
					libRouter.CloseAll()
					_ = cfgMgr.Close()
				}
			},
		},
		{
			name:      "resident_host_desktop",
			transport: op.TransportDesktop,
			build: func(t *testing.T, dataDir, libDir, _ string) (*op.Registry, string, func()) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("ARMARI_CONFIG", "")
				t.Setenv("ARMARI_DATA_DIR", dataDir)
				t.Setenv("ARMARI_LIBRARY_DIR", libDir)
				t.Setenv("ARMARI_SECRET_STORE", "memory")

				rt := shell.NewDesktopRuntime(desktop.NewHostBridge())
				if err := rt.Start(ctx, "1.0.0-test", false); err != nil {
					t.Fatalf("DesktopRuntime.Start: %v", err)
				}
				c := rt.Container()
				return rt.OpRegistry(), c.LibraryID, func() {
					stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = rt.Stop(stopCtx)
				}
			},
		},
	}

	for _, rc := range roots {
		t.Run(rc.name, func(t *testing.T) {
			// Online sync E2E explicitly exercises sync execution with remote_sync enabled.
			t.Setenv("ARMARI_FEATURE_REMOTE_SYNC", "1")
			var hits atomic.Int32
			var mu sync.Mutex
			files := make(map[string][]byte)
			etags := make(map[string]string)
			davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch r.Method {
				case "PROPFIND":
					w.Header().Set("Content-Type", "application/xml; charset=utf-8")
					w.WriteHeader(http.StatusMultiStatus)
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`))
				case "MKCOL":
					w.WriteHeader(http.StatusCreated)
				case http.MethodGet:
					mu.Lock()
					data, ok := files[r.URL.Path]
					etag := etags[r.URL.Path]
					mu.Unlock()
					if !ok {
						http.NotFound(w, r)
						return
					}
					w.Header().Set("ETag", etag)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(data)
				case http.MethodPut:
					var buf [256 * 1024]byte
					n, _ := r.Body.Read(buf[:])
					mu.Lock()
					files[r.URL.Path] = append([]byte(nil), buf[:n]...)
					etags[r.URL.Path] = `"v1"`
					mu.Unlock()
					w.Header().Set("ETag", `"v1"`)
					w.WriteHeader(http.StatusCreated)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer davSrv.Close()

			tmp := t.TempDir()
			dataDir := filepath.Join(tmp, "data")
			libDir := filepath.Join(tmp, "lib")
			cfgPath := filepath.Join(tmp, "config.toml")

			db, err := store.Open(ctx, dataDir, store.Options{})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			seeded, err := testkit.SeedLibrary(ctx, db, libDir, testkit.LibraryConfig{
				NumPapers:       1,
				WithCollections: true,
			})
			if err != nil {
				_ = db.Close()
				t.Fatalf("SeedLibrary: %v", err)
			}
			_ = db.Close()

			dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
			if err != nil {
				t.Fatalf("device.Open: %v", err)
			}
			if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
				Name:          "default",
				LibraryUUID:   testkit.LibraryUUIDAt(t, dataDir),
				DBPath:        filepath.Join(dataDir, "armari.db"),
				AttachmentDir: libDir,
				NetworkMode:   device.NetworkIdentifiersOnly,
			}); err != nil {
				_ = dev.Close()
				t.Fatalf("RegisterLibrary: %v", err)
			}
			_ = dev.Close()

			reg, libraryID, cleanup := rc.build(t, dataDir, libDir, cfgPath)
			defer cleanup()

			caller := op.Caller{
				Transport:    rc.transport,
				Locality:     op.LocalityLocal,
				LibraryID:    libraryID,
				Principal:    "owner",
				ClientID:     "composition-sync-e2e",
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: rc.transport == op.TransportDesktop},
				AllowPrivate: true,
				AllowTrash:   true,
			}

			invoke := func(name string, in any) []byte {
				t.Helper()
				raw, err := json.Marshal(in)
				if err != nil {
					t.Fatalf("marshal %s: %v", name, err)
				}
				res, err := reg.Invoke(ctx, caller, name, raw)
				if err != nil {
					t.Fatalf("invoke %s failed: %v", name, err)
				}
				return res.JSON
			}

			invoke("approval.grant", map[string]any{
				"libraryId": libraryID,
				"purpose":   device.PurposeSync,
				"targetUrl": davSrv.URL,
			})

			remRaw := invoke("sync-remote.create", map[string]any{
				"requestId": "comp-e2e-rem",
				"kind":      "webdav",
				"url":       davSrv.URL + "/armari",
			})
			var remOut struct {
				Remote struct {
					ID string `json:"id"`
				} `json:"remote"`
			}
			if err := json.Unmarshal(remRaw, &remOut); err != nil || remOut.Remote.ID == "" {
				t.Fatalf("decode sync-remote.create: %s err=%v", remRaw, err)
			}

			checkRaw := invoke("sync-remote.check", map[string]any{"id": remOut.Remote.ID})
			var checkOut struct {
				Visibility string `json:"visibility"`
			}
			if err := json.Unmarshal(checkRaw, &checkOut); err != nil || checkOut.Visibility != "private" {
				t.Fatalf("unexpected sync-remote.check: %s err=%v", checkRaw, err)
			}

			runRaw := invoke("sync.run", map[string]any{
				"requestId": "comp-e2e-sync-run",
				"remoteId":  remOut.Remote.ID,
			})
			var runOut struct {
				JobID string `json:"jobId"`
				Done  bool   `json:"done"`
			}
			if err := json.Unmarshal(runRaw, &runOut); err != nil {
				t.Fatalf("decode sync.run: %s err=%v", runRaw, err)
			}
			if !runOut.Done && runOut.JobID != "" {
				invoke("job.wait", map[string]any{"id": runOut.JobID, "timeoutMs": 10000})
			}

			// Verify River syncWorker executed and updated remote lastSyncRev.
			deadline := time.Now().Add(10 * time.Second)
			var synced bool
			for time.Now().Before(deadline) {
				getRaw := invoke("sync.get", map[string]any{"probeTools": false})
				var getOut struct {
					Remotes []struct {
						ID          string `json:"id"`
						LastSyncRev string `json:"lastSyncRev"`
					} `json:"remotes"`
				}
				if err := json.Unmarshal(getRaw, &getOut); err == nil {
					for _, r := range getOut.Remotes {
						if r.ID == remOut.Remote.ID && r.LastSyncRev != "" {
							synced = true
							break
						}
					}
				}
				if synced {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !synced || hits.Load() == 0 {
				t.Fatalf("expected sync.run through %s to execute via River syncWorker (synced=%v hits=%d)", rc.name, synced, hits.Load())
			}

			invoke("sync.download", map[string]any{
				"remoteId":     remOut.Remote.ID,
				"collectionId": seeded.Collections[0].ID,
			})
		})
	}
}

func isAllowedCompositionRootRuntimeSkip(opName string, coded *errs.Error) bool {
	if opName == "subscription.refresh" {
		return coded.Code == errs.CodePolicyDenied &&
			strings.Contains(coded.Message, "subscription refresh job skipped:") &&
			strings.Contains(coded.Message, "network mode is offline")
	}
	if coded.Code != errs.CodeUnavailable {
		return false
	}
	switch opName {
	case "extraction.run":
		return strings.Contains(coded.Message, "extraction job skipped: LLM provider not configured")
	case "attachment.parse":
		// The composition root has no layout service configured: the dry run reports that, after
		// the attachment checks passed.
		return strings.Contains(coded.Message, "no layout parser (MinerU, PaddleOCR or Docling)")
	case "scrape.run":
		return strings.Contains(coded.Message, "scrape job skipped: privacy: network mode is offline")
	default:
		return false
	}
}

func isAllowedCompositionRootHandlerErr(opName string, coded *errs.Error) bool {
	switch opName {
	// Offline-by-default production library blocks outbound network requests inside the handler.
	case "discover.search", "scrape.search", "scrape.site", "scholar.search", "metadata.candidates",
		"import.identifier", "paper.refresh", "attachment.download", "graph.expand",
		"sync.run", "sync.download", "sync-remote.check":
		return coded.Code == errs.CodePolicyDenied
	// Sign-in is refused by the offline privacy mode before any request; an unknown flow id is not found.
	case "discover-auth.begin":
		return coded.Code == errs.CodePolicyDenied
	case "discover-auth.wait":
		return coded.Code == errs.CodeNotFound
	// Desktop host shell / clipboard are intentionally not ready when mygo.App.IsReady() == false in headless tests.
	case "attachment.open", "attachment.reveal":
		return (coded.Code == errs.CodeUnsupported && strings.Contains(coded.Message, "OS shell file actions require local host GUI support")) ||
			(coded.Code == errs.CodeInternal && strings.Contains(coded.Message, "execute host shell action"))
	case "import.clipboard":
		return (coded.Code == errs.CodeUnsupported && strings.Contains(coded.Message, "clipboard")) ||
			(coded.Code == errs.CodeInternal && strings.Contains(coded.Message, "read clipboard content"))
	// metadata.apply verifies candidateToken issued by an online metadata.candidates lookup.
	case "metadata.apply":
		return coded.Code == errs.CodeConflict || coded.Code == errs.CodeInvalidArgument
	// A single-library composition root refuses to delete its only library.
	case "library.delete":
		return coded.Code == errs.CodeConflict
	default:
		return false
	}
}

func compositionRootSurfaceAllowed(s op.Surfaces, tr op.Transport) bool {
	var pol op.SurfacePolicy
	switch tr {
	case op.TransportDesktop:
		pol = s.Desktop
	case op.TransportCLI:
		pol = s.CLI
	case op.TransportHTTP:
		pol = s.HTTP
	default:
		pol = s.MCP
	}
	return pol.Mode == op.SurfaceOn || pol.Mode == op.SurfaceLocalOnly
}

func smokeInputForCompositionRoot(t *testing.T, entry *op.Operation, fx compositionRootFixtures) []byte {
	t.Helper()
	must := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal smoke input for %s: %v", entry.Spec.Name, err)
		}
		return b
	}

	switch entry.Spec.Name {
	case "graph.get":
		return must(map[string]any{"seeds": []map[string]any{{"id": fx.paperID}}, "depth": 1})
	case "graph.neighbors":
		return must(map[string]any{"selector": map[string]any{"id": fx.paperID}})
	case "graph.paths":
		return must(map[string]any{"from": map[string]any{"id": fx.paperID}, "to": map[string]any{"id": fx.paper2ID}})
	case "graph.context":
		return must(map[string]any{"selector": map[string]any{"id": fx.paperID}})
	case "graph.expand":
		return must(map[string]any{"requestId": "comp-graph-expand", "seeds": []map[string]any{{"id": fx.paperID}}, "direction": "references"})
	case "citation.export":
		return must(map[string]any{"scope": map[string]any{"ids": []string{fx.paperID}}, "format": "bibtex"})
	case "citation.check":
		return must(map[string]any{"keys": []string{fx.citeKey}})
	case "citation.regenerate":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}, "dryRun": true})
	case "citation-template.set":
		return must(map[string]any{"template": "{author}-{year}", "dryRun": true})
	case "locale.set":
		return must(map[string]any{"tag": "en", "dryRun": true})
	case "privacy.get":
		return must(map[string]any{"libraryId": fx.libraryID})
	case "privacy.set":
		return must(map[string]any{"libraryId": fx.libraryID, "defaultNetworkMode": "offline", "dryRun": true})
	case "mcp-policy.get":
		return must(map[string]any{"libraryId": fx.libraryID})
	case "mcp-policy.set":
		return must(map[string]any{"libraryId": fx.libraryID, "writeEnabled": true, "dryRun": true})
	case "approval.list":
		return must(map[string]any{"libraryId": fx.libraryID})
	case "approval.grant":
		return must(map[string]any{"libraryId": fx.libraryID, "purpose": "llm", "targetUrl": "https://api.example.com", "dryRun": true})
	case "approval.deny":
		return must(map[string]any{"libraryId": fx.libraryID, "purpose": "metadata", "targetUrl": "https://api.example.com", "dryRun": true})
	case "approval.revoke":
		return must(map[string]any{"approvalId": fx.approvalID, "dryRun": true})
	case "secret.get":
		return must(map[string]any{"slot": string(secret.SlotLLMAPIKey)})
	case "secret.set":
		return must(map[string]any{"slot": string(secret.SlotLLMAPIKey), "value": "test-secret", "dryRun": true})
	case "secret.delete":
		return must(map[string]any{"slot": string(secret.SlotLLMAPIKey), "dryRun": true})
	case "secret.rotate":
		return must(map[string]any{"slot": string(secret.SlotLLMAPIKey), "generate": true, "dryRun": true})
	case "setting.get":
		return must(map[string]any{"key": "ui.theme"})
	case "setting.apply":
		return must(map[string]any{"changes": map[string]any{"ui.theme": "light"}, "expectedRevision": fx.cfgRev, "dryRun": true})
	case "library-setting.get":
		return []byte(`{}`)
	case "library.move":
		return must(map[string]any{"targetDir": fx.libraryDir})
	case "library.switch":
		return must(map[string]any{"library": fx.libraryID})
	case "library.rename":
		return must(map[string]any{"library": fx.libraryID, "name": "renamed-smoke", "dryRun": true})
	case "library.delete":
		return must(map[string]any{"library": fx.libraryID, "dryRun": true})
	case "library-setting.set":
		return must(map[string]any{"key": "citekey_template", "value": "{author}-{year}", "dryRun": true})
	case "paper.search":
		return must(map[string]any{"query": "paper"})
	case "paper.related", "paper.outline", "scrape.search":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}})
	case "paper.get-content":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}, "pages": "1"})
	case "paper.grep":
		return must(map[string]any{"papers": []map[string]any{{"id": fx.paperID}}, "query": "retrieval"})
	case "paper.render":
		return must(map[string]any{
			"paper":        map[string]any{"id": fx.attachPaper},
			"attachmentId": fx.realPDFAttID,
			"page":         1,
			"maxEdge":      512,
		})
	case "scrape.apply":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}, "source": "crossref", "title": "Smoke Title", "dryRun": true})
	case "scrape.site":
		return must(map[string]any{"url": "https://example.invalid/paper"})
	case "scholar.search":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}})
	case "collection-bib.list", "collection-bib.sync":
		return must(map[string]any{"libraryId": fx.libraryID})
	case "collection-bib.get":
		return must(map[string]any{"libraryId": fx.libraryID, "collectionId": fx.colID})
	case "collection-bib.set":
		return must(map[string]any{
			"requestId":    "comp-colbib-set",
			"libraryId":    fx.libraryID,
			"collectionId": fx.col2ID,
			"targetPath":   fx.col2BibPath,
			"dryRun":       true,
		})
	case "collection-bib.delete":
		return must(map[string]any{
			"requestId":    "comp-colbib-del",
			"libraryId":    fx.libraryID,
			"collectionId": fx.colID,
			"dryRun":       true,
		})
	case "skill.list":
		return must(map[string]any{"targetDir": fx.skillsDir})
	case "skill.install":
		return must(map[string]any{"requestId": "comp-skill-inst", "targetDir": fx.skillsDir, "dryRun": true})
	case "skill.uninstall":
		return must(map[string]any{"requestId": "comp-skill-uninst", "targetDir": fx.skillsDir, "dryRun": true})
	case "scrape.run":
		return must(map[string]any{"requestId": "comp-scrape-run", "scope": map[string]any{"ids": []string{fx.paperID}}})
	case "search.suggest":
		return must(map[string]any{"prefix": "p"})
	case "discover.list":
		return []byte(`{}`)
	case "discover-auth.begin", "discover-auth.disconnect":
		return must(map[string]any{"source": "alphaxiv"})
	case "discover-auth.wait":
		return must(map[string]any{"flowId": "comp-unknown-flow"})
	case "discover.search":
		return must(map[string]any{"keywords": "smoke", "limit": 2})
	case "extraction.get":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}})
	case "extraction.run":
		return must(map[string]any{"requestId": "comp-extract-run", "paper": map[string]any{"id": fx.paperID}})
	case "extraction.export":
		return must(map[string]any{"paper": map[string]any{"id": fx.paperID}, "format": "json"})
	case "extraction.confirm":
		return must(map[string]any{
			"requestId":     "comp-extract-confirm",
			"paper":         map[string]any{"id": fx.paperID},
			"path":          "problem",
			"schemaVersion": 1,
			"locator":       map[string]any{"attachmentId": fx.attID, "page": 1, "quote": "Comp problem"},
		})
	case "extraction-edit.set":
		return must(map[string]any{"requestId": "comp-edit-set", "paper": map[string]any{"id": fx.paperID}, "path": "problem", "value": "Updated problem"})
	case "extraction-edit.add":
		return must(map[string]any{"requestId": "comp-edit-add", "paper": map[string]any{"id": fx.paperID}, "path": "findings", "value": "Finding B"})
	case "extraction-edit.remove":
		return must(map[string]any{"requestId": "comp-edit-remove", "paper": map[string]any{"id": fx.paperID}, "path": "problem"})
	case "extraction-edit.keep":
		return must(map[string]any{"requestId": "comp-edit-keep", "paper": map[string]any{"id": fx.paperID}, "path": "problem", "schemaVersion": 1})
	case "extraction-edit.discard":
		return must(map[string]any{"requestId": "comp-edit-discard", "paper": map[string]any{"id": fx.paperID}, "path": "problem"})
	case "subscription.list":
		return []byte(`{}`)
	case "subscription.get":
		return must(map[string]any{"id": fx.subID})
	case "subscription.create":
		return must(map[string]any{"requestId": "comp-sub-create", "name": "Smoke Created Feed", "kind": "rss", "feedUrl": "https://example.invalid/created.xml"})
	case "subscription.update":
		return must(map[string]any{"requestId": "comp-sub-update", "expectedRevision": 1, "id": fx.subUpdateID, "name": "Smoke Updated Feed"})
	case "subscription.delete":
		return must(map[string]any{"id": fx.subID, "dryRun": true})
	case "subscription.refresh":
		return must(map[string]any{"requestId": "comp-sub-refresh", "id": fx.subID})
	case "feed.list":
		return must(map[string]any{"subscriptionId": fx.subID})
	case "feed.add":
		return must(map[string]any{"requestId": "comp-feed-add", "entryId": fx.feedEntryID})
	case "feed.update":
		return must(map[string]any{"requestId": "comp-feed-update", "ids": []string{fx.feedEntryID}, "read": true})
	case "job.get", "job.wait":
		return must(map[string]any{"id": fx.doneJobID})
	case "job.cancel":
		return must(map[string]any{"id": fx.cancelJobID})
	case "job.retry":
		return must(map[string]any{"id": fx.retryJobID})
	case "index.rebuild":
		return must(map[string]any{"dryRun": true})
	case "metadata.candidates":
		return must(map[string]any{"selector": map[string]any{"id": fx.metaPaper}, "queryTitle": "Smoke Candidate"})
	case "metadata.apply":
		return must(map[string]any{
			"requestId":        "comp-meta-apply",
			"expectedRevision": 1,
			"selector":         map[string]any{"id": fx.metaPaper},
			"candidateToken":   "offline-placeholder-token",
			"source":           "crossref",
			"candidate":        map[string]any{"title": "Smoke Title"},
		})
	case "annotation.list", "annotation.export":
		return must(map[string]any{"attachmentId": fx.attID})
	case "annotation.import-pdf":
		return must(map[string]any{"attachmentId": fx.realPDFAttID, "dryRun": true})
	case "annotation.export-pdf":
		return must(map[string]any{"attachmentId": fx.realPDFAttID, "destPath": fx.exportAnnotPDF, "dryRun": true})
	case "annotation.get":
		return must(map[string]any{"id": fx.annID})
	case "annotation.delete":
		return must(map[string]any{"id": fx.annID, "dryRun": true})
	case "annotation.create":
		return must(map[string]any{"requestId": "comp-ann-create", "attachmentId": fx.attID, "type": "highlight", "page": 1, "text": "smoke"})
	case "annotation.update":
		return must(map[string]any{"requestId": "comp-ann-update", "id": fx.annID, "expectedRevision": 1, "comment": "smoke"})
	case "attachment.get", "attachment.open", "attachment.reveal", "attachment.download":
		return must(map[string]any{"id": fx.attID})
	case "attachment.check":
		return must(map[string]any{"requestId": "comp-att-check", "id": fx.attID})
	case "attachment.convert":
		return must(map[string]any{"requestId": "comp-att-convert", "id": fx.linkedAttID})
	case "attachment.delete":
		return must(map[string]any{"id": fx.attID, "dryRun": true})
	case "attachment.parse":
		// attachment.parse only takes scanned PDFs: use the linked PDF, which has no text layer.
		return must(map[string]any{"id": fx.linkedAttID, "dryRun": true})
	case "attachment.rename":
		return must(map[string]any{"requestId": "comp-att-rename", "id": fx.attID, "template": "{citekey}"})
	case "attachment.import":
		return must(map[string]any{"requestId": "comp-att-import", "selector": map[string]any{"id": fx.attachPaper}, "path": fx.samplePDF, "role": "other", "linkMode": "linked"})
	case "attachment.relink":
		return must(map[string]any{"requestId": "comp-att-relink", "id": fx.relinkAttID, "path": fx.relinkTarget})
	case "attachment.resolve-link":
		return must(map[string]any{"url": "armari://open?attachment_id=" + fx.attID})
	case "import.bibliography":
		return must(map[string]any{"requestId": "comp-import-bib", "path": fx.sampleBib})
	case "citation-style.add":
		return must(map[string]any{"path": fx.sampleCSL})
	case "citation-style.remove":
		return must(map[string]any{"id": removableStyleID})
	case "import.file":
		return must(map[string]any{"requestId": "comp-import-file", "paths": []string{fx.samplePDF}, "linkMode": "managed"})
	case "import.identifier":
		return must(map[string]any{"requestId": "comp-import-ident", "identifier": "10.1000/smoke"})
	case "import.text":
		return must(map[string]any{"requestId": "comp-import-text", "text": "@article{smoketxt2026, title={Smoke Text}, author={Lee, A.}, year={2026}}"})
	case "import.zotero":
		return must(map[string]any{"path": fx.sampleZoteroCSV, "dryRun": true})
	case "note.get":
		return must(map[string]any{"id": fx.noteID})
	case "note.delete":
		return must(map[string]any{"id": fx.noteID, "dryRun": true})
	case "note.create":
		return must(map[string]any{"requestId": "comp-note-create", "selector": map[string]any{"id": fx.attachPaper}, "bodyMd": "smoke note"})
	case "note.update":
		return must(map[string]any{"requestId": "comp-note-update", "id": fx.noteID, "expectedRevision": 1, "bodyMd": "smoke note 2"})
	case "note.from-attachment":
		return must(map[string]any{"requestId": "comp-note-from-att", "attachmentId": fx.mdAttID})
	case "tag.get":
		return must(map[string]any{"id": fx.tagID})
	case "tag.delete":
		return must(map[string]any{"id": fx.tagID, "dryRun": true})
	case "tag.create":
		return must(map[string]any{"requestId": "comp-tag-create", "name": "smoke-tag"})
	case "tag.update":
		return must(map[string]any{"requestId": "comp-tag-update", "id": fx.tagID, "expectedRevision": 1, "color": "#112233"})
	case "tag.apply":
		return must(map[string]any{"dryRun": true, "scope": map[string]any{"ids": []string{fx.paperID}}, "add": []string{"comp-applied"}})
	case "tag.set":
		return must(map[string]any{"dryRun": true, "selector": map[string]any{"id": fx.paperID}, "tags": []string{"ml"}})
	case "collection.get":
		return must(map[string]any{"id": fx.colID})
	case "collection.delete":
		return must(map[string]any{"id": fx.colID, "dryRun": true})
	case "collection.create":
		return must(map[string]any{"requestId": "comp-col-create", "name": "smoke-col"})
	case "collection.update":
		return must(map[string]any{"requestId": "comp-col-update", "id": fx.colID, "expectedRevision": 1, "name": "smoke-col-2"})
	case "collection.move":
		return must(map[string]any{"id": fx.col2ID, "expectedRevision": 1, "parentId": fx.colID})
	case "collection.add", "collection.remove":
		return must(map[string]any{"collectionId": fx.colID, "scope": map[string]any{"ids": []string{fx.paperID}}, "dryRun": true})
	case "paper.confirm":
		return must(map[string]any{"requestId": "comp-paper-confirm", "selector": map[string]any{"id": fx.confirmPaper}})
	case "paper.duplicates":
		return must(map[string]any{"selector": map[string]any{"id": fx.paperID}})
	case "paper.merge":
		return must(map[string]any{"keepId": fx.paperID, "sourceId": fx.paper2ID, "dryRun": true})
	case "paper.purge":
		return must(map[string]any{"selector": map[string]any{"id": fx.trashPaperID}, "dryRun": true})
	case "paper.restore":
		return must(map[string]any{"selector": map[string]any{"id": fx.trashPaperID}, "dryRun": true})
	case "paper.create":
		return must(map[string]any{"requestId": "comp-paper-create", "title": "Smoke Created Paper"})
	case "paper.update":
		return must(map[string]any{"requestId": "comp-paper-update", "selector": map[string]any{"id": fx.updatePaper}, "expectedRevision": 1, "title": "Smoke Updated"})
	case "reference.rematch":
		return must(map[string]any{"requestId": "comp-ref-rematch"})
	case "smart-filter.get":
		return must(map[string]any{"id": fx.sfID})
	case "smart-filter.create":
		return must(map[string]any{"requestId": "comp-sf-create", "name": "smoke-sf", "query": "tag:ml"})
	case "smart-filter.update":
		return must(map[string]any{"requestId": "comp-sf-update", "expectedRevision": 1, "id": fx.sfID, "query": "tag:ml"})
	case "smart-filter.move":
		return must(map[string]any{"dryRun": true, "expectedRevision": 1, "id": fx.sfID})
	case "smart-filter.delete":
		return must(map[string]any{"dryRun": true, "id": fx.sfID})
	case "token.create":
		return must(map[string]any{
			"requestId": "comp-token-create",
			"libraryId": fx.libraryID,
			"label":     "comp-created-pat",
			"scopes":    []string{device.ScopeRead},
			"ttlDays":   7,
		})
	case "token.issue":
		return must(map[string]any{
			"requestId":     "comp-token-issue",
			"parentTokenId": fx.tokenID,
			"label":         "comp-derived-pat",
			"scopes":        []string{device.ScopeRead},
			"ttlSeconds":    300,
		})
	case "token.list":
		return must(map[string]any{"libraryId": fx.libraryID, "includeRevoked": true})
	case "token.revoke":
		return must(map[string]any{
			"requestId": "comp-token-revoke",
			"tokenId":   fx.revokeTokenID,
			"reason":    "composition-test",
		})
	case "passkey.list":
		return must(map[string]any{"includeRevoked": true})
	case "passkey.revoke":
		return must(map[string]any{
			"requestId": "comp-passkey-revoke",
			"passkeyId": fx.passkeyID,
		})
	case "passkey.bootstrap":
		return must(map[string]any{
			"requestId":  "comp-passkey-bootstrap",
			"label":      "comp-bootstrap",
			"ttlSeconds": 900,
		})
	case "audit.list":
		return must(map[string]any{"libraryId": fx.libraryID, "limit": 20})
	case "oauth-client.list":
		return must(map[string]any{"includeRevoked": true})
	case "oauth-client.create":
		return must(map[string]any{
			"requestId":    "comp-oauth-client-create",
			"name":         "Comp Created OAuth Client",
			"redirectUris": []string{"http://127.0.0.1:8787/oauth/callback"},
			"confidential": true,
		})
	case "oauth-client.revoke":
		return must(map[string]any{
			"requestId": "comp-oauth-client-revoke",
			"clientId":  fx.oauthClientID,
		})
	case "sync.get":
		return must(map[string]any{"probeTools": false})
	case "sync.run":
		return must(map[string]any{"requestId": "comp-sync-run", "remoteId": fx.syncRemoteID})
	case "sync.download":
		return must(map[string]any{"remoteId": fx.syncRemoteID, "collectionId": fx.colID})
	case "sync-remote.list":
		return []byte(`{}`)
	case "sync-remote.create":
		return must(map[string]any{"requestId": "comp-sync-rem-create", "kind": "webdav", "url": "https://dav.example.com/comp-created"})
	case "sync-remote.update":
		return must(map[string]any{"requestId": "comp-sync-rem-update", "id": fx.syncRemoteID, "expectedRevision": 1, "enabled": true})
	case "sync-remote.delete":
		return must(map[string]any{"id": fx.syncRemoteID, "dryRun": true})
	case "sync-remote.check":
		return must(map[string]any{"id": fx.syncRemoteID})
	case "sync-conflict.list":
		return must(map[string]any{"remoteId": fx.syncRemoteID})
	case "sync-conflict.resolve":
		return must(map[string]any{"id": fx.syncConflictID, "choice": "kept", "dryRun": true})
	case "model.download":
		return must(map[string]any{"model": "fast", "consent": true, "dryRun": true})
	case "model.cancel":
		return must(map[string]any{"model": "fast", "dryRun": true})
	case "model.validate":
		return must(map[string]any{"model": "fast"})
	}

	obj := make(map[string]any)
	if entry.Spec.DryRun {
		obj["dryRun"] = true
	}
	if entry.Spec.RequiresDesktopRevision {
		obj["expectedRevision"] = 1
	}
	if sch := entry.InputSchema(); sch != nil {
		for _, reqName := range sch.Required {
			prop := sch.Properties[reqName]
			switch reqName {
			case "selector":
				obj["selector"] = map[string]any{"id": fx.paperID}
			case "scope":
				obj["scope"] = map[string]any{"ids": []string{fx.paperID}}
			case "paper":
				obj["paper"] = map[string]any{"id": fx.paperID}
			case "paperId", "id":
				obj[reqName] = fx.paperID
			default:
				obj[reqName] = defaultForSchema(prop)
			}
		}
	}
	return must(obj)
}

func defaultForSchema(s *jsonschema.Schema) any {
	if s == nil {
		return "sample"
	}
	if len(s.Enum) > 0 {
		return s.Enum[0]
	}
	typ := s.Type
	if typ == "" && len(s.Types) > 0 {
		for _, cand := range s.Types {
			if cand != "null" {
				typ = cand
				break
			}
		}
	}
	switch typ {
	case "string":
		return "sample"
	case "integer":
		return 1
	case "number":
		return 1.0
	case "boolean":
		return false
	case "array":
		return []any{}
	default:
		return map[string]any{}
	}
}
