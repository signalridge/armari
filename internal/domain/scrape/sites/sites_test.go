package sites

import (
	"context"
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
	"github.com/signalridge/armari/internal/domain/scrape"
)

func loadSiteFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read site fixture %s: %v", name, err)
	}
	return string(b)
}

func TestSiteRegistry_DataDrivenSpecsAndHostMatch(t *testing.T) {
	reg := DefaultSiteRegistry()
	sites := reg.ListSites()
	if len(sites) < 16 {
		t.Fatalf("expected at least 16 data-driven site specs + generic, got %d", len(sites))
	}

	cases := []struct {
		rawURL string
		wantID string
	}{
		{"https://ieeexplore.ieee.org/document/7780459", "ieee"},
		{"https://dl.acm.org/doi/10.1145/1327452.1327492", "acm"},
		{"https://link.springer.com/article/10.1007/s11263-024-02164-x", "springer"},
		{"https://www.nature.com/articles/nature14539", "nature"},
		{"https://aclanthology.org/N19-1423/", "acl"},
		{"https://arxiv.org/abs/1706.03762", "arxiv"},
		{"https://proceedings.mlr.press/v97/tan19a.html", "pmlr"},
		{"https://proceedings.neurips.cc/paper/2017/hash/3f5ee243547dee91fbd053c1c4a845aa-Abstract.html", "neurips"},
		{"https://openaccess.thecvf.com/content_cvpr_2016/html/He_Deep_Residual_Learning_CVPR_2016_paper.html", "cvf"},
		{"https://www.jmlr.org/papers/v15/srivastava14a.html", "jmlr"},
		{"https://openreview.net/forum?id=nZeVKeeFYf9", "openreview"},
		{"https://unknown-journal.example.org/paper/1", "generic"},
	}
	for _, tc := range cases {
		spec, ok := reg.MatchURL(tc.rawURL)
		if !ok || spec.ID != tc.wantID {
			t.Fatalf("MatchURL(%q) = (%q, %v), want %q", tc.rawURL, spec.ID, ok, tc.wantID)
		}
	}
}

