package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPVisibilityCheckerGitHubAndHuggingFace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var authHeaderGot string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaderGot = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/alice/public-papers":
			_, _ = w.Write([]byte(`{"id":1,"name":"public-papers","full_name":"alice/public-papers","private":false,"visibility":"public"}`))
		case "/repos/alice/private-papers":
			_, _ = w.Write([]byte(`{"id":2,"name":"private-papers","full_name":"alice/private-papers","private":true,"visibility":"private"}`))
		case "/repos/org/internal-papers":
			_, _ = w.Write([]byte(`{"id":3,"name":"internal-papers","full_name":"org/internal-papers","private":true,"visibility":"internal"}`))
		case "/repos/alice/bad-json":
			_, _ = w.Write([]byte(`not-json`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer ghSrv.Close()

	hfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/datasets/alice/public-ds":
			_, _ = w.Write([]byte(`{"id":"alice/public-ds","private":false,"disabled":false}`))
		case "/api/datasets/alice/private-ds":
			_, _ = w.Write([]byte(`{"id":"alice/private-ds","private":true,"disabled":false}`))
		case "/api/models/alice/private-model":
			_, _ = w.Write([]byte(`{"id":"alice/private-model","private":true}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer hfSrv.Close()

	checker := &HTTPVisibilityChecker{
		Client:          ghSrv.Client(),
		GitHubAPIBase:   ghSrv.URL,
		HuggingFaceBase: hfSrv.URL,
	}

	cases := []struct {
		name  string
		url   string
		token string
		want  Visibility
	}{
		{"github public", "https://github.com/alice/public-papers.git", "", VisibilityPublic},
		{"github private", "https://github.com/alice/private-papers", "ghp_test_tok", VisibilityPrivate},
		{"github internal", "https://github.com/org/internal-papers.git", "ghp_test_tok", VisibilityPrivate},
		{"github not found -> unknown", "https://github.com/alice/missing", "", VisibilityUnknown},
		{"github bad json -> unknown", "https://github.com/alice/bad-json", "", VisibilityUnknown},
		{"hf dataset public", "https://huggingface.co/datasets/alice/public-ds", "", VisibilityPublic},
		{"hf dataset private", "https://huggingface.co/datasets/alice/private-ds.git", "hf_tok", VisibilityPrivate},
		{"hf model private", "https://huggingface.co/alice/private-model", "hf_tok", VisibilityPrivate},
		{"hf unauthorized -> unknown", "https://huggingface.co/datasets/alice/secret", "", VisibilityUnknown},
		{"self-hosted -> unknown", "https://git.example.com/alice/library.git", "", VisibilityUnknown},
		{"local file -> unknown", "file:///tmp/bare.git", "", VisibilityUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			authHeaderGot = ""
			got, err := checker.Check(ctx, tc.url, tc.token)
			if err != nil {
				t.Fatalf("Check error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Check(%q) = %s, want %s", tc.url, got, tc.want)
			}
			if tc.name == "github private" && authHeaderGot != "Bearer ghp_test_tok" {
				t.Fatalf("expected Bearer auth header, got %q", authHeaderGot)
			}
		})
	}
}

func TestHTTPVisibilityCheckerReturnsNetworkErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	checker := &HTTPVisibilityChecker{
		Client:          closedSrv.Client(),
		GitHubAPIBase:   closedURL,
		HuggingFaceBase: closedURL,
	}

	if vis, err := checker.Check(ctx, "https://github.com/alice/papers.git", "tok"); err == nil || vis != VisibilityUnknown {
		t.Fatalf("GitHub network error = (%s, %v), want (unknown, non-nil err)", vis, err)
	}
	if vis, err := checker.Check(ctx, "https://huggingface.co/datasets/alice/papers", "tok"); err == nil || vis != VisibilityUnknown {
		t.Fatalf("HuggingFace network error = (%s, %v), want (unknown, non-nil err)", vis, err)
	}
}
