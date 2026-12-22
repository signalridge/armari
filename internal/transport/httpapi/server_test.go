package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/sysfonts"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/httpapi"
)

type writeTestIn struct {
	op.WriteMeta
	Value string `json:"value"`
}

type writeTestOut struct {
	ID        string `json:"id"`
	Value     string `json:"value"`
	RequestID string `json:"requestId,omitzero"`
}

type asyncTestIn struct {
	DelayMs int `json:"delayMs"`
}

type asyncTestOut struct {
	Done bool `json:"done"`
}

func newHTTPTestServer(t *testing.T, extraReg func(*op.Registry, *testkit.SeededLibrary), cfgMod func(*httpapi.Config)) (*httptest.Server, *testkit.SeededLibrary, *event.Bus) {
	t.Helper()
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if extraReg != nil {
		extraReg(reg, seeded)
	}
	bus := event.NewBus(event.Options{})
	cfg := httpapi.Config{
		Registry:         reg,
		Bus:              bus,
		Token:            "test-http-token",
		DisableHostCheck: true,
		SSEKeepAlive:     -1,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	h, err := httpapi.NewHandler(cfg)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, seeded, bus
}

func TestHTTPOpInvokeBothPathsAndCamelCaseErrors(t *testing.T) {
	srv, seeded, _ := newHTTPTestServer(t, nil, nil)
	pubID := seeded.Papers[0].Paper.ID
	privID := seeded.Papers[1].Paper.ID

	for _, path := range []string{"/api/v1/ops/paper.get"} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-http-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		var out map[string]any
		err = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200", path, resp.StatusCode)
		}
		if out["id"] != pubID {
			t.Fatalf("POST %s id = %v, want %s", path, out["id"], pubID)
		}
	}

	// Private paper as remote caller returns camelCase notFound without paths.
	srvRemote, _, _ := newHTTPTestServer(t, nil, func(c *httpapi.Config) {
		c.CallerBuilder = func(_ *http.Request) (op.Caller, error) {
			return op.Caller{
				Transport: op.TransportHTTP,
				Locality:  op.LocalityRemote,
				LibraryID: "default",
				Principal: "remote-1",
				Scopes:    op.NewScopes(op.ScopeRead),
			}, nil
		}
	})

	// Bare /v1 routes must not be mounted (canonical /api/v1 only per M-I-37).
	reqBare, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"`+pubID+`"}}`))
	reqBare.Header.Set("Authorization", "Bearer test-http-token")
	respBare, err := http.DefaultClient.Do(reqBare)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBare.Body.Close()
	if respBare.StatusCode != http.StatusNotFound {
		t.Fatalf("bare /v1/ops/paper.get status = %d, want 404", respBare.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, srvRemote.URL+"/api/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"`+privID+`"}}`))
	req.Header.Set("Authorization", "Bearer test-http-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("private paper status = %d, want 404", resp.StatusCode)
	}
	var errBody struct {
		Error errs.Error `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Code != errs.CodeNotFound {
		t.Fatalf("error code = %q, want %q", errBody.Error.Code, errs.CodeNotFound)
	}

	// Unknown field rejected with invalidArgument (400).
	reqBad, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ops/paper.get", strings.NewReader(`{"selector":{"id":"`+pubID+`"},"unknownField":true}`))
	reqBad.Header.Set("Authorization", "Bearer test-http-token")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	defer respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", respBad.StatusCode)
	}
}

func TestHTTPIdempotencyKeyHeaderAndAccepted202(t *testing.T) {
	var execCount atomic.Int32
	srv, _, _ := newHTTPTestServer(t, func(reg *op.Registry, seeded *testkit.SeededLibrary) {
		receipts := op.NewSQLiteReceiptStore(seeded.DB)
		if err := op.Register(reg, op.Spec{
			Name: "synthetic.create",
			Surfaces: op.Surfaces{
				CLI:     op.On(),
				MCP:     op.On(),
				Desktop: op.On(),
				HTTP:    op.On(),
			},
			MCPTool: "synthetic_create",
			Effect:  op.EffectWrite,
		}, func(ctx context.Context, caller op.Caller, in writeTestIn) (writeTestOut, error) {
			inHash, err := op.CanonicalHash(struct {
				Value string `json:"value"`
			}{Value: in.Value})
			if err != nil {
				return writeTestOut{}, err
			}
			key := op.ReceiptKey{
				LibraryID: caller.LibraryID,
				OpName:    "synthetic.create",
				Principal: caller.Principal,
				RequestID: in.RequestID,
			}
			raw, _, err := op.RunIdempotentTx(ctx, seeded.DB, receipts, op.DefaultReceiptTTL, time.Now, key, inHash, func(_ *sql.Tx) ([]byte, error) {
				n := execCount.Add(1)
				return op.Marshal(writeTestOut{
					ID:        "note-" + string(rune('0'+n)),
					Value:     in.Value,
					RequestID: in.RequestID,
				})
			})
			if err != nil {
				return writeTestOut{}, err
			}
			var out writeTestOut
			if err := op.Unmarshal(raw, &out); err != nil {
				return writeTestOut{}, err
			}
			return out, nil
		}); err != nil {
			t.Fatalf("register note.create: %v", err)
		}

		if err := op.Register(reg, op.Spec{
			Name: "job.run",
			Surfaces: op.Surfaces{
				CLI:     op.On(),
				MCP:     op.On(),
				Desktop: op.On(),
				HTTP:    op.On(),
			},
			MCPTool:     "run_job",
			Effect:      op.EffectWrite,
			LongRunning: true,
			ShortWait:   10 * time.Millisecond,
		}, func(ctx context.Context, _ op.Caller, in asyncTestIn) (op.AsyncOutcome[asyncTestOut], error) {
			return op.WaitShort(ctx, 10*time.Millisecond, "", func() (string, string, <-chan op.AsyncResult[asyncTestOut], error) {
				ch := make(chan op.AsyncResult[asyncTestOut], 1)
				if in.DelayMs <= 0 {
					ch <- op.AsyncResult[asyncTestOut]{Value: asyncTestOut{Done: true}}
				}
				return "job-123", "running", ch, nil
			})
		}); err != nil {
			t.Fatalf("register job.run: %v", err)
		}
	}, nil)

	// 1. First write with Idempotency-Key succeeds and records receipt.
	doWrite := func(body, headerKey string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ops/synthetic.create", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-http-token")
		if headerKey != "" {
			req.Header.Set("Idempotency-Key", headerKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		return resp, buf.Bytes()
	}

	r1, b1 := doWrite(`{"value":"hello"}`, "idem-1")
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("first write status=%d body=%s", r1.StatusCode, b1)
	}
	r2, b2 := doWrite(`{"value":"hello"}`, "idem-1")
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("replay write status=%d body=%s", r2.StatusCode, b2)
	}
	if !bytes.Equal(b1, b2) || execCount.Load() != 1 {
		t.Fatalf("idempotent replay mismatch: execCount=%d b1=%s b2=%s", execCount.Load(), b1, b2)
	}

	// Same Idempotency-Key with different payload -> 409 requestIdConflict.
	r3, b3 := doWrite(`{"value":"different"}`, "idem-1")
	if r3.StatusCode != http.StatusConflict || !strings.Contains(string(b3), string(errs.CodeRequestIDConflict)) {
		t.Fatalf("expected 409 requestIdConflict, got %d %s", r3.StatusCode, b3)
	}

	// Conflicting body requestId and Idempotency-Key header -> 400 invalidArgument.
	r4, b4 := doWrite(`{"requestId":"other","value":"hello"}`, "idem-1")
	if r4.StatusCode != http.StatusBadRequest || !strings.Contains(string(b4), string(errs.CodeInvalidArgument)) {
		t.Fatalf("expected 400 invalidArgument, got %d %s", r4.StatusCode, b4)
	}

	// Long-running op returning Accepted -> 202 Accepted with JobRef.
	req202, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ops/job.run", strings.NewReader(`{"delayMs":500}`))
	req202.Header.Set("Authorization", "Bearer test-http-token")
	resp202, err := http.DefaultClient.Do(req202)
	if err != nil {
		t.Fatal(err)
	}
	defer resp202.Body.Close()
	if resp202.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", resp202.StatusCode)
	}
	var jobRef op.JobRef
	if err := json.NewDecoder(resp202.Body).Decode(&jobRef); err != nil {
		t.Fatal(err)
	}
	if jobRef.JobID != "job-123" || jobRef.Status != "running" {
		t.Fatalf("unexpected JobRef: %+v", jobRef)
	}
}

func TestHTTPAuthChallengesOriginAndLiveTokenRotation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
config_version = 1
[mcp]
http_enabled = true
http_host = "127.0.0.1"
http_port = 43115
http_token = { env = "ARMARI_TEST_HTTP_TOKEN" }
allowed_origins = ["http://localhost:5173"]
`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tokVal := "initial-secret-token"
	secStore, err := secret.Open(secret.OpenOptions{
		Mode:    secret.ModeHeadless,
		Backend: secret.BackendHeadlessReadOnly,
		Getenv: func(k string) string {
			if k == "ARMARI_TEST_HTTP_TOKEN" {
				return tokVal
			}
			return ""
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{Papers: seeded.Library, DB: seeded.DB, LibraryDir: seeded.LibraryDir},
	}); err != nil {
		t.Fatal(err)
	}
	if err := op.Register(reg, op.Spec{
		Name: "paper.ping",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonDesktopOnly),
		},
		MCPTool: "ping_paper",
		Effect:  op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}

	httpSrv, err := httpapi.NewServer(httpapi.Config{
		Registry:               reg,
		Addr:                   "127.0.0.1:0",
		TokenProvider:          httpapi.NewConfigTokenProvider(mgr, config.NewSecretStoreResolver(secStore)),
		AllowedOriginsProvider: httpapi.NewConfigOriginsProvider(mgr),
		CallerBuilder: func(r *http.Request) (op.Caller, error) {
			scopes := op.NewScopes(op.ScopeRead)
			if r.Header.Get("X-Test-Write") == "1" {
				scopes[op.ScopeWrite] = true
			}
			return op.Caller{
				Transport: op.TransportHTTP,
				Locality:  op.LocalityLocal,
				LibraryID: "default",
				Principal: "tok",
				Scopes:    scopes,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	httpSrv.Start()
	t.Cleanup(func() { _ = httpSrv.Close(context.Background()) })

	// 1. Missing token -> 401 + WWW-Authenticate.
	resp401, err := http.Get(httpSrv.URL() + "/api/v1/ops")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized || resp401.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("expected 401 with WWW-Authenticate, got %d (%q)", resp401.StatusCode, resp401.Header.Get("WWW-Authenticate"))
	}

	// 2. Disallowed browser Origin -> 403 without WWW-Authenticate.
	reqBadOrigin, _ := http.NewRequest(http.MethodGet, httpSrv.URL()+"/api/v1/ops", nil)
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	reqBadOrigin.Header.Set("Authorization", "Bearer "+tokVal)
	respBadOrigin, err := http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadOrigin.Body.Close()
	if respBadOrigin.StatusCode != http.StatusForbidden || respBadOrigin.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("bad origin status=%d auth=%q", respBadOrigin.StatusCode, respBadOrigin.Header.Get("WWW-Authenticate"))
	}

	// 3. Allowed Origin + valid token -> 200 OK (and destructive metadata exposed).
	reqOK, _ := http.NewRequest(http.MethodGet, httpSrv.URL()+"/api/v1/ops", nil)
	reqOK.Header.Set("Origin", "http://localhost:5173")
	reqOK.Header.Set("Authorization", "Bearer "+tokVal)
	reqOK.Header.Set("X-Test-Write", "1")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	var opsPayload struct {
		Operations []struct {
			Name        string `json:"name"`
			Destructive bool   `json:"destructive"`
		} `json:"operations"`
	}
	if derr := json.NewDecoder(respOK.Body).Decode(&opsPayload); derr != nil {
		_ = respOK.Body.Close()
		t.Fatalf("decode /api/v1/ops: %v", derr)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("allowed origin status=%d, want 200", respOK.StatusCode)
	}
	opsByName := make(map[string]bool, len(opsPayload.Operations))
	for _, opEntry := range opsPayload.Operations {
		opsByName[opEntry.Name] = opEntry.Destructive
	}
	if !opsByName["paper.delete"] || opsByName["paper.get"] {
		t.Fatalf("expected paper.delete destructive=true and paper.get destructive=false, got delete=%v get=%v", opsByName["paper.delete"], opsByName["paper.get"])
	}

	// 4. PolicyDenied op (HTTP surface off) -> 403 WITHOUT WWW-Authenticate (M-I-25).
	reqPol, _ := http.NewRequest(http.MethodPost, httpSrv.URL()+"/api/v1/ops/paper.ping", strings.NewReader(`{}`))
	reqPol.Header.Set("Authorization", "Bearer "+tokVal)
	respPol, err := http.DefaultClient.Do(reqPol)
	if err != nil {
		t.Fatal(err)
	}
	_ = respPol.Body.Close()
	if respPol.StatusCode != http.StatusForbidden || respPol.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("policyDenied must be 403 without WWW-Authenticate, got %d %q", respPol.StatusCode, respPol.Header.Get("WWW-Authenticate"))
	}

	// 5. Missing scope (e.g. online op with only read scope) -> 403 WITH WWW-Authenticate.
	if err := op.Register(reg, op.Spec{
		Name: "paper.sync",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "sync_paper",
		Effect:  op.EffectNetwork,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reqScope, _ := http.NewRequest(http.MethodPost, httpSrv.URL()+"/api/v1/ops/paper.sync", strings.NewReader(`{}`))
	reqScope.Header.Set("Authorization", "Bearer "+tokVal)
	respScope, err := http.DefaultClient.Do(reqScope)
	if err != nil {
		t.Fatal(err)
	}
	_ = respScope.Body.Close()
	if respScope.StatusCode != http.StatusForbidden || !strings.Contains(respScope.Header.Get("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("insufficientScope expected 403 with challenge, got %d %q", respScope.StatusCode, respScope.Header.Get("WWW-Authenticate"))
	}

	// 6. Token rotation takes effect live.
	tokVal = "rotated-secret-token"
	reqOld, _ := http.NewRequest(http.MethodGet, httpSrv.URL()+"/api/v1/ops", nil)
	reqOld.Header.Set("Authorization", "Bearer initial-secret-token")
	respOld, err := http.DefaultClient.Do(reqOld)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOld.Body.Close()
	if respOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token after rotation status=%d, want 401", respOld.StatusCode)
	}
}

func TestHTTPSSEEventsStreamCatchupAndGap(t *testing.T) {
	srv, _, bus := newHTTPTestServer(t, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer test-http-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE headers: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	readEvent := func() (id, evName, data string) {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read SSE line: %v", err)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				return id, evName, data
			}
			if strings.HasPrefix(line, "id: ") {
				id = strings.TrimPrefix(line, "id: ")
			} else if strings.HasPrefix(line, "event: ") {
				evName = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
			}
		}
	}

	snapID, snapEv, _ := readEvent()
	if snapEv != "snapshot" || snapID == "" {
		t.Fatalf("expected snapshot event, got id=%q ev=%q", snapID, snapEv)
	}

	bus.Publish(event.DomainPaper, "paper-1", "paper-2")
	evID, evName, evData := readEvent()
	if evName != "paper" || !strings.Contains(evData, "paper-1") {
		t.Fatalf("expected paper event, got id=%q ev=%q data=%s", evID, evName, evData)
	}

	// Reconnect with Last-Event-ID from snapshot -> catches up on missed paper event.
	bus.Publish(event.DomainJob, "job-9")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"/api/v1/events", nil)
	req2.Header.Set("Authorization", "Bearer test-http-token")
	req2.Header.Set("Last-Event-ID", snapID)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET /api/v1/events catchup: %v", err)
	}
	defer resp2.Body.Close()
	r2 := bufio.NewReader(resp2.Body)
	var caughtUp []string
	for len(caughtUp) < 2 {
		line, err := r2.ReadString('\n')
		if err != nil {
			t.Fatalf("read catchup SSE: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			caughtUp = append(caughtUp, strings.TrimSpace(strings.TrimPrefix(line, "data: ")))
		}
	}
	joined := strings.Join(caughtUp, "\n")
	if !strings.Contains(joined, "paper-1") || !strings.Contains(joined, "job-9") {
		t.Fatalf("catchup missed events: %s", joined)
	}

	// Reconnect with stale epoch -> emits resync event.
	ctx3, cancel3 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel3()
	req3, _ := http.NewRequestWithContext(ctx3, http.MethodGet, srv.URL+"/api/v1/events", nil)
	req3.Header.Set("Authorization", "Bearer test-http-token")
	req3.Header.Set("Last-Event-ID", "999999999:1")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	r3 := bufio.NewReader(resp3.Body)
	var gotResync bool
	for range 5 {
		line, err := r3.ReadString('\n')
		if err != nil {
			break
		}
		if strings.TrimSpace(line) == "event: resync" {
			gotResync = true
			break
		}
	}
	if !gotResync {
		t.Fatal("expected event: resync on epoch mismatch")
	}
}

func TestHTTPMCPTokenIsolationAndSSEDrain(t *testing.T) {
	mcpCalled := 0
	var activeCount atomic.Int32
	var draining atomic.Bool

	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{Papers: seeded.Library, DB: seeded.DB, LibraryDir: seeded.LibraryDir},
	}); err != nil {
		t.Fatal(err)
	}
	bus := event.NewBus(event.Options{})

	httpSrv, err := httpapi.NewServer(httpapi.Config{
		Registry:         reg,
		Bus:              bus,
		Addr:             "127.0.0.1:0",
		Token:            "owner-only-token",
		MCPToken:         "mcp-only-token",
		DisableHostCheck: true,
		SSEKeepAlive:     -1,
		MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mcpCalled++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
		Admit: func(ctx context.Context) (context.Context, func(), bool) {
			if draining.Load() {
				return ctx, nil, false
			}
			activeCount.Add(1)
			return ctx, func() { activeCount.Add(-1) }, true
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	httpSrv.Start()
	t.Cleanup(func() { _ = httpSrv.Close(context.Background()) })

	// 1. MCP token is rejected on /api/v1/ops, /api/v1/ops/*, and /api/v1/events with 403 forbidden.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/ops", ""},
		{http.MethodPost, "/api/v1/ops/paper.list", `{}`},
		{http.MethodGet, "/api/v1/events", ""},
	} {
		req, _ := http.NewRequest(tc.method, httpSrv.URL()+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer mcp-only-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP token on %s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. MCP token IS accepted on /mcp.
	reqMCP, _ := http.NewRequest(http.MethodPost, httpSrv.URL()+"/mcp", strings.NewReader(`{}`))
	reqMCP.Header.Set("Authorization", "Bearer mcp-only-token")
	respMCP, err := http.DefaultClient.Do(reqMCP)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMCP.Body.Close()
	if respMCP.StatusCode != http.StatusOK || mcpCalled != 1 {
		t.Fatalf("MCP token on /mcp status=%d called=%d, want 200/1", respMCP.StatusCode, mcpCalled)
	}

	// 3. Idempotency-Key header on read op (paper.list, no requestId in schema) succeeds cleanly.
	reqRead, _ := http.NewRequest(http.MethodPost, httpSrv.URL()+"/api/v1/ops/paper.list", strings.NewReader(`{}`))
	reqRead.Header.Set("Authorization", "Bearer owner-only-token")
	reqRead.Header.Set("Idempotency-Key", "read-req-1")
	respRead, err := http.DefaultClient.Do(reqRead)
	if err != nil {
		t.Fatal(err)
	}
	_ = respRead.Body.Close()
	if respRead.StatusCode != http.StatusOK {
		t.Fatalf("read op with Idempotency-Key status=%d, want 200", respRead.StatusCode)
	}

	// 4. Open SSE stream terminates promptly when CloseSSE() runs, and draining rejects new ops with 503.
	sseReq, _ := http.NewRequest(http.MethodGet, httpSrv.URL()+"/api/v1/events", nil)
	sseReq.Header.Set("Authorization", "Bearer owner-only-token")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	sseDone := make(chan struct{})
	go func() {
		buf := make([]byte, 512)
		for {
			if _, rerr := sseResp.Body.Read(buf); rerr != nil {
				close(sseDone)
				return
			}
		}
	}()
	httpSrv.CloseSSE()
	select {
	case <-sseDone:
	case <-time.After(time.Second):
		t.Fatal("SSE stream did not close promptly after CloseSSE()")
	}
	_ = sseResp.Body.Close()

	draining.Store(true)
	reqDrain, _ := http.NewRequest(http.MethodPost, httpSrv.URL()+"/api/v1/ops/paper.list", strings.NewReader(`{}`))
	reqDrain.Header.Set("Authorization", "Bearer owner-only-token")
	respDrain, err := http.DefaultClient.Do(reqDrain)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDrain.Body.Close()
	if respDrain.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining invoke status=%d, want 503", respDrain.StatusCode)
	}
}

type testPDFResolver struct {
	files map[string]pdfserve.ResolvedAttachment
}

func (r testPDFResolver) ResolvePDF(_ context.Context, _ op.Caller, id string) (pdfserve.ResolvedAttachment, error) {
	att, ok := r.files[id]
	if !ok {
		return pdfserve.ResolvedAttachment{}, os.ErrNotExist
	}
	return att, nil
}

func TestHTTPAttachmentPDFRangeAndFallbackFonts(t *testing.T) {
	tmpDir := t.TempDir()
	pdfPath := filepath.Join(tmpDir, "doc.pdf")
	pdfBytes := []byte("%PDF-1.7\n1 0 obj << /Type /Catalog >> endobj\n%%EOF\n")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	htmlPath := filepath.Join(tmpDir, "fake.pdf")
	if err := os.WriteFile(htmlPath, []byte("<html>not a pdf</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	fontDir := filepath.Join(tmpDir, "fonts")
	if err := os.MkdirAll(fontDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scFont := append([]byte("ttcf\x00\x01\x00\x00"), make([]byte, 56)...)
	jpFont := append([]byte("OTTO\x00\x0c\x00\x00"), make([]byte, 56)...)
	if err := os.WriteFile(filepath.Join(fontDir, "PingFang.ttc"), scFont, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fontDir, "NotoSansJP-Regular.otf"), jpFont, 0o644); err != nil {
		t.Fatal(err)
	}

	srv, _, _ := newHTTPTestServer(t, nil, func(c *httpapi.Config) {
		c.PDFConfig = pdfserve.Config{DataDir: tmpDir}
		c.PDFResolver = testPDFResolver{
			files: map[string]pdfserve.ResolvedAttachment{
				"att-ok":   {Path: pdfPath, ContentType: "application/pdf"},
				"att-html": {Path: htmlPath, ContentType: "application/pdf"},
			},
		}
		c.FontHandler = sysfonts.NewHandler(sysfonts.Config{Dirs: []string{fontDir}})
	})

	// 1. Attachment PDF Range request returns 206 Partial Content.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-ok/pdf", nil)
	req.Header.Set("Authorization", "Bearer test-http-token")
	req.Header.Set("Range", "bytes=0-7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var gotBuf bytes.Buffer
	_, _ = gotBuf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("PDF Range status = %d, want 206", resp.StatusCode)
	}
	if gotBuf.String() != "%PDF-1.7" {
		t.Fatalf("PDF Range body = %q, want %%PDF-1.7", gotBuf.String())
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", resp.Header.Get("X-Content-Type-Options"))
	}

	// 2. Non-PDF magic rejected with 404.
	reqHTML, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-html/pdf", nil)
	reqHTML.Header.Set("Authorization", "Bearer test-http-token")
	respHTML, err := http.DefaultClient.Do(reqHTML)
	if err != nil {
		t.Fatal(err)
	}
	_ = respHTML.Body.Close()
	if respHTML.StatusCode != http.StatusNotFound {
		t.Fatalf("non-PDF status = %d, want 404", respHTML.StatusCode)
	}

	// 3. Font manifest & font bytes served behind auth.
	reqManifest, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/fonts/manifest", nil)
	reqManifest.Header.Set("Authorization", "Bearer test-http-token")
	respManifest, err := http.DefaultClient.Do(reqManifest)
	if err != nil {
		t.Fatal(err)
	}
	var mf sysfonts.Manifest
	err = json.NewDecoder(respManifest.Body).Decode(&mf)
	_ = respManifest.Body.Close()
	if err != nil || respManifest.StatusCode != http.StatusOK || !mf.Available {
		t.Fatalf("font manifest status=%d err=%v manifest=%+v", respManifest.StatusCode, err, mf)
	}

	shiftjisFontID := ""
	for _, f := range mf.Fonts {
		if f.CharsetName == "shiftjis" {
			shiftjisFontID = f.ID
			break
		}
	}
	if shiftjisFontID == "" {
		t.Fatalf("expected shiftjis entry in font manifest, got %+v", mf.Fonts)
	}

	reqFont, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/fonts/"+shiftjisFontID, nil)
	reqFont.Header.Set("Authorization", "Bearer test-http-token")
	respFont, err := http.DefaultClient.Do(reqFont)
	if err != nil {
		t.Fatal(err)
	}
	var fontBuf bytes.Buffer
	_, _ = fontBuf.ReadFrom(respFont.Body)
	_ = respFont.Body.Close()
	if respFont.StatusCode != http.StatusOK || !bytes.Equal(fontBuf.Bytes(), jpFont) {
		t.Fatalf("GET /api/v1/fonts/%s status=%d len=%d", shiftjisFontID, respFont.StatusCode, fontBuf.Len())
	}

	// 4. Caller without ScopeContent is denied attachment PDF.
	srvNoContent, _, _ := newHTTPTestServer(t, nil, func(c *httpapi.Config) {
		c.PDFResolver = testPDFResolver{
			files: map[string]pdfserve.ResolvedAttachment{
				"att-ok": {Path: pdfPath, ContentType: "application/pdf"},
			},
		}
		c.CallerBuilder = func(_ *http.Request) (op.Caller, error) {
			return op.Caller{
				Transport: op.TransportHTTP,
				Locality:  op.LocalityLocal,
				Principal: "read-only",
				Scopes:    op.NewScopes(op.ScopeRead),
			}, nil
		}
	})
	reqDenied, _ := http.NewRequest(http.MethodGet, srvNoContent.URL+"/api/v1/attachments/att-ok/pdf", nil)
	reqDenied.Header.Set("Authorization", "Bearer test-http-token")
	respDenied, err := http.DefaultClient.Do(reqDenied)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDenied.Body.Close()
	if respDenied.StatusCode != http.StatusForbidden {
		t.Fatalf("PDF without ScopeContent status = %d, want 403", respDenied.StatusCode)
	}
}

// TestReproR2D_4_ConfigTokenProviderDefaultSlotFallback verifies review #4:
// when mcp.http_token is unset in config.toml, NewConfigTokenProvider falls back
// to the default secret store slot (secret.SlotMCPHTTPToken).
func TestReproR2D_4_ConfigTokenProviderDefaultSlotFallback(t *testing.T) {
	ctx := context.Background()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	mgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	if !mgr.Snapshot().Config.MCP.HTTPToken.IsZero() {
		t.Fatalf("expected default mcp.http_token to be zero, got %+v", mgr.Snapshot().Config.MCP.HTTPToken)
	}

	secStore := secret.NewStore(secret.NewMemoryBackend())
	provider := httpapi.NewConfigTokenProvider(mgr, config.NewSecretStoreResolver(secStore))

	// 1. Unset in config.toml and missing in secret store -> ("", nil) so auth denies cleanly (401).
	tok, err := provider(ctx)
	if err != nil || tok != "" {
		t.Fatalf("missing default slot: got (%q, %v), want (\"\", nil)", tok, err)
	}

	// 2. Populating default slot makes provider return it immediately without editing config.toml.
	if err := secStore.Set(ctx, secret.SlotMCPHTTPToken, "rotated-default-slot-token"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}
	tok, err = provider(ctx)
	if err != nil || tok != "rotated-default-slot-token" {
		t.Fatalf("populated default slot: got (%q, %v), want (%q, nil)", tok, err, "rotated-default-slot-token")
	}

	// 3. Clearing the slot immediately returns ("", nil) again.
	if err := secStore.Delete(ctx, secret.SlotMCPHTTPToken); err != nil {
		t.Fatalf("secStore.Delete: %v", err)
	}
	tok, err = provider(ctx)
	if err != nil || tok != "" {
		t.Fatalf("cleared default slot: got (%q, %v), want (\"\", nil)", tok, err)
	}
}

type testDownloadResolver struct {
	files map[string]pdfserve.DownloadAttachment
}

func (r testDownloadResolver) ResolveDownload(_ context.Context, _ op.Caller, id string) (pdfserve.DownloadAttachment, error) {
	att, ok := r.files[id]
	if !ok {
		return pdfserve.DownloadAttachment{}, os.ErrNotExist
	}
	return att, nil
}

func TestHTTPAttachmentAuthorizedDownload(t *testing.T) {
	dataDir := t.TempDir()
	libDir := t.TempDir()
	pdfRel := filepath.ToSlash(filepath.Join("papers", "aa", "p1", "Smith2024.pdf"))
	pdfPath := filepath.Join(libDir, filepath.FromSlash(pdfRel))
	if err := os.MkdirAll(filepath.Dir(pdfPath), 0o755); err != nil {
		t.Fatal(err)
	}
	pdfBytes := []byte("%PDF-1.7\nverified attachment bytes\n%%EOF\n")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sumBytes := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sumBytes[:])

	tamperedRel := filepath.ToSlash(filepath.Join("papers", "aa", "p1", "tampered.pdf"))
	tamperedPath := filepath.Join(libDir, filepath.FromSlash(tamperedRel))
	if err := os.WriteFile(tamperedPath, []byte("%PDF-1.7\ntampered attachment bytes\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	htmlRel := filepath.ToSlash(filepath.Join("papers", "aa", "p1", "supplement.html"))
	htmlPath := filepath.Join(libDir, filepath.FromSlash(htmlRel))
	htmlBytes := []byte("<html><script>alert(1)</script></html>")
	if err := os.WriteFile(htmlPath, htmlBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	htmlSum := sha256.Sum256(htmlBytes)
	htmlSHA := hex.EncodeToString(htmlSum[:])

	outsidePath := filepath.Join(t.TempDir(), "host-secret.pdf")
	if err := os.WriteFile(outsidePath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	srv, _, _ := newHTTPTestServer(t, nil, func(c *httpapi.Config) {
		// Deliberately set DataDir separate from libDir to verify managed
		// attachments resolve strictly against libDir (#5).
		c.PDFConfig = pdfserve.Config{DataDir: dataDir}
		c.DownloadResolver = testDownloadResolver{
			files: map[string]pdfserve.DownloadAttachment{
				"att-ok": {
					ID:          "att-ok",
					Path:        pdfPath,
					ContentType: "application/pdf",
					SHA256:      pdfSHA,
					Size:        int64(len(pdfBytes)),
					State:       "ok",
					LinkMode:    "managed",
					RootDir:     libDir,
					RelPath:     pdfRel,
					Filename:    "Smith2024-Test.pdf",
				},
				"att-html": {
					ID:          "att-html",
					Path:        htmlPath,
					ContentType: "text/html",
					SHA256:      htmlSHA,
					Size:        int64(len(htmlBytes)),
					State:       "ok",
					LinkMode:    "managed",
					RootDir:     libDir,
					RelPath:     htmlRel,
					Filename:    "supplement.html",
				},
				"att-linked": {
					ID:          "att-linked",
					Path:        outsidePath,
					ContentType: "application/pdf",
					SHA256:      pdfSHA,
					Size:        int64(len(pdfBytes)),
					State:       "ok",
					LinkMode:    "linked",
					Filename:    "host-secret.pdf",
				},
				"att-tampered": {
					ID:          "att-tampered",
					Path:        tamperedPath,
					ContentType: "application/pdf",
					SHA256:      pdfSHA,
					Size:        int64(len(pdfBytes)),
					State:       "ok",
					LinkMode:    "managed",
					RootDir:     libDir,
					RelPath:     tamperedRel,
					Filename:    "tampered.pdf",
				},
				"att-remote": {
					ID:          "att-remote",
					Path:        pdfPath,
					ContentType: "application/pdf",
					SHA256:      pdfSHA,
					Size:        int64(len(pdfBytes)),
					State:       "remote",
					LinkMode:    "managed",
					RootDir:     libDir,
					RelPath:     pdfRel,
				},
			},
		}
	})

	// 1. Unauthenticated request returns 401.
	reqNoAuth, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-ok/download", nil)
	respNoAuth, err := http.DefaultClient.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download status = %d, want 401", respNoAuth.StatusCode)
	}

	// 2. Authorized download returns 200, Content-Disposition attachment, strict CSP, ETag, and exact bytes
	// even when PDFConfig.DataDir != libDir (#5).
	reqOK, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-ok/download", nil)
	reqOK.Header.Set("Authorization", "Bearer test-http-token")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	var gotBuf bytes.Buffer
	_, _ = gotBuf.ReadFrom(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("authorized download status = %d, want 200", respOK.StatusCode)
	}
	if !bytes.Equal(gotBuf.Bytes(), pdfBytes) {
		t.Fatalf("downloaded bytes mismatch")
	}
	if cd := respOK.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment;") || !strings.Contains(cd, "Smith2024-Test.pdf") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if csp := respOK.Header.Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
	if etag := respOK.Header.Get("ETag"); etag != `"sha256-`+pdfSHA+`"` {
		t.Fatalf("ETag = %q", etag)
	}

	// 2b. Non-PDF (text/html) forced to application/octet-stream + CSP (#3).
	reqHTML, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-html/download", nil)
	reqHTML.Header.Set("Authorization", "Bearer test-http-token")
	respHTML, err := http.DefaultClient.Do(reqHTML)
	if err != nil {
		t.Fatal(err)
	}
	_ = respHTML.Body.Close()
	if respHTML.StatusCode != http.StatusOK {
		t.Fatalf("html supplement download status = %d, want 200", respHTML.StatusCode)
	}
	if ct := respHTML.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("html Content-Type = %q, want application/octet-stream", ct)
	}
	if csp := respHTML.Header.Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Fatalf("html CSP = %q", csp)
	}

	// 2c. Non-managed (linked) attachment returns 409 Conflict (#1).
	reqLinked, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-linked/download", nil)
	reqLinked.Header.Set("Authorization", "Bearer test-http-token")
	respLinked, err := http.DefaultClient.Do(reqLinked)
	if err != nil {
		t.Fatal(err)
	}
	_ = respLinked.Body.Close()
	if respLinked.StatusCode != http.StatusConflict {
		t.Fatalf("linked attachment download status = %d, want 409", respLinked.StatusCode)
	}

	// 3. Tampered file fails SHA-256 verification before streaming.
	reqBad, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-tampered/download", nil)
	reqBad.Header.Set("Authorization", "Bearer test-http-token")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusConflict {
		t.Fatalf("tampered download status = %d, want 409", respBad.StatusCode)
	}

	// 4. Remote attachment returns 409 conflict.
	reqRemote, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-remote/download", nil)
	reqRemote.Header.Set("Authorization", "Bearer test-http-token")
	respRemote, err := http.DefaultClient.Do(reqRemote)
	if err != nil {
		t.Fatal(err)
	}
	_ = respRemote.Body.Close()
	if respRemote.StatusCode != http.StatusConflict {
		t.Fatalf("remote download status = %d, want 409", respRemote.StatusCode)
	}

	// 5. Missing ScopeContent returns 403 insufficientScope.
	srvNoContent, _, _ := newHTTPTestServer(t, nil, func(c *httpapi.Config) {
		c.PDFConfig = pdfserve.Config{DataDir: dataDir}
		c.DownloadResolver = testDownloadResolver{
			files: map[string]pdfserve.DownloadAttachment{
				"att-ok": {
					ID:          "att-ok",
					Path:        pdfPath,
					ContentType: "application/pdf",
					SHA256:      pdfSHA,
					Size:        int64(len(pdfBytes)),
					State:       "ok",
					LinkMode:    "managed",
					RootDir:     libDir,
					RelPath:     pdfRel,
				},
			},
		}
		c.CallerBuilder = func(_ *http.Request) (op.Caller, error) {
			return op.Caller{
				Transport: op.TransportHTTP,
				Locality:  op.LocalityLocal,
				Principal: "read-only",
				Scopes:    op.NewScopes(op.ScopeRead),
			}, nil
		}
	})
	reqDenied, _ := http.NewRequest(http.MethodGet, srvNoContent.URL+"/api/v1/attachments/att-ok/download", nil)
	reqDenied.Header.Set("Authorization", "Bearer test-http-token")
	respDenied, err := http.DefaultClient.Do(reqDenied)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDenied.Body.Close()
	if respDenied.StatusCode != http.StatusForbidden {
		t.Fatalf("download without ScopeContent status = %d, want 403", respDenied.StatusCode)
	}

	// 6. Range GET returns 206 Partial Content and HEAD returns headers without re-hashing body.
	reqRange, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/attachments/att-ok/download", nil)
	reqRange.Header.Set("Authorization", "Bearer test-http-token")
	reqRange.Header.Set("Range", "bytes=0-4")
	respRange, err := http.DefaultClient.Do(reqRange)
	if err != nil {
		t.Fatal(err)
	}
	var rangeBuf bytes.Buffer
	_, _ = rangeBuf.ReadFrom(respRange.Body)
	_ = respRange.Body.Close()
	if respRange.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBuf.Bytes(), pdfBytes[:5]) {
		t.Fatalf("download range status=%d body=%q", respRange.StatusCode, rangeBuf.Bytes())
	}

	reqHead, _ := http.NewRequest(http.MethodHead, srv.URL+"/api/v1/attachments/att-ok/download", nil)
	reqHead.Header.Set("Authorization", "Bearer test-http-token")
	reqHead.Header.Set("Range", "bytes=0-4")
	respHead, err := http.DefaultClient.Do(reqHead)
	if err != nil {
		t.Fatal(err)
	}
	_ = respHead.Body.Close()
	if respHead.StatusCode != http.StatusPartialContent || respHead.Header.Get("Content-Length") != "5" {
		t.Fatalf("download HEAD range status=%d len=%q", respHead.StatusCode, respHead.Header.Get("Content-Length"))
	}
}
