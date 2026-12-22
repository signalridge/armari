package parity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/desktop"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

type fakeLocaleBackend struct{}

func (fakeLocaleBackend) ActiveLanguage() string { return "en" }

func (fakeLocaleBackend) ApplyLanguage(tag string) (string, error) {
	if tag == "system" {
		return "en", nil
	}
	return tag, nil
}

func (fakeLocaleBackend) SupportedLanguages() []ops.LocaleOptionView {
	return []ops.LocaleOptionView{
		{Tag: "zh-Hans", Label: "简体中文"},
		{Tag: "en", Label: "English"},
		{Tag: "system", Label: "System"},
	}
}

type fakeParityShell struct{}

func (fakeParityShell) RevealFile(_ context.Context, _ string) error   { return nil }
func (fakeParityShell) OpenExternal(_ context.Context, _ string) error { return nil }

type fakeParityClipboard struct{}

func (fakeParityClipboard) ReadText(_ context.Context) (string, error) {
	return "@article{parityclip2026, title={Parity Clip Paper}, author={Doe, A.}, year={2026}}", nil
}

type transportOutcome struct {
	surface     string
	ok          bool
	bodyJSON    string
	binaryMIME  string
	binaryData  []byte
	errCode     errs.Code
	commitState errs.CommitState
	exitCode    int
	httpCode    int
	httpAuth    string
}

type parityHarness struct {
	t           *testing.T
	seeded      *testkit.SeededLibrary
	reg         *op.Registry
	rtDir       string
	importDir   string
	http        *httptest.Server
	siteURL     string
	libraryID   string
	approvalID  string
	cfgRevision string

	sampleMergeSrcID     string
	sampleNoteID         string
	sampleTagID          string
	sampleColID          string
	sampleSmartFiltID    string
	sampleAttID          string
	sampleRealPDFAttID   string
	sampleLinkedAttID    string
	sampleRelinkAttID    string
	sampleMDAttID        string
	sampleAnnID          string
	sampleTrashID        string
	sampleConfirmID      string
	sampleUpdateID       string
	sampleAttachID       string
	sampleSubID          string
	sampleFeedEntryID    string
	sampleDoneJobID      string
	sampleCancelJobID    string
	sampleRetryJobID     string
	sampleMetaTargetID   string
	sampleCandidateToken string
	sampleTokenID        string
	samplePasskeyID      string
	sampleOAuthClientID  string
	sampleSyncRemoteID   string

	callerMu     sync.RWMutex
	activeCaller op.Caller
}

