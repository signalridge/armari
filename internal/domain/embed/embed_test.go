package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/netutil"
)

var (
	_ Embedder          = (*RemoteEmbedder)(nil)
	_ http.RoundTripper = (*recordingTransport)(nil)
)

type embedCassette struct {
	Version      int `json:"version"`
	Interactions []struct {
		Request struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"request"`
		Response struct {
			Status  int                 `json:"status"`
			Headers map[string][]string `json:"headers"`
			Body    json.RawMessage     `json:"body"`
		} `json:"response"`
	} `json:"interactions"`
}

func loadEmbedCassette(t *testing.T, name string) (http.RoundTripper, *[]http.Header) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cassettes", name))
	if err != nil {
		t.Fatalf("read cassette %s: %v", name, err)
	}
	var cf embedCassette
	if err := json.Unmarshal(raw, &cf); err != nil {
		t.Fatalf("unmarshal cassette %s: %v", name, err)
	}
	var mu sync.Mutex
	var idx int
	var hdrs []http.Header
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if idx >= len(cf.Interactions) {
			return nil, errors.New("cassette exhausted")
		}
		inter := cf.Interactions[idx]
		idx++
		hdrs = append(hdrs, req.Header.Clone())
		if inter.Request.Method != "" && req.Method != inter.Request.Method {
			t.Errorf("method = %q, want %q", req.Method, inter.Request.Method)
		}
		if inter.Request.Path != "" && req.URL.Path != inter.Request.Path {
			t.Errorf("path = %q, want %q", req.URL.Path, inter.Request.Path)
		}
		h := make(http.Header)
		for k, v := range inter.Response.Headers {
			h[k] = append([]string(nil), v...)
		}
		return &http.Response{
			StatusCode: inter.Response.Status,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader(inter.Response.Body)),
			Request:    req,
		}, nil
	})
	return rt, &hdrs
}

func TestModelRegistryAndIDUniqueness(t *testing.T) {
	spec, err := ResolveModel(ModelConfig{
		Provider: "ollama",
		Name:     "qwen3-embedding:0.6b",
	})
	if err != nil {
		t.Fatalf("ResolveModel default: %v", err)
	}
	if spec.NativeDim != 1024 || spec.Dim != 256 || !spec.SupportsTruncation {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	wantQuery := "Instruct: " + DefaultQwen3QueryInstruction + "\nQuery: attention mechanism"
	if got := spec.FormatQuery("attention mechanism"); got != wantQuery {
		t.Fatalf("FormatQuery = %q, want %q", got, wantQuery)
	}
	if got := spec.FormatDocument("raw chunk"); got != "raw chunk" {
		t.Fatalf("FormatDocument = %q, want raw chunk", got)
	}

	bge, err := ResolveModel(ModelConfig{Provider: "ollama", Name: "bge-m3"})
	if err != nil {
		t.Fatalf("ResolveModel bge-m3: %v", err)
	}
	if bge.Dim != 1024 || bge.SupportsTruncation {
		t.Fatalf("unexpected bge-m3 spec: %+v", bge)
	}

	if _, err := ResolveModel(ModelConfig{Provider: "ollama", Name: "bge-m3", Dim: 256}); !errors.Is(err, ErrInvalidModelConfig) {
		t.Fatalf("expected ErrInvalidModelConfig for non-truncatable dim override, got %v", err)
	}
	if _, err := ResolveModel(ModelConfig{Provider: "ollama", Name: "custom-embed"}); !errors.Is(err, ErrInvalidModelConfig) {
		t.Fatalf("expected ErrInvalidModelConfig for unknown model without dim, got %v", err)
	}
	custom, err := ResolveModel(ModelConfig{Provider: "ollama", Name: "custom-embed", NativeDim: 384})
	if err != nil {
		t.Fatalf("ResolveModel custom: %v", err)
	}
	if custom.Dim != 384 || custom.SupportsTruncation {
		t.Fatalf("unexpected custom spec: %+v", custom)
	}

	otherInst := "Retrieve scientific abstracts"
	spec2, err := ResolveModel(ModelConfig{
		Provider:         "ollama",
		Name:             "qwen3-embedding:0.6b",
		QueryInstruction: &otherInst,
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec2.ID == spec.ID {
		t.Fatalf("expected distinct ModelID when instruction changes, got %q", spec.ID)
	}
}

func TestPostProcessNormalizeAndQuantize(t *testing.T) {
	vec, err := ProcessVector([]float32{3, 4, 99, 99}, 2, true)
	if err != nil {
		t.Fatalf("ProcessVector: %v", err)
	}
	if len(vec) != 2 {
		t.Fatalf("len(vec) = %d, want 2", len(vec))
	}
	if math.Abs(float64(vec[0])-0.6) > 1e-6 || math.Abs(float64(vec[1])-0.8) > 1e-6 {
		t.Fatalf("normalized vec = %v, want [0.6, 0.8]", vec)
	}

	q := QuantizeInt8([]float32{0.6, 0.8, -1.0, 0.0})
	wantQ := []int8{76, 102, -127, 0}
	if !slices.Equal(q, wantQ) {
		t.Fatalf("QuantizeInt8 = %v, want %v", q, wantQ)
	}

	dq := DequantizeInt8(q)
	if math.Abs(float64(dq[2])+1.0) > 1e-5 {
		t.Fatalf("DequantizeInt8[2] = %v, want -1.0", dq[2])
	}

	z, err := NormalizeL2([]float32{0, 0, 0})
	if err != nil || !slices.Equal(z, []float32{0, 0, 0}) {
		t.Fatalf("NormalizeL2(zero) = %v, %v", z, err)
	}

	if _, err := NormalizeL2([]float32{float32(math.NaN()), 1}); !errors.Is(err, ErrInvalidFloat) {
		t.Fatalf("expected ErrInvalidFloat on NaN, got %v", err)
	}
	if _, err := ProcessVector([]float32{1}, 2, true); !errors.Is(err, ErrVectorDim) {
		t.Fatalf("expected ErrVectorDim, got %v", err)
	}
}

func TestInputHashAndChunkFormatting(t *testing.T) {
	in1 := FormatChunkInput("Attention Is All You Need", "3.2 Self-Attention", "Scaled dot-product...")
	if in1 != "Attention Is All You Need > 3.2 Self-Attention\nScaled dot-product..." {
		t.Fatalf("unexpected FormatChunkInput: %q", in1)
	}
	if got := FormatChunkInput("", "", "Only text"); got != "Only text" {
		t.Fatalf("unexpected FormatChunkInput without metadata: %q", got)
	}

	base := ComputeInputHash("m1", 256, "p:", in1)
	if len(base) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got %d", len(base))
	}
	variants := []string{
		ComputeInputHash("m2", 256, "p:", in1),
		ComputeInputHash("m1", 512, "p:", in1),
		ComputeInputHash("m1", 256, "q:", in1),
		ComputeInputHash("m1", 256, "p:", FormatChunkInput("Different Title", "3.2 Self-Attention", "Scaled dot-product...")),
		ComputeInputHash("m1", 256, "p:", FormatChunkInput("Attention Is All You Need", "4.0 Experiments", "Scaled dot-product...")),
	}
	for i, h := range variants {
		if h == base {
			t.Fatalf("variant %d collided with base hash", i)
		}
	}
	if ComputeInputHash("ab", 256, "c", "d") == ComputeInputHash("a", 256, "bc", "d") {
		t.Fatal("input hash suffered boundary collision")
	}
}

func TestLoopbackPolicy(t *testing.T) {
	for _, okURL := range []string{
		"http://127.0.0.1:11434",
		"http://localhost:11434",
		"http://[::1]:11434",
		"https://sub.localhost:8443",
	} {
		if _, err := ValidateEndpoint(okURL, false); err != nil {
			t.Fatalf("expected loopback %q allowed, got %v", okURL, err)
		}
	}

	for _, badURL := range []string{
		"https://api.openai.com",
		"http://192.168.1.50:11434",
		"http://0.0.0.0:11434",
		"http://example.com:8080",
	} {
		if _, err := ValidateEndpoint(badURL, false); !errors.Is(err, ErrNonLoopbackEndpoint) {
			t.Fatalf("expected ErrNonLoopbackEndpoint for %q, got %v", badURL, err)
		}
	}
	if _, err := ValidateEndpoint("https://api.openai.com", true); err != nil {
		t.Fatalf("expected https non-loopback allowed when AllowNonLoopback=true, got %v", err)
	}
	for _, cleartextRemote := range []string{
		"http://192.168.1.50:11434",
		"http://0.0.0.0:11434",
		"http://example.com:8080",
	} {
		if _, err := ValidateEndpoint(cleartextRemote, true); !errors.Is(err, ErrInvalidEndpoint) {
			t.Fatalf("expected ErrInvalidEndpoint for cleartext non-loopback %q even with AllowNonLoopback=true, got %v", cleartextRemote, err)
		}
	}

	if _, err := NewRemote(RemoteConfig{Provider: "ollama", BaseURL: "http://10.0.0.5:11434"}); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("NewRemote(ollama) should reject non-loopback by default, got %v", err)
	}
	if _, err := NewRemote(RemoteConfig{
		Provider: "openai-compatible",
		BaseURL:  "https://api.openai.com",
		Model:    ModelConfig{Name: "text-embedding-3-small"},
	}); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("NewRemote(openai-compatible) should reject non-loopback by default, got %v", err)
	}
}

type recordingTransport struct {
	inner http.RoundTripper
	calls atomic.Int32
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	if t.inner == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return t.inner.RoundTrip(req)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRedirectPrivacyPolicyDefaultAndInjectedTransport(t *testing.T) {
	var nonLoopbackCalls atomic.Int32
	hop2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.168.1.50:11434"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer hop2.Close()

	hop2Port := strings.TrimPrefix(hop2.URL, "http://127.0.0.1:")
	hop1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:"+hop2Port+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer hop1.Close()

	spyTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !netutil.IsLoopbackHost(req.URL.Hostname()) {
			nonLoopbackCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       http.NoBody,
				Header:     make(http.Header),
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	for _, tc := range []struct {
		name      string
		transport http.RoundTripper
	}{
		{"default_transport", nil},
		{"injected_transport", spyTransport},
	} {
		t.Run("ollama/"+tc.name, func(t *testing.T) {
			nonLoopbackCalls.Store(0)
			emb, err := NewRemote(RemoteConfig{
				Provider:  "ollama",
				BaseURL:   hop1.URL,
				Transport: tc.transport,
				Model:     ModelConfig{Name: "qwen3-embedding:0.6b"},
			})
			if err != nil {
				t.Fatalf("NewRemote(ollama): %v", err)
			}
			_, err = emb.EmbedQuery(context.Background(), "secret paper text")
			if !errors.Is(err, ErrNonLoopbackEndpoint) {
				t.Fatalf("expected ErrNonLoopbackEndpoint on redirect, got %v", err)
			}
			if nonLoopbackCalls.Load() != 0 {
				t.Fatalf("non-loopback transport was called %d times, want 0", nonLoopbackCalls.Load())
			}
		})

		t.Run("openai/"+tc.name, func(t *testing.T) {
			nonLoopbackCalls.Store(0)
			emb, err := NewRemote(RemoteConfig{
				Provider:  "openai-compatible",
				BaseURL:   hop1.URL,
				Transport: tc.transport,
				Model:     ModelConfig{Name: "nomic-embed-text"},
			})
			if err != nil {
				t.Fatalf("NewRemote(openai-compatible): %v", err)
			}
			_, err = emb.EmbedDocuments(context.Background(), []string{"secret paper text"})
			if !errors.Is(err, ErrNonLoopbackEndpoint) {
				t.Fatalf("expected ErrNonLoopbackEndpoint on redirect, got %v", err)
			}
			if nonLoopbackCalls.Load() != 0 {
				t.Fatalf("non-loopback transport was called %d times, want 0", nonLoopbackCalls.Load())
			}
		})
	}

	httpsHop2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://remote-embed.example.com"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer httpsHop2.Close()

	allowTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "remote-embed.example.com" && req.URL.Scheme == "https" {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(req.URL.Path, "/api/tags"):
				_ = json.NewEncoder(w).Encode(ollamaTagsResponse{
					Models: []struct {
						Name   string `json:"name"`
						Model  string `json:"model"`
						Digest string `json:"digest"`
					}{{Name: "qwen3-embedding:0.6b", Model: "qwen3-embedding:0.6b", Digest: "sha256:allowed"}},
				})
			case strings.HasSuffix(req.URL.Path, "/api/embed"):
				_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{makeUnitStub(256, 3, 4)}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"index": 0, "embedding": makeUnitStub(256, 3, 4)}},
				})
			}
			return w.Result(), nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	allowPol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	_ = allowPol.ConfirmNonLoopback(privacy.KindEmbed, "https://remote-embed.example.com")
	allowPriv := privacy.NewManager(allowPol)

	emb, err := NewRemote(RemoteConfig{
		Provider:         "ollama",
		BaseURL:          httpsHop2.URL,
		AllowNonLoopback: true,
		Privacy:          allowPriv,
		Transport:        allowTransport,
		Model:            ModelConfig{Name: "qwen3-embedding:0.6b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emb.EmbedQuery(context.Background(), "allowed"); err != nil {
		t.Fatalf("expected approved https redirect to succeed, got %v", err)
	}
}

func TestRemoteEmbedderCassettesAndGovernance(t *testing.T) {
	t.Run("ollama_cassette", func(t *testing.T) {
		rt, _ := loadEmbedCassette(t, "ollama_embed.json")
		emb, err := NewRemote(RemoteConfig{
			Provider:   "ollama",
			AppVersion: "0.9.0",
			Transport:  rt,
			Model:      ModelConfig{Name: "qwen3-embedding:0.6b", Dim: 4},
		})
		if err != nil {
			t.Fatalf("NewRemote: %v", err)
		}
		vec, err := emb.EmbedQuery(context.Background(), "attention")
		if err != nil {
			t.Fatalf("EmbedQuery: %v", err)
		}
		if len(vec) != 4 || math.Abs(float64(vec[0])-0.6) > 1e-5 || math.Abs(float64(vec[1])-0.8) > 1e-5 {
			t.Fatalf("unexpected vec: %v", vec)
		}
		if !strings.Contains(emb.ModelID(), "9c2b0156a4f3") {
			t.Fatalf("ModelID = %q missing digest", emb.ModelID())
		}
	})

	t.Run("openai_cassette_privacy_ratelimit_redacted_logs", func(t *testing.T) {
		rt, hdrs := loadEmbedCassette(t, "openai_embed.json")
		pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
		_ = pol.ConfirmNonLoopback(privacy.KindEmbed, "https://api.openai.com/v1")
		privMgr := privacy.NewManager(pol)

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		emb, err := NewRemote(RemoteConfig{
			Provider:         "openai",
			AllowNonLoopback: true,
			Privacy:          privMgr,
			Logger:           logger,
			Transport:        rt,
			APIKeyProvider:   func(context.Context) (string, error) { return "sk-embed-secret-xyz", nil },
			Model:            ModelConfig{Name: "text-embedding-3-small", Dim: 4},
		})
		if err != nil {
			t.Fatalf("NewRemote: %v", err)
		}

		// Private paper context must be blocked by privacy gate.
		privCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
			Kind:    privacy.KindEmbed,
			PaperID: "p-priv",
			Private: true,
		})
		if _, err := emb.EmbedDocuments(privCtx, []string{"private chunk"}); !errors.Is(err, privacy.ErrPrivatePaper) {
			t.Fatalf("expected ErrPrivatePaper, got %v", err)
		}

		docs, err := emb.EmbedDocuments(context.Background(), []string{"first", "second"})
		if err != nil {
			t.Fatalf("EmbedDocuments: %v", err)
		}
		if len(docs) != 2 || math.Abs(float64(docs[0][0])-0.6) > 1e-5 || math.Abs(float64(docs[1][1])-0.6) > 1e-5 || math.Abs(float64(docs[1][2])-0.8) > 1e-5 {
			t.Fatalf("out-of-order reassembly failed: %v", docs)
		}
		if len(*hdrs) != 1 || (*hdrs)[0].Get("Authorization") != "Bearer sk-embed-secret-xyz" {
			t.Fatalf("unexpected headers: %+v", *hdrs)
		}
		logs := logBuf.String()
		if strings.Contains(logs, "sk-embed-secret-xyz") {
			t.Fatalf("logs leaked API key: %s", logs)
		}
		if !strings.Contains(logs, "provider=openai") || !strings.Contains(logs, "status=200") {
			t.Fatalf("expected redacted embed log entry, got %s", logs)
		}
	})
}

func TestRegression_EmbedRedirectSSRFQueryMissingKeyAndPreFlightPrivacy(t *testing.T) {
	// 1. Approved remote embed endpoint 307-redirecting into loopback must be blocked (0 hits).
	var loopbackHits atomic.Int32
	localTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localTarget.Close()

	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	_ = pol.ConfirmNonLoopback(privacy.KindEmbed, "https://embed.approved.example")
	privMgr := privacy.NewManager(pol)

	redirectRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "embed.approved.example" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{localTarget.URL + "/internal"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	emb, err := NewRemote(RemoteConfig{
		Provider:         "openai",
		BaseURL:          "https://embed.approved.example/v1",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		Transport:        redirectRT,
		APIKeyProvider:   func(context.Context) (string, error) { return "sk-ok", nil },
		Model:            ModelConfig{Name: "text-embedding-3-small", Dim: 4},
	})
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	if _, err := emb.EmbedDocuments(context.Background(), []string{"hello"}); err == nil {
		t.Fatalf("expected SSRF redirect to loopback to be blocked")
	}
	if loopbackHits.Load() != 0 {
		t.Fatalf("embed SSRF regression: remote endpoint redirected POST to loopback (%d hits)", loopbackHits.Load())
	}

	// 2. normalizeEmbedBaseURL preserves query string and fragment.
	u, err := ValidateEndpoint("https://gateway.example.com?api-version=2025-01#frag", true)
	if err != nil {
		t.Fatalf("ValidateEndpoint: %v", err)
	}
	if got, want := normalizeEmbedBaseURL("openai-compatible", u), "https://gateway.example.com/v1?api-version=2025-01#frag"; got != want {
		t.Fatalf("normalizeEmbedBaseURL = %q, want %q", got, want)
	}

	// 3. Cloud OpenAI embedder with empty key fails locally with ErrMissingAPIKey and 0 HTTP calls.
	var netHits atomic.Int32
	spyRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		netHits.Add(1)
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody, Request: req}, nil
	})
	noKeyEmb, err := NewRemote(RemoteConfig{
		Provider:         "openai",
		BaseURL:          "https://embed.approved.example/v1",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		Transport:        spyRT,
		APIKeyProvider:   func(context.Context) (string, error) { return "", nil },
		Model:            ModelConfig{Name: "text-embedding-3-small", Dim: 4},
	})
	if err != nil {
		t.Fatalf("NewRemote noKey: %v", err)
	}
	if _, err := noKeyEmb.EmbedDocuments(context.Background(), []string{"hello"}); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey, got %v", err)
	}
	if netHits.Load() != 0 {
		t.Fatalf("cloud embedder without key sent %d unauthenticated HTTP requests, want 0", netHits.Load())
	}

	// 4. Pre-flight privacy check in offline mode performs 0 secret reads.
	var keyReads atomic.Int32
	offlineEmb, err := NewRemote(RemoteConfig{
		Provider:         "openai",
		AllowNonLoopback: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
		Transport:        spyRT,
		APIKeyProvider: func(context.Context) (string, error) {
			keyReads.Add(1)
			return "", nil
		},
		Model: ModelConfig{Name: "text-embedding-3-small", Dim: 4},
	})
	if err != nil {
		t.Fatalf("NewRemote offline: %v", err)
	}
	if _, err := offlineEmb.EmbedDocuments(context.Background(), []string{"hello"}); !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected privacy.ErrDenied, got %v", err)
	}
	if keyReads.Load() != 0 {
		t.Fatalf("APIKeyProvider called %d times despite offline privacy denial, want 0", keyReads.Load())
	}
}

func TestOllamaProviderHTTPTest(t *testing.T) {
	type reqWire struct {
		Model      string   `json:"model"`
		Input      []string `json:"input"`
		Dimensions int      `json:"dimensions"`
	}
	var seenBatches []reqWire
	const modelDigest = "87f26aae09c7f052de93ff98a2282f05822cc6de4af1a2a159c5bd1acbd10ec4"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ollamaTagsResponse{
				Models: []struct {
					Name   string `json:"name"`
					Model  string `json:"model"`
					Digest string `json:"digest"`
				}{{Name: "qwen3-embedding:0.6b", Model: "qwen3-embedding:0.6b", Digest: modelDigest}},
			})
			return
		}
		if r.URL.Path != "/api/embed" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req reqWire
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		seenBatches = append(seenBatches, req)

		embs := make([][]float32, len(req.Input))
		for i := range req.Input {
			v := make([]float32, 1024)
			v[0] = 3
			v[1] = 4
			v[500] = 999
			embs[i] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
	}))
	defer srv.Close()

	injected := &recordingTransport{inner: srv.Client().Transport}
	emb, err := NewRemote(RemoteConfig{
		Provider:  "ollama",
		BaseURL:   srv.URL,
		Transport: injected,
		BatchSize: 2,
		Model:     ModelConfig{Name: "qwen3-embedding:0.6b"},
	})
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	if emb.Dim() != 256 {
		t.Fatalf("Dim() = %d, want 256", emb.Dim())
	}

	docs, err := emb.EmbedDocuments(context.Background(), []string{"doc 1", "doc 2", "doc 3"})
	if err != nil {
		t.Fatalf("EmbedDocuments: %v", err)
	}
	if len(docs) != 3 {
		t.Fatalf("got %d docs, want 3", len(docs))
	}
	if injected.calls.Load() != 3 {
		t.Fatalf("expected 3 HTTP calls (1 tags + 2 embed batches), got %d", injected.calls.Load())
	}
	if !strings.Contains(emb.ModelID(), modelDigest) {
		t.Fatalf("ModelID() = %q, expected digest %q", emb.ModelID(), modelDigest)
	}
	for i, v := range docs {
		if len(v) != 256 {
			t.Fatalf("doc[%d] len = %d, want 256", i, len(v))
		}
		if math.Abs(float64(v[0])-0.6) > 1e-5 || math.Abs(float64(v[1])-0.8) > 1e-5 {
			t.Fatalf("doc[%d] first two dims = [%v, %v], want [0.6, 0.8]", i, v[0], v[1])
		}
	}

	qVec, err := emb.EmbedQuery(context.Background(), "what is RRF?")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if len(qVec) != 256 {
		t.Fatalf("query len = %d, want 256", len(qVec))
	}

	if seenBatches[0].Input[0] != "doc 1" {
		t.Fatalf("document input had unexpected prefix: %q", seenBatches[0].Input[0])
	}
	if seenBatches[0].Dimensions != 256 {
		t.Fatalf("requested dimensions = %d, want 256", seenBatches[0].Dimensions)
	}
	lastReq := seenBatches[len(seenBatches)-1]
	if !strings.HasPrefix(lastReq.Input[0], "Instruct: "+DefaultQwen3QueryInstruction+"\nQuery: ") {
		t.Fatalf("query input missing Qwen3 instruction: %q", lastReq.Input[0])
	}
}

func TestOllamaProviderErrorResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "model not found"})
	}))
	defer srv.Close()

	emb, err := NewRemote(RemoteConfig{Provider: "ollama", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = emb.EmbedQuery(context.Background(), "hello")
	if err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("expected error containing 'model not found', got %v", err)
	}
}

func TestOpenAICompatibleProviderHTTPTest(t *testing.T) {
	type reqWire struct {
		Model      string   `json:"model"`
		Input      []string `json:"input"`
		Dimensions int      `json:"dimensions"`
	}
	var seenAuth string
	var seenPath string
	var seenReq reqWire

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&seenReq); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 1, "embedding": makeUnitStub(256, 0, 1)},
				{"index": 0, "embedding": makeUnitStub(256, 3, 4)},
			},
		})
	}))
	defer srv.Close()

	emb, err := NewRemote(RemoteConfig{
		Provider:       "openai-compatible",
		BaseURL:        srv.URL + "/v1",
		APIKeyProvider: func(context.Context) (string, error) { return "test-secret", nil },
		Model:          ModelConfig{Name: "nomic-embed-text"},
	})
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	docs, err := emb.EmbedDocuments(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("EmbedDocuments: %v", err)
	}
	if seenPath != "/v1/embeddings" {
		t.Fatalf("path = %q, want /v1/embeddings", seenPath)
	}
	if seenAuth != "Bearer test-secret" {
		t.Fatalf("Authorization = %q, want Bearer test-secret", seenAuth)
	}
	if seenReq.Input[0] != "search_document: first" || seenReq.Input[1] != "search_document: second" {
		t.Fatalf("unexpected document prefixes: %v", seenReq.Input)
	}
	if seenReq.Dimensions != 256 {
		t.Fatalf("dimensions = %d, want 256", seenReq.Dimensions)
	}
	if math.Abs(float64(docs[0][0])-0.6) > 1e-5 || math.Abs(float64(docs[1][1])-1.0) > 1e-5 {
		t.Fatalf("out-of-order reassembly failed: doc0[0]=%v doc1[1]=%v", docs[0][0], docs[1][1])
	}
}

func makeUnitStub(dim int, a, b float32) []float32 {
	v := make([]float32, dim)
	v[0] = a
	v[1] = b
	return v
}

func TestModelVersionIdentityAndUpgrade(t *testing.T) {
	oaiV1, err := NewRemote(RemoteConfig{
		Provider: "openai-compatible",
		BaseURL:  "http://127.0.0.1:8080",
		Model: ModelConfig{
			Name:    "text-embedding-3-small",
			Version: "2024-01",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oaiV2, err := NewRemote(RemoteConfig{
		Provider: "openai-compatible",
		BaseURL:  "http://127.0.0.1:8080",
		Model: ModelConfig{
			Name:    "text-embedding-3-small",
			Version: "2024-06",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if oaiV1.ModelID() == oaiV2.ModelID() {
		t.Fatalf("expected distinct ModelIDs for different versions, got %q", oaiV1.ModelID())
	}
	if oaiV1.Spec().DocumentInputHash("chunk") == oaiV2.Spec().DocumentInputHash("chunk") {
		t.Fatal("expected DocumentInputHash to differ when Version changes")
	}
	if oaiV1.Spec().QueryInputHash("query") == oaiV2.Spec().QueryInputHash("query") {
		t.Fatal("expected QueryInputHash to differ when Version changes")
	}

	var currentDigest atomic.Value
	currentDigest.Store("sha256:1111aaaa")
	var useShowFallback atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			if useShowFallback.Load() {
				_ = json.NewEncoder(w).Encode(ollamaTagsResponse{})
				return
			}
			_ = json.NewEncoder(w).Encode(ollamaTagsResponse{
				Models: []struct {
					Name   string `json:"name"`
					Model  string `json:"model"`
					Digest string `json:"digest"`
				}{{Name: "qwen3-embedding:0.6b", Model: "qwen3-embedding:0.6b", Digest: currentDigest.Load().(string)}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(ollamaShowResponse{Digest: currentDigest.Load().(string)})
		case "/api/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{makeUnitStub(256, 1, 0)}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	emb1, err := NewRemote(RemoteConfig{Provider: "ollama", BaseURL: srv.URL, Model: ModelConfig{Name: "qwen3-embedding:0.6b"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emb1.EmbedQuery(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}

	currentDigest.Store("sha256:2222bbbb")
	useShowFallback.Store(true)

	emb2, err := NewRemote(RemoteConfig{Provider: "ollama", BaseURL: srv.URL, Model: ModelConfig{Name: "qwen3-embedding:0.6b"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emb2.EmbedQuery(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}

	if emb1.ModelID() == emb2.ModelID() {
		t.Fatalf("Ollama model upgrade did not change ModelID: %q", emb1.ModelID())
	}
	if emb1.Spec().Version != "sha256:1111aaaa" || emb2.Spec().Version != "sha256:2222bbbb" {
		t.Fatalf("unexpected versions: (%q, %q)", emb1.Spec().Version, emb2.Spec().Version)
	}
	if emb1.Spec().DocumentInputHash("same text") == emb2.Spec().DocumentInputHash("same text") {
		t.Fatal("DocumentInputHash must invalidate when Ollama digest upgrades")
	}

	spec, err := emb1.ResolveVersion(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if spec.ID != emb2.ModelID() {
		t.Fatalf("ResolveVersion ID = %q, want %q", spec.ID, emb2.ModelID())
	}
}

type mockEmbedRateLimiter struct {
	mu     sync.Mutex
	paused map[string]time.Duration
}

func (m *mockEmbedRateLimiter) Acquire(context.Context, string) (func(), error) {
	return func() {}, nil
}

func (m *mockEmbedRateLimiter) Pause(provider string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused == nil {
		m.paused = make(map[string]time.Duration)
	}
	m.paused[provider] = d
}

func TestRemoteEmbedderRateLimitPauseOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "9")
		http.Error(w, `{"error":{"message":"slow down"}}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()

	lim := &mockEmbedRateLimiter{}
	emb, err := NewRemote(RemoteConfig{
		Provider:    "openai-compatible",
		BaseURL:     srv.URL,
		RateLimiter: lim,
		Model:       ModelConfig{Name: "text-embedding-3-small", Dim: 256},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = emb.EmbedQuery(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected 429 error")
	}
	lim.mu.Lock()
	got := lim.paused["openai-compatible"]
	lim.mu.Unlock()
	if got != 9*time.Second {
		t.Fatalf("paused = %v, want 9s", got)
	}
}
