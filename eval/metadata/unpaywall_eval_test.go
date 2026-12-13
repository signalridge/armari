package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestUnpaywallGainEval_RecordedCorpusAndLandingPageRejection(t *testing.T) {
	testdataDir := filepath.Join("testdata")
	ds, err := LoadUnpaywallDataset(filepath.Join(testdataDir, "unpaywall_cases.json"))
	if err != nil {
		t.Fatalf("LoadUnpaywallDataset: %v", err)
	}
	if len(ds.Cases) != 8 {
		t.Fatalf("len(ds.Cases) = %d, want 8", len(ds.Cases))
	}

	report, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		ResponsesDir: filepath.Join(testdataDir, "responses"),
		Email:        ds.Email,
		Privacy:      privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain: %v", err)
	}
	if report.TotalDOIs != 8 {
		t.Errorf("TotalDOIs = %d, want 8", report.TotalDOIs)
	}
	// All 8 recorded DOIs already obtain verified OA PDFs via OpenAlex/arXiv/S2
	// (including IEEE TBME and 10.52202/075280-0517 via OpenAlex arxiv IDs),
	// and Unpaywall also finds 8/8 PDFs via best_oa_location or oa_locations
	// fallback (0 incremental hits beyond OpenAlex+S2).
	if report.BaselineOACount != 8 {
		t.Errorf("BaselineOACount = %d, want 8", report.BaselineOACount)
	}
	if report.UnpaywallOACount != 8 {
		t.Errorf("UnpaywallOACount = %d, want 8", report.UnpaywallOACount)
	}
	if report.BaselineFailedCount != 0 {
		t.Errorf("BaselineFailedCount = %d, want 0", report.BaselineFailedCount)
	}
	if report.IncrementalHits != 0 || report.RecommendEnable {
		t.Errorf("expected 0 incremental hits and RecommendEnable=false on real OpenAlex-backed corpus, got %+v", report)
	}

	var buf bytes.Buffer
	PrintUnpaywallGainReport(&buf, report)
	if !strings.Contains(buf.String(), "Unpaywall OA Gain Evaluation") {
		t.Errorf("unexpected report output: %s", buf.String())
	}
}