func TestSiteRegistry_ParseRealCaptures(t *testing.T) {
	reg := DefaultSiteRegistry()

	cases := []struct {
		name         string
		fixture      string
		pageURL      string
		wantAdapter  string
		wantType     string
		wantTitleSub string
		wantDOI      string
		wantArXiv    string
		wantOA       string
	}{
		{
			name:         "arxiv real capture",
			fixture:      "arxiv_abs.html",
			pageURL:      "https://arxiv.org/abs/1706.03762",
			wantAdapter:  "arxiv",
			wantType:     "preprint",
			wantTitleSub: "Attention Is All You Need",
			wantArXiv:    "1706.03762",
			wantOA:       "https://arxiv.org/pdf/1706.03762",
		},
		{
			name:         "acl anthology real capture",
			fixture:      "acl_anthology.html",
			pageURL:      "https://aclanthology.org/N19-1423/",
			wantAdapter:  "acl",
			wantType:     "conference",
			wantTitleSub: "BERT",
			wantDOI:      "10.18653/v1/n19-1423",
			wantOA:       "https://aclanthology.org/N19-1423.pdf",
		},
		{
			name:         "pmlr real capture",
			fixture:      "pmlr.html",
			pageURL:      "https://proceedings.mlr.press/v97/tan19a.html",
			wantAdapter:  "pmlr",
			wantType:     "conference",
			wantTitleSub: "EfficientNet",
		},
		{
			name:         "neurips real capture",
			fixture:      "neurips.html",
			pageURL:      "https://proceedings.neurips.cc/paper/2017/hash/3f5ee243547dee91fbd053c1c4a845aa-Abstract.html",
			wantAdapter:  "neurips",
			wantType:     "article",
			wantTitleSub: "Attention is All you Need",
			wantOA:       "https://proceedings.neurips.cc/paper_files/paper/2017/file/3f5ee243547dee91fbd053c1c4a845aa-Paper.pdf",
		},
		{
			name:         "cvf real capture",
			fixture:      "cvf.html",
			pageURL:      "https://openaccess.thecvf.com/content_cvpr_2016/html/He_Deep_Residual_Learning_CVPR_2016_paper.html",
			wantAdapter:  "cvf",
			wantType:     "conference",
			wantTitleSub: "Deep Residual Learning for Image Recognition",
		},
		{
			name:         "jmlr real capture",
			fixture:      "jmlr.html",
			pageURL:      "https://www.jmlr.org/papers/v15/srivastava14a.html",
			wantAdapter:  "jmlr",
			wantType:     "article",
			wantTitleSub: "Dropout",
		},
		{
			name:         "nature real capture closed access",
			fixture:      "nature.html",
			pageURL:      "https://www.nature.com/articles/nature14539",
			wantAdapter:  "nature",
			wantType:     "article",
			wantTitleSub: "Deep learning",
			wantDOI:      "10.1038/nature14539",
		},
		{
			name:         "springer real capture closed access",
			fixture:      "springer_link.html",
			pageURL:      "https://link.springer.com/article/10.1007/s11263-024-02164-x",
			wantAdapter:  "springer",
			wantType:     "article",
			wantTitleSub: "UPR-Net",
			wantDOI:      "10.1007/s11263-024-02164-x",
		},
		{
			name:         "generic usenix highwire real capture",
			fixture:      "generic_highwire.html",
			pageURL:      "https://www.usenix.org/conference/osdi16/technical-sessions/presentation/abadi",
			wantAdapter:  "generic",
			wantType:     "conference",
			wantTitleSub: "TensorFlow",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := loadSiteFixture(t, tc.fixture)
			res, err := reg.ParseHTML(tc.pageURL, doc)
			if err != nil {
				t.Fatalf("ParseHTML(%s): %v", tc.fixture, err)
			}
			if res.Adapter != tc.wantAdapter {
				t.Fatalf("adapter = %q, want %q", res.Adapter, tc.wantAdapter)
			}
			if res.AllowManualEntry {
				t.Fatalf("expected structured scholarly metadata without AllowManualEntry fallback, warnings=%v", res.Warnings)
			}
			if !strings.Contains(res.Patch.Title, tc.wantTitleSub) {
				t.Fatalf("title = %q, want substring %q", res.Patch.Title, tc.wantTitleSub)
			}
			if tc.wantType != "" && res.Patch.Type != tc.wantType {
				t.Fatalf("type = %q, want %q", res.Patch.Type, tc.wantType)
			}
			if tc.wantDOI != "" && res.Patch.DOI != tc.wantDOI {
				t.Fatalf("doi = %q, want %q", res.Patch.DOI, tc.wantDOI)
			}
			if tc.wantArXiv != "" && res.Patch.ArXivID != tc.wantArXiv {
				t.Fatalf("arxivId = %q, want %q", res.Patch.ArXivID, tc.wantArXiv)
			}
			if tc.wantOA != "" {
				if res.Patch.OpenAccessPDFURL != tc.wantOA || res.Patch.OpenAccessEvidence == nil {
					t.Fatalf("expected OA URL %q with evidence, got url=%q ev=%+v", tc.wantOA, res.Patch.OpenAccessPDFURL, res.Patch.OpenAccessEvidence)
				}
			} else if res.Adapter == "nature" || res.Adapter == "springer" {
				if res.Patch.OpenAccessPDFURL != "" || res.Patch.OpenAccessEvidence != nil {
					t.Fatalf("closed-access publisher %q must not falsely attribute OA PDF: %+v", res.Adapter, res.Patch.OpenAccessEvidence)
				}
			}
			if len(res.Patch.Creators) == 0 {
				t.Fatalf("expected creators parsed from real capture %s", tc.fixture)
			}
		})
	}
}