func newParityHarness(t *testing.T, extraReg func(*op.Registry, *testkit.SeededLibrary)) *parityHarness {
	t.Helper()
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})

	// Wire config, device, secret, cite template, and wire searcher using only
	// platform/app packages (no direct transport -> domain imports per archtest).
	cfgDir := t.TempDir()
	cfgPath := cfgDir + "/config.toml"
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{
		AppVersion: "1.0.0",
		Now:        func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lb, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, seeded.DataDir),
		DBPath:        seeded.DataDir + "/armari.db",
		AttachmentDir: seeded.LibraryDir,
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	approvalRec, err := devStore.ApproveOutbound(ctx, lb.ID, "llm", "https://api.example.com")
	if err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}
	if err := devStore.UpdateLibraryNetworkMode(ctx, lb.ID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeSync, "https://dav.example.com/parity"); err != nil {
		t.Fatalf("ApproveOutbound(sync): %v", err)
	}
	if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeGraph, "https://api.openalex.org"); err != nil {
		t.Fatalf("ApproveOutbound graph: %v", err)
	}
	patRec, err := devStore.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindPAT,
		LibraryID: lb.ID,
		Label:     "parity-pat",
		TokenHash: device.HashToken("armp_parity_seed_token"),
		Scopes:    []string{device.ScopeRead, device.ScopeContent},
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("StoreTokenHash: %v", err)
	}
	ownerHash := device.HashToken("parity-owner-cred")
	if _, err := devStore.SetOwnerCredentialHash(ctx, ownerHash); err != nil {
		t.Fatalf("SetOwnerCredentialHash: %v", err)
	}
	pkRec, err := devStore.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   "parity-cred-1",
		OwnerCredHash:  ownerHash,
		Label:          "parity-key",
		CredentialJSON: []byte(`{"id":"cGFyaXR5"}`),
	})
	if err != nil {
		t.Fatalf("StorePasskey: %v", err)
	}
	oauthClientRec, err := devStore.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                "parity-oauth-client",
		Kind:                    device.OAuthClientPreregistered,
		Name:                    "Parity OAuth Seed",
		RedirectURIs:            []string{"http://localhost:8787/callback"},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scopes:                  []string{device.ScopeRead, device.ScopeContent},
	})
	if err != nil {
		t.Fatalf("CreateOAuthClient: %v", err)
	}

	secStore := secret.NewStore(secret.NewMemoryBackend())
	if err := secStore.Set(ctx, secret.SlotLLMAPIKey, "parity-secret-value"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}

	container, err := wire.Open(ctx, seeded.DB, wire.ContainerOptions{
		LibraryDir: seeded.LibraryDir,
		AppVersion: "1.0.0",
		Config:     cfgMgr,
		Device:     devStore,
		LibraryID:  lb.ID,
		Secrets:    secStore,
		Events:     bus,
		HTTPTransport: parityRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r != nil && r.URL != nil {
				host := strings.ToLower(r.URL.Hostname())
				switch {
				case strings.Contains(host, "crossref"):
					body := `{"status":"ok","message":{"items":[{"DOI":"10.1000/parity-cand","title":["Parity Applied Title"],"type":"journal-article","published-print":{"date-parts":[[2025]]}}]}}`
					if strings.HasPrefix(r.URL.Path, "/works/10.") {
						body = `{"status":"ok","message":{"DOI":"10.1000/parity-cand","title":["Parity Applied Title"],"type":"journal-article","published-print":{"date-parts":[[2025]]}}}`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				case strings.Contains(host, "arxiv"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/atom+xml"}},
						Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom"></feed>`)),
					}, nil
				case strings.Contains(host, "dblp"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"result":{"hits":{"hit":[]}}}`)),
					}, nil
				case strings.Contains(host, "openalex"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"results":[]}`)),
					}, nil
				case strings.Contains(host, "semanticscholar"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
					}, nil
				case strings.Contains(host, "ebi.ac.uk"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"resultList":{"result":[]}}`)),
					}, nil
				case strings.Contains(host, "ncbi.nlm.nih.gov"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"esearchresult":{"idlist":[]}}`)),
					}, nil
				case strings.Contains(host, "openreview"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"notes":[]}`)),
					}, nil
				}
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		}),
	})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	t.Cleanup(func() { _ = container.Close(context.Background()) })

	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="citation_title" content="Parity Paper"/></head><body></body></html>`))
	}))
	t.Cleanup(siteSrv.Close)
	if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeSiteScrape, siteSrv.URL); err != nil {
		t.Fatalf("ApproveOutbound site_scrape: %v", err)
	}

	if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeFeed, siteSrv.URL); err != nil {
		t.Fatalf("ApproveOutbound feed: %v", err)
	}
	for _, discOrigin := range []string{
		"https://export.arxiv.org",
		"https://api.crossref.org",
		"https://dblp.org",
		"https://api.openalex.org",
		"https://api.semanticscholar.org",
		"https://www.ebi.ac.uk",
		"https://eutils.ncbi.nlm.nih.gov",
		"https://api2.openreview.net",
	} {
		if _, err := devStore.ApproveOutbound(ctx, lb.ID, device.PurposeDiscover, discOrigin); err != nil {
			t.Fatalf("ApproveOutbound discover %s: %v", discOrigin, err)
		}
	}

	importDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(importDir, "sample.pdf"), []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "real_sample.pdf"), readRepoSamplePDF(t), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "sample.bib"), []byte("@article{paritybib2025, title={Parity Bib Paper}, author={Doe, Jane}, year={2025}}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "sample_zotero.csv"), []byte("Key,Item Type,Publication Year,Author,Title,Publication Title,DOI,Manual Tags,Collections\nZPARITY1,journalArticle,2025,\"Doe, Jane\",Parity Zotero Paper,Nature,10.5555/zotero-parity,ml,AI\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "relink.pdf"), []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "relink_target.pdf"), []byte("%PDF-1.4\n% relink target\n%%EOF\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "convert.pdf"), []byte("%PDF-1.4\n% convert target\n%%EOF\n"), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "sample.csl"), []byte(sampleCSL("parity-style")), 0o644)
	_ = os.WriteFile(filepath.Join(importDir, "sample.md"), []byte("# Parity Note Heading\n\nConverted markdown body.\n"), 0o644)
	if len(seeded.Collections) > 0 {
		if _, berr := devStore.UpsertCollectionBib(ctx, device.UpsertCollectionBibInput{
			LibraryID:    lb.ID,
			CollectionID: seeded.Collections[0].ID,
			TargetPath:   filepath.Join(importDir, "seeded-col.bib"),
		}); berr != nil {
			t.Fatalf("UpsertCollectionBib: %v", berr)
		}
		if _, serr := ops.SyncLibraryCollectionBibs(ctx, seeded.DB, devStore, lb.ID); serr != nil {
			t.Fatalf("SyncLibraryCollectionBibs: %v", serr)
		}
	}

	reg := op.NewRegistry()
	opsDeps, err := container.BuildOpsDeps(ctx, wire.OpsDepsOptions{
		AppVersion:        "1.0.0",
		Headless:          false,
		Shell:             fakeParityShell{},
		Clipboard:         fakeParityClipboard{},
		Locale:            fakeLocaleBackend{},
		AllowedImportDirs: []string{importDir},
		MCPCLIPath:        "armari",
		HTTPClient:        siteSrv.Client(),
		RemoteDownloader: func(_ context.Context, _ string) error {
			return nil
		},
		ShortWait:        10 * time.Millisecond,
		EnableRemoteSync: true,
	})
	if err != nil {
		t.Fatalf("container.BuildOpsDeps: %v", err)
	}
	// library.list / library.switch need the resident host's catalog and the
	// desktop switcher; the harness has neither, so give it fixed stand-ins.
	// No layout service runs in the harness: a fixed one lets attachment.parse (dry run) succeed on every transport.
	opsDeps.Attachments.LayoutParser = func(context.Context, bool) (ops.LayoutParserInfo, error) {
		return ops.LayoutParserInfo{Service: "docling"}, nil
	}
	// The container reads user styles from its device root, so the seeded one shows up there.
	stylesRoot := container.DB.DataDir()
	if devStore := container.Device; devStore != nil && devStore.DataDir() != "" {
		stylesRoot = devStore.DataDir()
	}
	seedUserStyles(t, filepath.Join(stylesRoot, "styles"))
	opsDeps.Library.Catalog = parityLibraryCatalog{id: container.LibraryID}
	opsDeps.Library.Switcher = parityLibrarySwitcher{}
	opsDeps.Library.Manager = parityLibraryManager{}
	if err := ops.RegisterAll(reg, opsDeps); err != nil {
		t.Fatalf("ops.RegisterAll: %v", err)
	}
	if extraReg != nil {
		extraReg(reg, seeded)
	}

	sampleSyncRemoteID := seedSyncParityRemote(t, ctx, reg)

	desktop.SetOps(reg, bus)
	t.Cleanup(func() { desktop.SetOps(nil, nil) })

	h := &parityHarness{
		t:                   t,
		seeded:              seeded,
		reg:                 reg,
		rtDir:               t.TempDir(),
		importDir:           importDir,
		siteURL:             siteSrv.URL,
		libraryID:           lb.ID,
		approvalID:          approvalRec.ID,
		sampleTokenID:       patRec.ID,
		samplePasskeyID:     pkRec.ID,
		sampleOAuthClientID: oauthClientRec.ClientID,
		cfgRevision:         cfgMgr.Snapshot().Revision,
		sampleSyncRemoteID:  sampleSyncRemoteID,
		activeCaller:        localOwnerProfile(),
	}

	// 1. Resident daemon for CLI and stdio MCP thin-client forwarding over UDS.
	// Uses production daemon.Caller -> op.Caller conversion semantics rather than
	// discarding forwarded identity/privilege fields.
	daemonSrv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          h.rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		MCPTools: func(context.Context, string) (map[string]bool, error) {
			all := make(map[string]bool)
			for _, e := range reg.List() {
				if e.Spec.MCPTool != "" {
					all[e.Spec.MCPTool] = true
				}
			}
			return all, nil
		},
		Invoker: daemon.RichInvokerFunc(func(ctx context.Context, dc daemon.Caller, name string, input []byte) (daemon.InvokeResponse, error) {
			caller := daemonCallerToOpCaller(dc, h.profileFor(op.Transport(dc.Transport)))
			res, err := reg.Invoke(ctx, caller, name, input)
			if err != nil {
				return daemon.InvokeResponse{}, err
			}
			out := daemon.InvokeResponse{JSON: res.JSON}
			if res.Attachment != nil {
				out.AttachmentMIME = res.Attachment.MIME
				out.AttachmentData = res.Attachment.Data
			}
			return out, nil
		}),
	})
	if err != nil {
		t.Fatalf("daemon.NewServer: %v", err)
	}
	if err := daemonSrv.Start(context.Background()); err != nil {
		t.Fatalf("daemonSrv.Start: %v", err)
	}
	t.Cleanup(func() { _ = daemonSrv.Stop(context.Background()) })

	// 2. Canonical HTTP API server (/api/v1/* + /mcp).
	allEnabled := make(map[string]bool)
	for _, e := range reg.List() {
		if e.Spec.MCPTool != "" {
			allEnabled[e.Spec.MCPTool] = true
		}
	}
	mcpSrv, err := mcpserver.NewRegistryServer(reg, mcpserver.RegistryInvoker(reg), mcpserver.RegistryConfig{
		Tools: allEnabled,
	})
	if err != nil {
		t.Fatalf("mcp.NewRegistryServer: %v", err)
	}
	httpHandler, err := httpapi.NewHandler(httpapi.Config{
		Registry:         reg,
		Bus:              bus,
		Token:            "parity-token",
		DisableHostCheck: true,
		SSEKeepAlive:     -1,
		CallerBuilder: func(_ *http.Request) (op.Caller, error) {
			return h.profileFor(op.TransportHTTP), nil
		},
		MCPHandler: mcpserver.NewRegistryHTTPHandler(mcpSrv, func(_ *http.Request) (op.Caller, error) {
			return h.profileFor(op.TransportMCPHTTP), nil
		}, nil),
	})
	if err != nil {
		t.Fatalf("httpapi.NewHandler: %v", err)
	}
	h.http = httptest.NewServer(httpHandler)
	t.Cleanup(h.http.Close)

	return h
}

