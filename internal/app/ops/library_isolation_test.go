package ops_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
)

func TestOpsLibraryIsolation_RejectsCrossLibraryOverridesAndProtectsCollectionBibs(t *testing.T) {
	ctx := context.Background()
	seededA := testkit.VisibilityFixture(t)
	seededB := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})

	devDir := t.TempDir()
	cfgMgr, err := config.Open(config.Options{
		ConfigPath: filepath.Join(devDir, "config.toml"),
		EventBus:   bus,
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	libA, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   "01950000-0000-7000-8000-000000000011",
		DBPath:        seededA.DB.DBPath(),
		AttachmentDir: seededA.LibraryDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary A: %v", err)
	}
	// CJK library name exercises non-ASCII selectors.
	libB, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "机器学习私密库",
		LibraryUUID:   "01950000-0000-7000-8000-000000000022",
		DBPath:        seededB.DB.DBPath(),
		AttachmentDir: seededB.LibraryDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary B: %v", err)
	}

	regA := op.NewRegistry()
	if err := ops.RegisterPrivacy(regA, ops.PrivacyDeps{
		Config: cfgMgr,
		Device: devStore,
		DB:     seededA.DB,
		Bus:    bus,
	}); err != nil {
		t.Fatalf("RegisterPrivacy: %v", err)
	}
	if err := ops.RegisterCollection(regA, ops.CollectionDeps{
		CommonDeps: ops.CommonDeps{
			DB:         seededA.DB,
			LibraryDir: seededA.LibraryDir,
			Events:     bus,
		},
		BibStore: devStore,
	}); err != nil {
		t.Fatalf("RegisterCollection: %v", err)
	}
	if err := ops.RegisterAuth(regA, ops.AuthDeps{
		Device: devStore,
		DB:     seededA.DB,
	}); err != nil {
		t.Fatalf("RegisterAuth: %v", err)
	}

	t.Run("remote_and_local_privacy_get_rejects_cross_library_and_unknown_selector", func(t *testing.T) {
		remoteCallerA := op.Caller{
			Transport: op.TransportHTTP,
			Locality:  op.LocalityRemote,
			LibraryID: libA.ID,
			Principal: "pat:libA",
			ClientID:  "remote-client",
			Scopes:    op.NewScopes(op.ScopeRead),
		}
		rawReq, _ := json.Marshal(ops.PrivacyGetIn{LibraryID: libB.Name})
		res, err := regA.Invoke(ctx, remoteCallerA, "privacy.get", rawReq)
		if err == nil {
			var out ops.PrivacyGetOut
			_ = json.Unmarshal(res.JSON, &out)
			t.Fatalf("remote caller bound to libA queried offline libB (%q) via privacy.get and got %+v", libB.Name, out)
		}
		if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("remote cross-library privacy.get err = %v, want CodePolicyDenied", err)
		}

		// MCP caller bound to libA must also be rejected when asking for libB.
		mcpCallerA := op.Caller{
			Transport: op.TransportMCPStdio,
			Locality:  op.LocalityLocal,
			LibraryID: libA.ID,
			Principal: "local-mcp",
			ClientID:  "armari-mcp-stdio",
			Scopes:    op.NewScopes(op.ScopeRead),
		}
		if _, err := regA.Invoke(ctx, mcpCallerA, "privacy.get", rawReq); err == nil {
			t.Fatal("MCP caller bound to libA queried libB via privacy.get")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("MCP cross-library privacy.get err = %v, want CodePolicyDenied", err)
		}

		// Unknown library selector on privacy.get must fail closed with CodeNotFound.
		unknownReq, _ := json.Marshal(ops.PrivacyGetIn{LibraryID: "nonexistent-library-" + strings.Repeat("x", 64)})
		resUnk, errUnk := regA.Invoke(ctx, op.Caller{
			Transport: op.TransportCLI,
			Locality:  op.LocalityLocal,
			LibraryID: libA.ID,
			Scopes:    op.NewScopes(op.ScopeRead),
		}, "privacy.get", unknownReq)
		if errUnk == nil {
			var out ops.PrivacyGetOut
			_ = json.Unmarshal(resUnk.JSON, &out)
			t.Fatalf("privacy.get for nonexistent libraryId succeeded with %+v, want CodeNotFound", out)
		}
		if e, ok := errs.As(errUnk); !ok || e.Code != errs.CodeNotFound {
			t.Fatalf("nonexistent libraryId privacy.get err = %v, want CodeNotFound", errUnk)
		}
	})

	t.Run("collection_bib_ops_reject_cross_library_and_empty_library_id", func(t *testing.T) {
		colB, err := seededB.Library.CreateCollection(ctx, "", "Transformers", 0)
		if err != nil {
			t.Fatalf("CreateCollection in libB: %v", err)
		}
		bibPathB := filepath.Join(t.TempDir(), "libB.bib")
		if err := os.WriteFile(bibPathB, []byte("% seed\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		nowMs := time.Now().UnixMilli()
		if _, err := devStore.UpsertCollectionBib(ctx, device.UpsertCollectionBibInput{
			LibraryID:      libB.ID,
			CollectionID:   colB.ID,
			TargetPath:     bibPathB,
			LastExportedAt: &nowMs,
		}); err != nil {
			t.Fatalf("UpsertCollectionBib for libB: %v", err)
		}

		callerA := op.Caller{
			Transport:    op.TransportDesktop,
			Locality:     op.LocalityLocal,
			LibraryID:    libA.ID,
			Principal:    "owner",
			ClientID:     "desktop-main",
			Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
			Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
			AllowPrivate: true,
		}

		// collection-bib.sync with cross-library body override must fail and preserve libB's binding.
		syncBody, _ := json.Marshal(ops.CollectionBibSyncIn{LibraryID: libB.Name})
		if _, err := regA.Invoke(ctx, callerA, "collection-bib.sync", syncBody); err == nil {
			t.Fatal("expected collection-bib.sync with cross-library LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library collection-bib.sync err = %v, want CodePolicyDenied", err)
		}
		remaining, listErr := devStore.ListCollectionBibs(ctx, libB.ID)
		if listErr != nil || len(remaining) != 1 {
			t.Fatalf("libB collection_bib_exports damaged after cross-library sync: len=%d err=%v", len(remaining), listErr)
		}

		// collection-bib.list with cross-library override must fail closed.
		listBody, _ := json.Marshal(ops.CollectionBibListIn{LibraryID: libB.Name})
		if _, err := regA.Invoke(ctx, callerA, "collection-bib.list", listBody); err == nil {
			t.Fatal("expected collection-bib.list with cross-library LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library collection-bib.list err = %v, want CodePolicyDenied", err)
		}

		// collection-bib.set with cross-library override must fail closed.
		colA, err := seededA.Library.CreateCollection(ctx, "", "LibA Col", 0)
		if err != nil {
			t.Fatalf("CreateCollection in libA: %v", err)
		}
		setBody, _ := json.Marshal(ops.CollectionBibSetIn{
			LibraryID:    libB.Name,
			CollectionID: colA.ID,
			TargetPath:   filepath.Join(t.TempDir(), "cross.bib"),
		})
		if _, err := regA.Invoke(ctx, callerA, "collection-bib.set", setBody); err == nil {
			t.Fatal("expected collection-bib.set with cross-library LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library collection-bib.set err = %v, want CodePolicyDenied", err)
		}

		// collection-bib.sync and collection-bib.list with empty caller.LibraryID and empty body must fail closed.
		emptyLibCaller := callerA
		emptyLibCaller.LibraryID = ""
		if _, err := regA.Invoke(ctx, emptyLibCaller, "collection-bib.sync", []byte(`{}`)); err == nil {
			t.Fatal("expected collection-bib.sync with empty LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeInvalidArgument {
			t.Fatalf("empty LibraryID collection-bib.sync err = %v, want CodeInvalidArgument", err)
		}
		if _, err := regA.Invoke(ctx, emptyLibCaller, "collection-bib.list", []byte(`{}`)); err == nil {
			t.Fatal("expected collection-bib.list with empty LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeInvalidArgument {
			t.Fatalf("empty LibraryID collection-bib.list err = %v, want CodeInvalidArgument", err)
		}
		remainingAfterEmpty, _ := devStore.ListCollectionBibs(ctx, libB.ID)
		if len(remainingAfterEmpty) != 1 {
			t.Fatalf("libB binding deleted by empty LibraryID collection-bib.sync: len=%d", len(remainingAfterEmpty))
		}

		// Unknown libraryId on collection-bib.list must return CodeNotFound.
		unkListBody, _ := json.Marshal(ops.CollectionBibListIn{LibraryID: "nonexistent-lib"})
		if _, err := regA.Invoke(ctx, callerA, "collection-bib.list", unkListBody); err == nil {
			t.Fatal("expected collection-bib.list with nonexistent LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeNotFound {
			t.Fatalf("nonexistent collection-bib.list err = %v, want CodeNotFound", err)
		}
	})

	t.Run("caller_bound_to_libA_cannot_mutate_or_read_inactive_libB_via_body_fields", func(t *testing.T) {
		apprB, err := devStore.ApproveOutbound(ctx, libB.ID, device.PurposeGraph, "https://api.openalex.org")
		if err != nil {
			t.Fatalf("ApproveOutbound(libB): %v", err)
		}

		callerA := op.Caller{
			Transport:    op.TransportDesktop,
			Locality:     op.LocalityLocal,
			LibraryID:    libA.ID,
			Principal:    "owner",
			ClientID:     "desktop-main",
			Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
			Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
			AllowPrivate: true,
		}

		// 1. privacy.set with in.LibraryID = libB.Name while caller is bound to libA
		setBody, _ := json.Marshal(ops.PrivacySetIn{
			LibraryID:          libB.Name,
			LibraryNetworkMode: op.PatchValue("identifiers_and_title"),
		})
		if _, err := regA.Invoke(ctx, callerA, "privacy.set", setBody); err == nil {
			t.Fatal("expected privacy.set with cross-library LibraryID to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library privacy.set err = %v, want CodePolicyDenied", err)
		}
		if gotB, _ := devStore.GetLibrary(ctx, libB.ID); gotB.NetworkMode != device.NetworkOffline {
			t.Fatalf("libB networkMode mutated to %s", gotB.NetworkMode)
		}

		// 2. approval.list with cross-library override or empty LibraryID must fail closed.
		if _, err := regA.Invoke(ctx, callerA, "approval.list", mustMarshal(t, ops.ApprovalListIn{LibraryID: libB.Name})); err == nil {
			t.Fatal("expected cross-library approval.list to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library approval.list err = %v, want CodePolicyDenied", err)
		}
		emptyCaller := callerA
		emptyCaller.LibraryID = ""
		if _, err := regA.Invoke(ctx, emptyCaller, "approval.list", []byte(`{}`)); err == nil {
			t.Fatal("expected empty LibraryID approval.list to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeInvalidArgument {
			t.Fatalf("empty LibraryID approval.list err = %v, want CodeInvalidArgument", err)
		}

		// 3. approval.grant with cross-library override must fail closed.
		if _, err := regA.Invoke(ctx, callerA, "approval.grant", mustMarshal(t, ops.ApprovalGrantIn{
			LibraryID: libB.Name,
			Purpose:   device.PurposeGraph,
			TargetURL: "https://api.semanticscholar.org",
		})); err == nil {
			t.Fatal("expected cross-library approval.grant to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library approval.grant err = %v, want CodePolicyDenied", err)
		}

		// 4. approval.revoke by ApprovalID belonging to libB while caller is bound to libA
		revBody, _ := json.Marshal(ops.ApprovalRevokeIn{ApprovalID: apprB.ID})
		if _, err := regA.Invoke(ctx, callerA, "approval.revoke", revBody); err == nil {
			t.Fatal("expected cross-library approval.revoke by approvalId to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library approval.revoke err = %v, want CodePolicyDenied", err)
		}
		if stillApproved, _ := devStore.IsOutboundApproved(ctx, libB.ID, device.PurposeGraph, "https://api.openalex.org"); !stillApproved {
			t.Fatalf("libB approval %s was revoked by caller bound to libA", apprB.ID)
		}

		// 5. token.create with in.LibraryID = libB.Name while caller is bound to libA
		tokBody, _ := json.Marshal(ops.TokenCreateIn{
			LibraryID: libB.Name,
			Label:     "cross-lib-pat",
			Scopes:    []string{device.ScopeRead},
		})
		if _, err := regA.Invoke(ctx, callerA, "token.create", tokBody); err == nil {
			t.Fatal("expected cross-library token.create to fail")
		} else if e, ok := errs.As(err); !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("cross-library token.create err = %v, want CodePolicyDenied", err)
		}
		if toksB, _ := devStore.ListTokens(ctx, libB.ID, false); len(toksB) != 0 {
			t.Fatalf("PAT issued for inactive libB: %+v", toksB)
		}
	})
}