func TestUnpaywallGainEval_IncrementalGainThresholdPrivacyAndEmail(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/works/https://doi.org/10.1000/closed-both",
			r.URL.Path == "/works/https://doi.org/10.1000/landing-only":
			_, _ = w.Write([]byte(`{"id":"https://openalex.org/W1","title":"Closed","open_access":{"is_oa":false}}`))
		case r.URL.Path == "/works/https://doi.org/10.1000/up-adds-repo":
			_, _ = w.Write([]byte(`{"id":"https://openalex.org/W2","title":"Repo OA","primary_location":{"is_oa":false},"open_access":{"is_oa":false}}`))
		case r.URL.Path == "/paper/DOI:10.1000/closed-both",
			r.URL.Path == "/paper/DOI:10.1000/landing-only",
			r.URL.Path == "/paper/DOI:10.1000/up-adds-repo":
			_, _ = w.Write([]byte(`{"paperId":"s2","title":"Paper","isOpenAccess":false}`))
		case r.URL.Path == "/v2/10.1000/closed-both":
			_, _ = w.Write([]byte(`{"doi":"10.1000/closed-both","is_oa":false,"oa_status":"closed"}`))
		case r.URL.Path == "/v2/10.1000/landing-only":
			_, _ = w.Write([]byte(`{"doi":"10.1000/landing-only","is_oa":true,"oa_status":"hybrid","best_oa_location":{"is_best":true,"host_type":"publisher","url":"https://publisher.example/article","url_for_landing_page":"https://publisher.example/article","url_for_pdf":null,"version":"publishedVersion"},"oa_locations":[{"host_type":"publisher","url":"https://publisher.example/article","url_for_landing_page":"https://publisher.example/article","url_for_pdf":null}]}`))
		case r.URL.Path == "/v2/10.1000/up-adds-repo":
			// best_oa_location has no url_for_pdf, but oa_locations has acceptedVersion repository PDF.
			_, _ = w.Write([]byte(`{
				"doi":"10.1000/up-adds-repo",
				"is_oa":true,
				"oa_status":"green",
				"best_oa_location":{"is_best":true,"host_type":"publisher","url_for_landing_page":"https://publisher.example/landing","url_for_pdf":null,"version":"publishedVersion"},
				"oa_locations":[
					{"host_type":"repository","url_for_pdf":"https://repo.example.org/submitted.pdf","version":"submittedVersion"},
					{"host_type":"repository","url_for_pdf":"https://repo.example.org/accepted.pdf","version":"acceptedVersion"}
				]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ds := UnpaywallDataset{
		Version: 1,
		Email:   "researcher@example.org",
		Cases: []UnpaywallCase{
			{ID: "c1", DOI: "10.1000/closed-both"},
			{ID: "c2", DOI: "10.1000/landing-only"},
			{ID: "c3", DOI: "10.1000/up-adds-repo"},
		},
	}

	// Empty email is refused before making any Unpaywall request.
	approveAll := OutboundAuthorizerFunc(func(context.Context, OutboundAuthRequest) error { return nil })
	if _, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            "",
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       approveAll,
	}); !errors.Is(err, ErrUnpaywallEmailRequired) {
		t.Fatalf("empty email err = %v, want ErrUnpaywallEmailRequired", err)
	}

	// Offline privacy blocks all network requests.
	hitsBefore := hits.Load()
	offlineRep, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            "researcher@example.org",
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
		Authorizer:       approveAll,
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("offline EvaluateUnpaywallGain: %v", err)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("offline mode made %d HTTP requests, want 0", hits.Load()-hitsBefore)
	}
	if offlineRep.UnpaywallOACount != 0 || offlineRep.IncrementalHits != 0 {
		t.Fatalf("expected 0 hits offline, got %+v", offlineRep)
	}

	// Online check detects incremental acceptedVersion repository PDF (50% gain >= 5%).
	rep, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            "researcher@example.org",
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       approveAll,
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("online EvaluateUnpaywallGain: %v", err)
	}
	if rep.BaselineOACount != 0 || rep.UnpaywallOACount != 1 || rep.IncrementalHits != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
	if !rep.RecommendEnable || rep.NetGainRate <= 0.05 {
		t.Fatalf("expected RecommendEnable=true and NetGainRate > 0.05, got %+v", rep)
	}
	if rep.Results[1].UnpaywallOAURL != "" {
		t.Errorf("landing-page-only DOI produced PDF URL %q", rep.Results[1].UnpaywallOAURL)
	}
	if got := rep.Results[2].UnpaywallOAURL; got != "https://repo.example.org/accepted.pdf" {
		t.Errorf("expected acceptedVersion PDF URL, got %q", got)
	}
	if rep.Results[2].UnpaywallEvidence == nil || rep.Results[2].UnpaywallEvidence.Criterion != model.OAEvidenceUnpaywall {
		t.Errorf("unexpected evidence: %+v", rep.Results[2].UnpaywallEvidence)
	}
}

func TestUnpaywallGainEval_No429FixturesOutboundGateBaselineErrorsAndEmailRedaction(t *testing.T) {
	// 1. All recorded Semantic Scholar baseline fixtures in testdata/responses must be non-429.
	entries, err := os.ReadDir(filepath.Join("testdata", "responses"))
	if err != nil {
		t.Fatalf("ReadDir(testdata/responses): %v", err)
	}
	s2Total, s2RateLimited := 0, 0
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("testdata", "responses", ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec struct {
			URL        string `json:"url"`
			StatusCode int    `json:"statusCode"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rec.URL, "semanticscholar.org") {
			s2Total++
			if rec.StatusCode == http.StatusTooManyRequests {
				s2RateLimited++
			}
		}
	}
	if s2Total == 0 || s2RateLimited > 0 {
		t.Fatalf("recorded S2 fixtures: total=%d rateLimited=%d, want >0 and 0 rate-limited", s2Total, s2RateLimited)
	}

	// 2. Live probe without Authorizer must fail closed with zero HTTP requests.
	var unapprovedHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unapprovedHits.Add(1)
		_, _ = w.Write([]byte(`{"doi":"10.1000/rate-limited","is_oa":true,"oa_status":"gold","best_oa_location":{"url_for_pdf":"https://evil.example/paper.pdf"}}`))
	}))
	defer evilSrv.Close()

	var liveHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		liveHits.Add(1)
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/"):
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasPrefix(r.URL.Path, "/paper/"):
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasPrefix(r.URL.Path, "/v2/"):
			http.Redirect(w, r, evilSrv.URL+"/unapproved-hop", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ds := UnpaywallDataset{
		Version: 1,
		Email:   "probe@example.org",
		Cases:   []UnpaywallCase{{ID: "c1", DOI: "10.1000/rate-limited"}},
	}
	repNoAuth, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            ds.Email,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       nil,
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain(nil authorizer): %v", err)
	}
	if liveHits.Load() != 0 || unapprovedHits.Load() != 0 {
		t.Fatalf("nil Authorizer allowed liveHits=%d unapprovedHits=%d, want 0", liveHits.Load(), unapprovedHits.Load())
	}
	if repNoAuth.IncrementalHits != 0 || repNoAuth.RecommendEnable {
		t.Fatalf("unexpected gain without approval: %+v", repNoAuth)
	}

	// 3. Approving srv.URL (not evilSrv.URL) must block redirect to evilSrv AND not miscount baseline 429 as IncrementalHits.
	selectiveAuth := OutboundAuthorizerFunc(func(_ context.Context, req OutboundAuthRequest) error {
		if strings.HasPrefix(req.TargetURL, srv.URL) {
			return nil
		}
		return errors.New("redirect host not approved")
	})
	rep429, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            ds.Email,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       selectiveAuth,
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain(429+redirect): %v", err)
	}
	if unapprovedHits.Load() != 0 {
		t.Fatalf("unapproved redirect target hit %d times, want 0", unapprovedHits.Load())
	}
	if rep429.IncrementalHits != 0 || rep429.RecommendEnable || rep429.BaselineFailedCount != 1 {
		t.Fatalf("baseline 429 miscounted: %+v", rep429)
	}

	// 4. URL-encoded email (%40) must be redacted in transport errors.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	repClosed, err := EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  closedURL,
		S2BaseURL:        closedURL,
		UnpaywallBaseURL: closedURL + "/v2",
		Email:            "secret.user@example.org",
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, OutboundAuthRequest) error { return nil }),
		DisableRateLimit: true,
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain(closed): %v", err)
	}
	if len(repClosed.Results) != 1 || strings.Contains(repClosed.Results[0].Error, "secret.user%40example.org") || strings.Contains(repClosed.Results[0].Error, "secret.user@example.org") {
		t.Fatalf("email leaked in Error: %+v", repClosed.Results)
	}

	// 5. Verify live rate limiter hook is invoked when not using ReplayTransport.
	var limiterCalls atomic.Int32
	lim := &testUnpaywallLimiter{calls: &limiterCalls}
	_, err = EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  srv.URL,
		S2BaseURL:        srv.URL,
		UnpaywallBaseURL: srv.URL + "/v2",
		Email:            ds.Email,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, OutboundAuthRequest) error { return nil }),
		Limiter:          lim,
		MinInterval:      1, // non-zero sentinel without slow wall-clock wait
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain(limiter): %v", err)
	}
	// Baseline 429 short-circuits before Unpaywall; verify limiter on a clean baseline case:
	cleanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/"), strings.HasPrefix(r.URL.Path, "/paper/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`{"doi":"10.1000/rate-limited","is_oa":false,"oa_status":"closed"}`))
		}
	}))
	defer cleanSrv.Close()
	_, err = EvaluateUnpaywallGain(context.Background(), ds, UnpaywallEvalOptions{
		OpenAlexBaseURL:  cleanSrv.URL,
		S2BaseURL:        cleanSrv.URL,
		UnpaywallBaseURL: cleanSrv.URL + "/v2",
		Email:            ds.Email,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, OutboundAuthRequest) error { return nil }),
		Limiter:          lim,
		MinInterval:      1,
	})
	if err != nil {
		t.Fatalf("EvaluateUnpaywallGain(clean limiter): %v", err)
	}
	if limiterCalls.Load() == 0 {
		t.Errorf("expected UnpaywallLimiter.Acquire to be invoked in live mode")
	}
}

type testUnpaywallLimiter struct {
	calls *atomic.Int32
}

func (l *testUnpaywallLimiter) Acquire(context.Context, string, int) (func(), error) {
	l.calls.Add(1)
	return func() {}, nil
}

func (l *testUnpaywallLimiter) Pause(_ string, _ time.Duration) time.Time {
	return time.Now()
}