func daemonCallerToOpCaller(dc daemon.Caller, fallback op.Caller) op.Caller {
	t := op.Transport(dc.Transport)
	if t == "" {
		t = op.TransportCLI
	}
	scopes := make(map[op.AuthScope]bool, len(dc.Scopes))
	for _, s := range dc.Scopes {
		if s != "" {
			scopes[op.AuthScope(s)] = true
		}
	}
	if len(scopes) == 0 {
		scopes = fallback.Scopes
	}
	libID := strings.TrimSpace(dc.LibraryID)
	if libID == "" {
		libID = fallback.LibraryID
	}
	isOwnerCLI := t == op.TransportCLI
	return op.Caller{
		Transport:     t,
		Locality:      op.LocalityLocal,
		LibraryID:     libID,
		Principal:     dc.Subject,
		ClientID:      dc.ClientID,
		Scopes:        scopes,
		Host:          op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
		AllowPrivate:  isOwnerCLI || (t == op.TransportMCPStdio && fallback.AllowPrivate),
		MCPImportDirs: fallback.MCPImportDirs,
		AllowTrash:    fallback.AllowTrash && isOwnerCLI,
	}
}

func localOwnerProfile() op.Caller {
	return op.Caller{
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "parity-owner",
		ClientID:     "parity-harness",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   false,
	}
}

