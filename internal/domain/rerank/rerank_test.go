package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func loadCassette(t *testing.T, name string) (http.RoundTripper, *http.Header) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cassettes", name))
	if err != nil {
		t.Fatalf("read cassette %s: %v", name, err)
	}
	var cf struct {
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
	if err := json.Unmarshal(raw, &cf); err != nil {
		t.Fatalf("unmarshal cassette: %v", err)
	}
	var gotHdr http.Header
	idx := 0
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if idx >= len(cf.Interactions) {
			return nil, errors.New("cassette exhausted")
		}
		inter := cf.Interactions[idx]
		idx++
		gotHdr = req.Header.Clone()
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
	}), &gotHdr
}

func TestRerankProvidersCassettesAndGovernance(t *testing.T) {
	t.Parallel()

	t.Run("cohere_privacy_and_redacted_logging", func(t *testing.T) {
		rt, hdr := loadCassette(t, "cohere_rerank.json")
		pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
		privMgr := privacy.NewManager(pol)

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		client, err := NewClient(Config{
			Provider:         "cohere",
			Model:            "rerank-v3.5",
			AllowNonLoopback: true,
			Privacy:          privMgr,
			Logger:           logger,
			Transport:        rt,
			APIKeyProvider:   func(context.Context) (string, error) { return "co-secret-key-999", nil },
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if client.ModelID() != "cohere:rerank-v3.5" || client.IsLoopback() {
			t.Fatalf("ModelID=%q loopback=%v", client.ModelID(), client.IsLoopback())
		}

		// Unapproved non-loopback -> blocked.
		if _, err := client.Rerank(context.Background(), "transformers", []string{"doc A", "doc B"}, 2); !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
			t.Fatalf("expected ErrNonLoopbackUnconfirmed, got %v", err)
		}

		// Approve for KindRerank -> succeeds.
		_ = pol.ConfirmNonLoopback(privacy.KindRerank, "https://api.cohere.com")
		privMgr.SetPolicy(pol)
		ranked, err := client.Rerank(context.Background(), "transformers", []string{"doc A", "doc B"}, 2)
		if err != nil {
			t.Fatalf("Rerank: %v", err)
		}
		if len(ranked) != 2 || ranked[0].Index != 1 || ranked[0].RelevanceScore <= ranked[1].RelevanceScore {
			t.Fatalf("unexpected ranking: %+v", ranked)
		}
		if hdr.Get("Authorization") != "Bearer co-secret-key-999" {
			t.Fatalf("missing Authorization header")
		}
		if strings.Contains(logBuf.String(), "co-secret-key-999") {
			t.Fatalf("logs leaked rerank API key: %s", logBuf.String())
		}
	})

	t.Run("siliconflow_top_n", func(t *testing.T) {
		rt, _ := loadCassette(t, "siliconflow_rerank.json")
		client, err := NewClient(Config{
			Provider:         "siliconflow",
			Model:            "BAAI/bge-reranker-v2-m3",
			TopN:             2,
			AllowNonLoopback: true,
			Transport:        rt,
			APIKeyProvider:   func(context.Context) (string, error) { return "sf-key", nil },
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		ranked, err := client.Rerank(context.Background(), "attention", []string{"a", "b", "c"}, 0)
		if err != nil {
			t.Fatalf("Rerank: %v", err)
		}
		if len(ranked) != 2 || ranked[0].Index != 2 {
			t.Fatalf("unexpected ranking: %+v", ranked)
		}
	})

	t.Run("loopback_enforcement", func(t *testing.T) {
		if _, err := NewClient(Config{
			Provider:       "cohere",
			Model:          "rerank-v3.5",
			APIKeyProvider: func(context.Context) (string, error) { return "k", nil },
		}); !errors.Is(err, ErrNonLoopbackEndpoint) {
			t.Fatalf("err = %v, want ErrNonLoopbackEndpoint", err)
		}
		if _, err := ValidateEndpoint("http://rerank.example.com/v1", true); !errors.Is(err, ErrInvalidEndpoint) {
			t.Fatalf("expected cleartext non-loopback rejected, got %v", err)
		}
	})

	t.Run("regression_redirect_ssrf_query_and_preflight_privacy", func(t *testing.T) {
		var loopbackHits int
		localTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			loopbackHits++
			w.WriteHeader(http.StatusOK)
		}))
		defer localTarget.Close()

		pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
		_ = pol.ConfirmNonLoopback(privacy.KindRerank, "https://rerank.approved.example")
		privMgr := privacy.NewManager(pol)

		redirectRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "rerank.approved.example" {
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     http.Header{"Location": []string{localTarget.URL + "/internal"}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(req)
		})
		client, err := NewClient(Config{
			Provider:         "cohere",
			BaseURL:          "https://rerank.approved.example",
			Model:            "rerank-v3.5",
			AllowNonLoopback: true,
			Privacy:          privMgr,
			Transport:        redirectRT,
			APIKeyProvider:   func(context.Context) (string, error) { return "co-ok", nil },
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if _, err := client.Rerank(context.Background(), "query", []string{"doc"}, 1); err == nil {
			t.Fatalf("expected SSRF redirect to loopback to be blocked")
		}
		if loopbackHits != 0 {
			t.Fatalf("rerank SSRF regression: remote endpoint redirected POST to loopback (%d hits)", loopbackHits)
		}

		// BaseURL normalization preserves query string.
		u, err := ValidateEndpoint("https://rerank.example.com?api-version=2025-01#frag", true)
		if err != nil {
			t.Fatalf("ValidateEndpoint: %v", err)
		}
		if got, want := normalizeBaseURL("rerank-compatible", u), "https://rerank.example.com/v1?api-version=2025-01#frag"; got != want {
			t.Fatalf("normalizeBaseURL = %q, want %q", got, want)
		}

		// Pre-flight privacy check runs BEFORE reading secrets.
		var secretReads int
		offlineClient, err := NewClient(Config{
			Provider:         "cohere",
			Model:            "rerank-v3.5",
			AllowNonLoopback: true,
			Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
			APIKeyProvider: func(context.Context) (string, error) {
				secretReads++
				return "", errors.New("should not be read")
			},
		})
		if err != nil {
			t.Fatalf("NewClient offline: %v", err)
		}
		if _, err := offlineClient.Rerank(context.Background(), "query", []string{"doc"}, 1); !errors.Is(err, privacy.ErrDenied) {
			t.Fatalf("expected privacy.ErrDenied, got %v", err)
		}
		if secretReads != 0 {
			t.Fatalf("APIKeyProvider called %d times despite offline privacy denial, want 0", secretReads)
		}
	})

	t.Run("approved_cross_origin_https_redirect_allowed_with_stripped_auth", func(t *testing.T) {
		redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://rerank-cdn.example.com"+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		defer redirSrv.Close()

		var targetAuth string
		allowRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "rerank-cdn.example.com" && req.URL.Scheme == "https" {
				targetAuth = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"results":[{"index":0,"relevance_score":0.9}]}`)),
					Request:    req,
				}, nil
			}
			return http.DefaultTransport.RoundTrip(req)
		})

		pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
		_ = pol.ConfirmNonLoopback(privacy.KindRerank, "https://rerank-cdn.example.com")
		privMgr := privacy.NewManager(pol)

		client, err := NewClient(Config{
			Provider:         "rerank-compatible",
			BaseURL:          redirSrv.URL,
			Model:            "bge-reranker",
			AllowNonLoopback: true,
			Privacy:          privMgr,
			Transport:        allowRT,
			APIKeyProvider:   func(context.Context) (string, error) { return "rerank-secret", nil },
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		ranked, err := client.Rerank(context.Background(), "query", []string{"doc"}, 1)
		if err != nil {
			t.Fatalf("expected approved https redirect to succeed, got %v", err)
		}
		if len(ranked) != 1 || ranked[0].Index != 0 {
			t.Fatalf("unexpected ranking: %+v", ranked)
		}
		if targetAuth != "" {
			t.Fatalf("expected Authorization header stripped on cross-origin redirect, got %q", targetAuth)
		}
	})
}
