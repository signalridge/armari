package pubmed

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/testkit"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mustReadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseArticleSet_BilingualAndPMCMesh(t *testing.T) {
	bilingual := mustReadFixture(t, "efetch_bilingual.xml")
	articles, err := ParseArticleSet(bilingual)
	if err != nil {
		t.Fatalf("ParseArticleSet(bilingual): %v", err)
	}
	if len(articles) != 2 {
		t.Fatalf("len(articles) = %d, want 2", len(articles))
	}

	// First article: PMID 43133994
	a1 := articles[0]
	if a1.PMID() != "43133994" {
		t.Errorf("a1.PMID = %q, want 43133994", a1.PMID())
	}
	if a1.DOI() != "10.14814/phy2.71207" {
		t.Errorf("a1.DOI = %q, want 10.14814/phy2.71207", a1.DOI())
	}
	if a1.JournalTitle() != "Physiological reports" || a1.JournalAbbrev() != "Physiol Rep" {
		t.Errorf("a1 journal = (%q, %q)", a1.JournalTitle(), a1.JournalAbbrev())
	}
	if d, yr := a1.Date(); d != "2026-12" || yr == nil || *yr != 2026 {
		t.Errorf("a1.Date = (%q, %v), want (2026-12, 2026)", d, yr)
	}
	if creators := a1.Creators(); len(creators) != 9 || creators[0].ORCID != "0000-0002-9251-357X" {
		t.Errorf("a1.Creators = %+v", creators)
	}
	if kw := a1.Keywords(); len(kw) != 5 || kw[0] != "hypoxia‐inducible factor" {
		t.Errorf("a1.Keywords = %#v", kw)
	}

	// Second article: PMID 43133889 (Chinese + English bilingual abstracts + inline XML in keywords)
	a2 := articles[1]
	if a2.PMID() != "43133889" {
		t.Errorf("a2.PMID = %q, want 43133889", a2.PMID())
	}
	if a2.DOI() != "10.16250/j.32.1915.2026132" {
		t.Errorf("a2.DOI = %q", a2.DOI())
	}
	if a2.Language() != "chi" {
		t.Errorf("a2.Language = %q, want chi", a2.Language())
	}
	if !strings.Contains(a2.Abstract(), "OBJECTIVE: To investigate") {
		t.Errorf("a2.Abstract missing English structured sections: %q", a2.Abstract())
	}
	others := a2.OtherAbstracts()
	if len(others) != 1 || others[0].Language != "chi" || !strings.Contains(others[0].Text, "恶性疟原虫") {
		t.Errorf("a2.OtherAbstracts = %+v", others)
	}
	kw2 := a2.Keywords()
	if len(kw2) < 4 || kw2[1] != "Plasmodium falciparum" || !strings.Contains(kw2[3], "m6A modification") {
		t.Errorf("a2.Keywords did not preserve inline markup text: %#v", kw2)
	}

	// Third fixture: PMID 35830378 (PMCID + MeSH headings + ArticleDate)
	pmcXML := mustReadFixture(t, "efetch_pmc_mesh.xml")
	pmcArticles, err := ParseArticleSet(pmcXML)
	if err != nil {
		t.Fatalf("ParseArticleSet(pmc_mesh): %v", err)
	}
	if len(pmcArticles) != 1 {
		t.Fatalf("len(pmcArticles) = %d, want 1", len(pmcArticles))
	}
	a3 := pmcArticles[0]
	if a3.PMID() != "35830378" || a3.PMCID() != "PMC9278773" {
		t.Errorf("a3 PMID/PMCID = (%q, %q)", a3.PMID(), a3.PMCID())
	}
	if a3.PMCURL() != "https://pmc.ncbi.nlm.nih.gov/articles/PMC9278773/" {
		t.Errorf("a3.PMCURL = %q", a3.PMCURL())
	}
	if d, yr := a3.Date(); d != "2022-07-13" || yr == nil || *yr != 2022 {
		t.Errorf("a3.Date = (%q, %v), want (2022-07-13, 2022)", d, yr)
	}
	mesh := a3.MeSHTerms()
	if len(mesh) == 0 || mesh[0] != "COVID-19" {
		t.Errorf("a3.MeSHTerms = %#v", mesh)
	}
}

func TestNormalizePMIDAndMinInterval(t *testing.T) {
	if MinIntervalForAPIKey("") != DefaultMinIntervalNoKey {
		t.Errorf("no-key interval = %v, want %v", MinIntervalForAPIKey(""), DefaultMinIntervalNoKey)
	}
	if MinIntervalForAPIKey("secret-key") != DefaultMinIntervalWithKey {
		t.Errorf("key interval = %v, want %v", MinIntervalForAPIKey("secret-key"), DefaultMinIntervalWithKey)
	}
	if got, ok := NormalizePMID("PMID: 43133889"); !ok || got != "43133889" {
		t.Errorf("NormalizePMID = (%q, %v)", got, ok)
	}
	if got, ok := NormalizePMID("https://pubmed.ncbi.nlm.nih.gov/35830378/"); !ok || got != "35830378" {
		t.Errorf("NormalizePMID URL = (%q, %v)", got, ok)
	}
	if _, ok := ExtractExplicitPMID("2024"); ok {
		t.Errorf("ExtractExplicitPMID should reject bare numbers")
	}
	if got, ok := ExtractExplicitPMID("pmid:43133889"); !ok || got != "43133889" {
		t.Errorf("ExtractExplicitPMID = (%q, %v)", got, ok)
	}
}