func remoteReadProfile() op.Caller {
	return op.Caller{
		Locality:     op.LocalityRemote,
		LibraryID:    "default",
		Principal:    "remote-token",
		ClientID:     "remote-client",
		Scopes:       op.NewScopes(op.ScopeRead),
		Host:         op.HostCapabilities{Paths: false, ReadLocalFiles: false, Dialogs: false},
		AllowPrivate: true, // Intentionally true to assert remote isolation blocks private/trash/paths.
		AllowTrash:   true,
	}
}

func localTrashOwnerProfile() op.Caller {
	c := localOwnerProfile()
	c.AllowTrash = true
	return c
}

func (h *parityHarness) setProfile(c op.Caller) {
	h.callerMu.Lock()
	h.activeCaller = c
	h.callerMu.Unlock()
}

func (h *parityHarness) profileFor(tr op.Transport) op.Caller {
	h.callerMu.RLock()
	c := h.activeCaller
	h.callerMu.RUnlock()
	c.Transport = tr
	if c.IsLocalMCP() {
		// Stands in for the library's device.db policy that grants local MCP
		// callers the harness import directory.
		c.MCPImportDirs = []string{h.importDir}
	}
	return c
}

func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("invalid JSON %q: %v", string(trimmed), err)
	}
	b, err := op.Marshal(v)
	if err != nil {
		t.Fatalf("canonical op.Marshal: %v", err)
	}
	return string(b)
}