func TestSiteRegistry_ParserEdgeCasesAndAntiBot(t *testing.T) {
	reg := DefaultSiteRegistry()

	t.Run("anti-bot captures fail with needs_user", func(t *testing.T) {
		for _, fixture := range []string{"antibot_challenge.html", "antibot_openreview.html", "antibot_cloudflare.html"} {
			doc := loadSiteFixture(t, fixture)
			_, err := reg.ParseHTML("https://openreview.net/forum?id=test", doc)
			if !errors.Is(err, ErrAntiBotChallenge) || scrape.ErrorClass(err) != model.ErrNeedsUser {
				t.Fatalf("%s: expected ErrAntiBotChallenge / needs_user, got %v (class=%q)", fixture, err, scrape.ErrorClass(err))
			}
		}
	})

	t.Run("login wall does not adopt sign-in title", func(t *testing.T) {
		loginHTML := `<!doctype html><html><head><title>Sign in to Publisher Portal</title></head><body><h1>Sign in</h1><form><input type="password" name="pw"/></form></body></html>`
		_, err := reg.ParseHTML("https://ieeexplore.ieee.org/document/123", loginHTML)
		if !errors.Is(err, ErrAntiBotChallenge) || scrape.ErrorClass(err) != model.ErrNeedsUser {
			t.Fatalf("expected ErrAntiBotChallenge for login wall, got %v", err)
		}
	})

	t.Run("non-scholarly HTML with plain title sets AllowManualEntry", func(t *testing.T) {
		plainHTML := `<!doctype html><html><head><title>Example Department Home</title></head><body><p>Welcome.</p></body></html>`
		res, err := reg.ParseHTML("https://example.org/post", plainHTML)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.AllowManualEntry || len(res.Warnings) == 0 {
			t.Fatalf("expected AllowManualEntry=true and warning for non-scholarly page, got %+v", res)
		}
	})

	t.Run("paper discussing CAPTCHAs and Turnstile in abstract is NOT blocked", func(t *testing.T) {
		secPaper := `<!doctype html><html><head>
			<meta name="citation_title" content="Usability Analysis of Anti-Bot Challenges"/>
			<meta name="citation_author" content="Researcher, Alice"/>
			<meta name="citation_doi" content="10.1145/3442188.3445999"/>
			<meta name="citation_journal_title" content="Communications of the ACM"/>
			<meta name="citation_volume" content="67"/>
			<meta name="citation_abstract" content="We study challenges.cloudflare.com/turnstile and Verify you are human prompts on mobile browsers."/>
		</head><body></body></html>`
		res, err := reg.ParseHTML("https://dl.acm.org/doi/10.1145/3442188.3445999", secPaper)
		if err != nil {
			t.Fatalf("security paper mentioning turnstile must not false-positive as anti-bot: %v", err)
		}
		if res.Patch.Title != "Usability Analysis of Anti-Bot Challenges" {
			t.Fatalf("unexpected title: %q", res.Patch.Title)
		}
		if res.Patch.Type != "article" {
			t.Fatalf("ACM journal article misclassified as %q, want article", res.Patch.Type)
		}
	})

	t.Run("ieee embedded JSON and openreview next data and deterministic sciencedirect JSON", func(t *testing.T) {
		ieeeDoc := `<html><head><title>ResNet</title></head><body><script>xplGlobal.document.metadata={"title":"Deep Residual Learning","publicationTitle":"CVPR","publicationYear":"2016","startPage":"770","endPage":"778","doi":"10.1109/CVPR.2016.90","isConference":true,"authors":[{"firstName":"Kaiming","lastName":"He"}]};</script></body></html>`
		rIEEE, err := reg.ParseHTML("https://ieeexplore.ieee.org/document/7780459", ieeeDoc)
		if err != nil || rIEEE.Patch.Title != "Deep Residual Learning" || rIEEE.Patch.Type != "conference" || rIEEE.Patch.OpenAccessPDFURL != "" {
			t.Fatalf("unexpected ieee embedded parse: %+v err=%v", rIEEE, err)
		}

		sdDoc := `<html><head><meta name="citation_title" content="SD Paper"/></head><body><script type="application/json" data-other="1">{"z":{"abstract":"wrong script without marker"}}</script><script type="application/json" data-iso-key="_0">{"a":{"abstract":"First deterministic abstract"},"b":{"abstract":"Second"}}</script></body></html>`
		rSD, err := reg.ParseHTML("https://www.sciencedirect.com/science/article/pii/S0001", sdDoc)
		if err != nil || rSD.Patch.Title != "SD Paper" {
			t.Fatalf("unexpected sd parse: %+v err=%v", rSD, err)
		}
	})
}