func TestClient_APIKeyPrivacyAndRedaction(t *testing.T) {
	rp := testkit.NewReplayer(t, filepath.Join("testdata", "client_api_key.cassette.json"))
	var gotKey string
	httpc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotKey = r.URL.Query().Get("api_key")
		return rp.RoundTrip(r)
	})}

	// Offline privacy blocks all network requests.
	offlineClient := NewClient(ClientConfig{
		HTTPClient:       httpc,
		APIKey:           "super-secret-pubmed-key",
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
	})
	_, err := offlineClient.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "p1", false, []string{"35830378"})
	if !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("offline FetchByPMIDs err = %v, want ErrDenied", err)
	}
	if rp.Hits() != 0 {
		t.Fatalf("offline mode made %d HTTP requests, want 0", rp.Hits())
	}

	// Online client sends api_key and parses results.
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	onlineClient := NewClient(ClientConfig{
		HTTPClient:       httpc,
		APIKey:           "super-secret-pubmed-key",
		DisableRateLimit: true,
		Privacy:          mgr,
	})
	ids, err := onlineClient.SearchIDs(context.Background(), privacy.KindScrapeTitle, "p1", false, "anterior nares CT values", "title", 5)
	if err != nil {
		t.Fatalf("SearchIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != "35830378" || gotKey != "super-secret-pubmed-key" {
		t.Fatalf("ids=%v gotKey=%q", ids, gotKey)
	}
	articles, err := onlineClient.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "p1", false, ids)
	if err != nil || len(articles) != 1 || articles[0].PMCID() != "PMC9278773" {
		t.Fatalf("FetchByPMIDs err=%v len=%d", err, len(articles))
	}
}

func TestClient_EncodedKeyRedactionUTF8SnippetVernacularTitleAndNilReceiver(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := srv.URL
	srv.Close()

	const rawKey = "key+with/special=chars"
	encodedKey := url.QueryEscape(rawKey)
	client := NewClient(ClientConfig{
		BaseURL:          closedURL,
		APIKey:           rawKey,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	})
	_, err := client.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "p1", false, []string{"35830378"})
	if err == nil {
		t.Fatal("expected error from closed server")
	}
	if strings.Contains(err.Error(), encodedKey) || strings.Contains(err.Error(), rawKey) {
		t.Errorf("URL-encoded API key leaked in FetchByPMIDs error: %v", err)
	}

	// Non-English MEDLINE entry with empty <ArticleTitle/> and CJK <VernacularTitle>.
	vernacularXML := []byte(`<?xml version="1.0"?><PubmedArticleSet><PubmedArticle><MedlineCitation><PMID>99999999</PMID><Article><Language>jpn</Language><Journal><JournalIssue><PubDate><Year>2025</Year></PubDate></JournalIssue><Title>Nippon Igaku</Title></Journal><ArticleTitle></ArticleTitle><VernacularTitle>日本語の原題のみを持つ医学論文</VernacularTitle></Article></MedlineCitation></PubmedArticle></PubmedArticleSet>`)
	arts, err := ParseArticleSet(vernacularXML)
	if err != nil || len(arts) != 1 {
		t.Fatalf("ParseArticleSet(vernacular): len=%d err=%v", len(arts), err)
	}
	if arts[0].Title() != "日本語の原題のみを持つ医学論文" {
		t.Errorf("Title() = %q, want CJK VernacularTitle fallback", arts[0].Title())
	}

	// UTF-8 safe error snippet truncation.
	cjkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(strings.Repeat("a", 511) + "服务器错误"))
	}))
	defer cjkSrv.Close()
	cjkClient := NewClient(ClientConfig{
		BaseURL:          cjkSrv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	})
	_, cjkErr := cjkClient.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "p1", false, []string{"35830378"})
	if cjkErr == nil || !utf8.ValidString(cjkErr.Error()) {
		t.Errorf("expected valid UTF-8 error snippet, got %v", cjkErr)
	}

	// Nil receiver guards must not panic.
	var nilClient *Client
	if _, err := nilClient.SearchIDs(context.Background(), privacy.KindScrapeTitle, "p1", false, "test", "title", 5); err == nil {
		t.Errorf("nil Client.SearchIDs should return error")
	}
	if _, err := nilClient.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "p1", false, []string{"1"}); err == nil {
		t.Errorf("nil Client.FetchByPMIDs should return error")
	}
}