func isSurfaceAllowed(pol op.SurfacePolicy, caller op.Caller) bool {
	switch pol.Mode {
	case op.SurfaceOn:
		return true
	case op.SurfaceLocalOnly:
		return !caller.IsRemote()
	default:
		return false
	}
}

// parityLibraryCatalog reports the harness library plus a second sibling so
// library.delete dry-run parity checks can exercise a non-final deletion.
type parityLibraryCatalog struct{ id string }

func (c parityLibraryCatalog) Libraries(context.Context, bool) ([]ops.LibraryEntry, error) {
	return []ops.LibraryEntry{
		{ID: c.id, Name: "default", Available: true, PaperCount: 1},
		{ID: "parity-secondary-lib", Name: "secondary", Available: true, PaperCount: 0},
	}, nil
}

// parityLibrarySwitcher accepts every switch; real switching is covered in the shell package.
type parityLibrarySwitcher struct{}

func (parityLibrarySwitcher) SwitchLibrary(context.Context, string) error { return nil }

// parityLibraryManager accepts rename/delete in parity harnesses; real host lifecycle
// is covered in internal/app/resident.
type parityLibraryManager struct{}

func (parityLibraryManager) RenameLibrary(_ context.Context, sel, name string, _ bool) (ops.LibraryRenameResult, error) {
	return ops.LibraryRenameResult{ID: sel, PreviousName: "default", Name: name}, nil
}

func (parityLibraryManager) DeleteLibrary(_ context.Context, sel string, opts ops.LibraryDeleteOptions) (ops.LibraryDeleteResult, error) {
	return ops.LibraryDeleteResult{DeletedID: sel, DeletedName: "secondary", PurgedFiles: opts.PurgeFiles}, nil
}

// removableStyleID names the user style seeded for citation-style.remove.
const removableStyleID = "removable-style"

func sampleCSL(id string) string {
	return `<style xmlns="http://purl.org/net/xbiblio/csl" class="in-text" version="1.0"><info><title>Sample</title><id>` + id +
		`</id></info><citation><layout><text variable="title"/></layout></citation>` +
		`<bibliography><layout><text variable="title"/></layout></bibliography></style>`
}

// seedUserStyles stores one removable user style in dir.
func seedUserStyles(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, removableStyleID+".csl"), []byte(sampleCSL(removableStyleID)), 0o600); err != nil {
		t.Fatal(err)
	}
}