func TestSiteRegistry_FetchSitePrivacyAndRetryAfter(t *testing.T) {
	var hits atomic.Int32
	var return429 atomic.Bool
	doc := loadSiteFixture(t, "acl_anthology.html")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/forbidden" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if return429.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(doc))
	}))
	defer srv.Close()

	offlineMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	regOffline := NewSiteRegistry(nil, SiteRegistryConfig{
		Privacy:    offlineMgr,
		HTTPClient: srv.Client(),
	})
	if _, err := regOffline.FetchSite(context.Background(), srv.URL+"/N19-1423", SiteFetchOptions{}); !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected privacy.ErrDenied in offline mode, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("offline mode made %d HTTP requests", hits.Load())
	}

	// identifiers_only allows URL fetch (KindScrapeIdentifier) for non-private papers.
	idOnlyMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	regIDOnly := NewSiteRegistry(nil, SiteRegistryConfig{
		Privacy:    idOnlyMgr,
		HTTPClient: srv.Client(),
		MinIntervalOverride: func(string) time.Duration {
			return 0
		},
	})
	if _, err := regIDOnly.FetchSite(context.Background(), srv.URL+"/N19-1423", SiteFetchOptions{}); err != nil {
		t.Fatalf("identifiers_only should allow URL fetch, got %v", err)
	}

	onlineMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	regOnline := NewSiteRegistry(nil, SiteRegistryConfig{
		Privacy:    onlineMgr,
		HTTPClient: srv.Client(),
		MinIntervalOverride: func(string) time.Duration {
			return 1 * time.Millisecond
		},
	})
	if _, err := regOnline.FetchSite(context.Background(), srv.URL+"/N19-1423", SiteFetchOptions{Private: true}); !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected privacy.ErrDenied for private paper, got %v", err)
	}

	res, err := regOnline.FetchSite(context.Background(), srv.URL+"/N19-1423", SiteFetchOptions{})
	if err != nil {
		t.Fatalf("FetchSite online: %v", err)
	}
	if res.Patch.Title == "" {
		t.Fatal("expected parsed title from FetchSite")
	}

	if _, err := regOnline.FetchSite(context.Background(), srv.URL+"/forbidden", SiteFetchOptions{}); err == nil || scrape.ErrorClass(err) != model.ErrNeedsUser {
		t.Fatalf("expected needs_user error on HTTP 403, got %v", err)
	}

	// HTTP 429 Retry-After must advance shared limiter cooldown so subsequent call blocks in limiter without firing HTTP.
	return429.Store(true)
	hitsBefore429 := hits.Load()
	_, err429 := regOnline.FetchSite(context.Background(), srv.URL+"/rate", SiteFetchOptions{})
	var se *ScrapeError
	if !errors.As(err429, &se) || se.RetryAfter != 60*time.Second {
		t.Fatalf("expected 60s RetryAfter ScrapeError, got %v", err429)
	}
	hitsAfter429 := hits.Load()
	if hitsAfter429 != hitsBefore429+1 {
		t.Fatalf("expected exactly 1 HTTP hit for 429, got %d", hitsAfter429-hitsBefore429)
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, errCooldown := regOnline.FetchSite(shortCtx, srv.URL+"/rate", SiteFetchOptions{})
	if !errors.Is(errCooldown, context.DeadlineExceeded) {
		t.Fatalf("expected second FetchSite to block on Retry-After cooldown until ctx timeout, got %v", errCooldown)
	}
	if hits.Load() != hitsAfter429 {
		t.Fatalf("Retry-After cooldown violated: expected 0 upstream hits during cooldown, got %d", hits.Load()-hitsAfter429)
	}
}
