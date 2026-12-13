package graph

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type echoURLAuthorizer struct {
	seenURL string
	deny    bool
}

func (a *echoURLAuthorizer) Authorize(_ context.Context, req AuthRequest) error {
	a.seenURL = req.TargetURL
	if a.deny {
		return fmt.Errorf("%w: approve %s", ErrApprovalRequired, req.TargetURL)
	}
	return nil
}

func TestOpenAlexProvider_RedactsAPIKeyAndMailtoInErrorsAndAuthTarget(t *testing.T) {
	t.Parallel()
	const secretKey = "oa-secret-key-98765"
	const mailto = "researcher@example.org"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	// 1. Authorizer denial (the common approval-required path that flows into sched_jobs.skip_reason).
	auth := &echoURLAuthorizer{deny: true}
	p1 := NewOpenAlexProvider(ProviderConfig{
		BaseURL:    srv.URL,
		APIKeyFunc: func(context.Context) string { return secretKey },
		MailtoFunc: func(context.Context) string { return mailto },
		Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer: auth,
	})
	_, err := p1.Fetch(context.Background(), ProviderFetchRequest{
		Seed: SeedPaper{PaperID: "p1", DOI: "10.1000/test"},
	})
	if err == nil {
		t.Fatal("expected Authorize denial error")
	}
	if strings.Contains(auth.seenURL, secretKey) || strings.Contains(auth.seenURL, "api_key=") {
		t.Fatalf("Authorize received unredacted TargetURL: %q", auth.seenURL)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("Authorize error leaked OpenAlex api_key: %v", err)
	}

	// 2. Privacy transport denial (*url.Error wrapping privacy.ErrDenied).
	allowAuth := &echoURLAuthorizer{deny: false}
	p2 := NewOpenAlexProvider(ProviderConfig{
		BaseURL:    srv.URL,
		APIKeyFunc: func(context.Context) string { return secretKey },
		MailtoFunc: func(context.Context) string { return mailto },
		Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
		Authorizer: allowAuth,
	})
	_, err = p2.Fetch(context.Background(), ProviderFetchRequest{
		Seed: SeedPaper{PaperID: "p1", DOI: "10.1000/test"},
	})
	if err == nil {
		t.Fatal("expected offline privacy denial error")
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("privacy denial error leaked OpenAlex api_key: %v", err)
	}
	if strings.Contains(err.Error(), mailto) || strings.Contains(err.Error(), "researcher%40example.org") {
		t.Fatalf("privacy denial error leaked mailto: %v", err)
	}
}

func TestGraphProviderCrossOriginRedirectScrubsCredentialsAndQuerySecrets(t *testing.T) {
	t.Parallel()

	var targetQuery, targetAuth, targetAPIKey, targetCookie, targetReferer string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetQuery = r.URL.RawQuery
		targetAuth = r.Header.Get("Authorization")
		targetAPIKey = r.Header.Get("x-api-key")
		targetCookie = r.Header.Get("Cookie")
		targetReferer = r.Header.Get("Referer")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"https://openalex.org/W1","title":"Redirected Work"}`))
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/works/W1?api_key=leaked-key&mailto=user@example.org&keep=yes", http.StatusFound)
	}))
	defer originSrv.Close()

	p := newProviderHTTP("openalex", originSrv.URL, ProviderConfig{
		BaseURL:    originSrv.URL,
		Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer: &echoURLAuthorizer{deny: false},
	})
	body, status, err := p.doGet(
		context.Background(),
		ProviderFetchRequest{Seed: SeedPaper{PaperID: "p1", DOI: "10.1000/test"}},
		originSrv.URL+"/works/doi:10.1000/test?api_key=leaked-key",
		map[string]string{
			"Authorization": "Bearer secret-tok",
			"x-api-key":     "s2-secret",
			"Cookie":        "session=abc",
		},
		"leaked-key",
	)
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), "Redirected Work") {
		t.Fatalf("redirected doGet = (%d, %q, %v), want 200 with Redirected Work", status, string(body), err)
	}
	if strings.Contains(targetQuery, "api_key") || strings.Contains(targetQuery, "mailto") || !strings.Contains(targetQuery, "keep=yes") {
		t.Fatalf("cross-origin redirect query = %q, want api_key/mailto scrubbed and keep=yes preserved", targetQuery)
	}
	if targetAuth != "" || targetAPIKey != "" || targetCookie != "" || targetReferer != "" {
		t.Fatalf("cross-origin redirect leaked headers: auth=%q x-api-key=%q cookie=%q referer=%q", targetAuth, targetAPIKey, targetCookie, targetReferer)
	}
}
