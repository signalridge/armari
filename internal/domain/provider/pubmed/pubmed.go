// Package pubmed defines the shared NCBI PubMed E-utilities wire types,
// XML/JSON decoders, and privacy-checked HTTP client (spec.md §6.2).
package pubmed

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	// DefaultBaseURL is the default NCBI E-utilities base URL.
	DefaultBaseURL = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"

	// DefaultMinIntervalNoKey caps unauthenticated requests to <= 3 req/s per NCBI policy.
	DefaultMinIntervalNoKey = 350 * time.Millisecond
	// DefaultMinIntervalWithKey caps authenticated requests to <= 10 req/s per NCBI policy.
	DefaultMinIntervalWithKey = 120 * time.Millisecond

	defaultUserAgent     = "armari/0.1 (local-reference-manager)"
	defaultTimeout       = 20 * time.Second
	maxResponseBytes     = 8 * 1024 * 1024
	maxErrorSnippetBytes = 512
)

// MinIntervalForAPIKey returns the polite NCBI minimum request spacing for apiKey.
func MinIntervalForAPIKey(apiKey string) time.Duration {
	if strings.TrimSpace(apiKey) != "" {
		return DefaultMinIntervalWithKey
	}
	return DefaultMinIntervalNoKey
}

// ESearchResponse is the JSON envelope returned by NCBI esearch.fcgi.
type ESearchResponse struct {
	ESearchResult struct {
		Count    string   `json:"count"`
		RetMax   string   `json:"retmax"`
		RetStart string   `json:"retstart"`
		IDList   []string `json:"idlist"`
	} `json:"esearchresult"`
}

// ArticleSet is the root XML element returned by NCBI efetch.fcgi.
type ArticleSet struct {
	Articles []Article `xml:"PubmedArticle"`
}

// Article models a single <PubmedArticle> record from PubMed XML.
type Article struct {
	MedlineCitation MedlineCitation `xml:"MedlineCitation"`
	PubmedData      PubmedData      `xml:"PubmedData"`
}

// MedlineCitation holds the bibliographic citation payload of a PubmedArticle.
type MedlineCitation struct {
	PMID               string             `xml:"PMID"`
	Article            ArticleDetail      `xml:"Article"`
	MedlineJournalInfo MedlineJournalInfo `xml:"MedlineJournalInfo"`
	MeshHeadingList    MeshHeadingList    `xml:"MeshHeadingList"`
	KeywordLists       []KeywordList      `xml:"KeywordList"`
	OtherAbstracts     []OtherAbstract    `xml:"OtherAbstract"`
}

// ArticleDetail holds core journal, title, abstract, and author metadata.
type ArticleDetail struct {
	Language            string              `xml:"Language"`
	Journal             Journal             `xml:"Journal"`
	ArticleTitle        InnerXMLText        `xml:"ArticleTitle"`
	VernacularTitle     InnerXMLText        `xml:"VernacularTitle"`
	Pagination          Pagination          `xml:"Pagination"`
	ELocationIDs        []ELocationID       `xml:"ELocationID"`
	Abstract            Abstract            `xml:"Abstract"`
	AuthorList          AuthorList          `xml:"AuthorList"`
	PublicationTypeList PublicationTypeList `xml:"PublicationTypeList"`
	ArticleDates        []ArticleDate       `xml:"ArticleDate"`
}

// InnerXMLText captures raw inner XML for elements containing inline formatting tags.
type InnerXMLText struct {
	InnerXML string `xml:",innerxml"`
}

// Journal holds journal title and issue metadata.
type Journal struct {
	ISSN            string       `xml:"ISSN"`
	JournalIssue    JournalIssue `xml:"JournalIssue"`
	Title           string       `xml:"Title"`
	ISOAbbreviation string       `xml:"ISOAbbreviation"`
}

// JournalIssue holds volume, issue, and publication date.
type JournalIssue struct {
	Volume  string  `xml:"Volume"`
	Issue   string  `xml:"Issue"`
	PubDate PubDate `xml:"PubDate"`
}

// PubDate holds structured or Medline-formatted publication date parts.
type PubDate struct {
	Year        string `xml:"Year"`
	Month       string `xml:"Month"`
	Day         string `xml:"Day"`
	Season      string `xml:"Season"`
	MedlineDate string `xml:"MedlineDate"`
}

// ArticleDate holds electronic or print date parts at the article level.
type ArticleDate struct {
	DateType string `xml:"DateType,attr"`
	Year     string `xml:"Year"`
	Month    string `xml:"Month"`
	Day      string `xml:"Day"`
}

// Pagination holds page numbers.
type Pagination struct {
	StartPage  string `xml:"StartPage"`
	EndPage    string `xml:"EndPage"`
	MedlinePgn string `xml:"MedlinePgn"`
}

// ELocationID holds an electronic article identifier such as a DOI or PII.
type ELocationID struct {
	EIdType string `xml:"EIdType,attr"`
	ValidYN string `xml:"ValidYN,attr"`
	Value   string `xml:",chardata"`
}

// Abstract holds one or more structured or unstructured AbstractText blocks.
type Abstract struct {
	AbstractText []AbstractText `xml:"AbstractText"`
}

// AbstractText holds a single section of an abstract.
type AbstractText struct {
	Label       string `xml:"Label,attr"`
	NlmCategory string `xml:"NlmCategory,attr"`
	InnerXML    string `xml:",innerxml"`
}

// OtherAbstract holds an alternate-language abstract (e.g. Chinese publisher abstract).
type OtherAbstract struct {
	Type         string         `xml:"Type,attr"`
	Language     string         `xml:"Language,attr"`
	AbstractText []AbstractText `xml:"AbstractText"`
}

// LocalizedAbstract is a decoded alternate-language abstract entry.
type LocalizedAbstract struct {
	Language string `json:"language,omitempty"`
	Type     string `json:"type,omitempty"`
	Text     string `json:"text"`
}

// AuthorList holds article authors.
type AuthorList struct {
	Authors []Author `xml:"Author"`
}

// Author holds a personal or collective author record.
type Author struct {
	LastName       string       `xml:"LastName"`
	ForeName       string       `xml:"ForeName"`
	Initials       string       `xml:"Initials"`
	Suffix         string       `xml:"Suffix"`
	CollectiveName string       `xml:"CollectiveName"`
	Identifiers    []Identifier `xml:"Identifier"`
}

// Identifier holds an author external identifier such as ORCID.
type Identifier struct {
	Source string `xml:"Source,attr"`
	Value  string `xml:",chardata"`
}

// PublicationTypeList holds PubMed publication types.
type PublicationTypeList struct {
	Types []PublicationType `xml:"PublicationType"`
}

// PublicationType holds a single PubMed publication type entry.
type PublicationType struct {
	UI    string `xml:"UI,attr"`
	Value string `xml:",chardata"`
}

// MedlineJournalInfo holds NLM journal metadata.
type MedlineJournalInfo struct {
	Country     string `xml:"Country"`
	MedlineTA   string `xml:"MedlineTA"`
	NlmUniqueID string `xml:"NlmUniqueID"`
}

// MeshHeadingList holds MeSH descriptors assigned to an article.
type MeshHeadingList struct {
	Headings []MeshHeading `xml:"MeshHeading"`
}

// MeshHeading holds a MeSH descriptor and optional qualifiers.
type MeshHeading struct {
	DescriptorName MeshTerm   `xml:"DescriptorName"`
	QualifierNames []MeshTerm `xml:"QualifierName"`
}

// MeshTerm holds a MeSH descriptor or qualifier text.
type MeshTerm struct {
	UI           string `xml:"UI,attr"`
	MajorTopicYN string `xml:"MajorTopicYN,attr"`
	Value        string `xml:",chardata"`
}

// KeywordList holds author-supplied keywords.
type KeywordList struct {
	Owner    string    `xml:"Owner,attr"`
	Keywords []Keyword `xml:"Keyword"`
}

// Keyword holds a single keyword whose inner XML may contain inline formatting.
type Keyword struct {
	MajorTopicYN string `xml:"MajorTopicYN,attr"`
	InnerXML     string `xml:",innerxml"`
}

// PubmedData holds top-level PubMed metadata including ArticleIdList.
type PubmedData struct {
	ArticleIdList ArticleIdList `xml:"ArticleIdList"`
}

// ArticleIdList holds canonical identifiers for the article itself.
type ArticleIdList struct {
	ArticleIDs []ArticleID `xml:"ArticleId"`
}

// ArticleID holds a single typed identifier (pubmed, doi, pmc, pii).
type ArticleID struct {
	IdType string `xml:"IdType,attr"`
	Value  string `xml:",chardata"`
}

// ParseESearch decodes a PubMed esearch.fcgi JSON payload.
func ParseESearch(data []byte) (ESearchResponse, error) {
	var resp ESearchResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return ESearchResponse{}, err
	}
	return resp, nil
}

// ParseArticleSet decodes a PubMed efetch.fcgi XML payload.
func ParseArticleSet(data []byte) ([]Article, error) {
	var set ArticleSet
	if err := xml.Unmarshal(data, &set); err != nil {
		return nil, err
	}
	return set.Articles, nil
}

var (
	pmidDigitsRe   = regexp.MustCompile(`^[1-9]\d{0,11}$`)
	pmidExplicitRe = regexp.MustCompile(`(?i)^(?:https?://(?:www\.)?pubmed\.ncbi\.nlm\.nih\.gov/|pmid\s*:\s*)([1-9]\d{0,11})/?$`)
	inlineTagRe    = regexp.MustCompile(`</?(?:i|b|u|em|strong|sup|sub|span|sc|small)\b[^>]*>`)
	xmlTagRe       = regexp.MustCompile(`<[^>]+>`)
)

// NormalizePMID normalizes a bare numeric PMID, "PMID:<id>", or PubMed article URL.
func NormalizePMID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if m := pmidExplicitRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1], true
	}
	if pmidDigitsRe.MatchString(s) {
		return s, true
	}
	return "", false
}

// ExtractExplicitPMID extracts a PMID only when raw carries an explicit "pmid:"
// prefix or PubMed URL, avoiding false positives on bare numbers in titles.
func ExtractExplicitPMID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if m := pmidExplicitRe.FindStringSubmatch(s); len(m) == 2 {
		return m[1], true
	}
	return "", false
}

// BuildESearchURL builds an NCBI esearch.fcgi request URL.
func BuildESearchURL(baseURL, term, field, apiKey string, retMax int) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if retMax <= 0 {
		retMax = 5
	}
	params := url.Values{}
	params.Set("db", "pubmed")
	params.Set("term", strings.TrimSpace(term))
	if f := strings.TrimSpace(field); f != "" {
		params.Set("field", f)
	}
	params.Set("retmax", strconv.Itoa(retMax))
	params.Set("retmode", "json")
	if k := strings.TrimSpace(apiKey); k != "" {
		params.Set("api_key", k)
	}
	return fmt.Sprintf("%s/esearch.fcgi?%s", base, params.Encode())
}

// BuildEFetchURL builds an NCBI efetch.fcgi XML request URL for pmids.
func BuildEFetchURL(baseURL string, pmids []string, apiKey string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	cleaned := make([]string, 0, len(pmids))
	for _, id := range pmids {
		if norm, ok := NormalizePMID(id); ok {
			cleaned = append(cleaned, norm)
		}
	}
	params := url.Values{}
	params.Set("db", "pubmed")
	params.Set("id", strings.Join(cleaned, ","))
	params.Set("retmode", "xml")
	if k := strings.TrimSpace(apiKey); k != "" {
		params.Set("api_key", k)
	}
	return fmt.Sprintf("%s/efetch.fcgi?%s", base, params.Encode())
}

// CleanText unescapes HTML entities and collapses whitespace.
func CleanText(s string) string {
	return provider.CleanText(s)
}

// CleanMarkup strips XML/HTML tags (preserving adjacency for inline tags like
// <i> and <sup>), unescapes entities, and collapses whitespace.
func CleanMarkup(s string) string {
	if s == "" {
		return ""
	}
	s = inlineTagRe.ReplaceAllString(s, "")
	s = xmlTagRe.ReplaceAllString(s, " ")
	return CleanText(s)
}

// PMID returns the normalized PubMed identifier.
func (a Article) PMID() string {
	return strings.TrimSpace(a.MedlineCitation.PMID)
}

// Title returns the cleaned article title (falling back to VernacularTitle
// when ArticleTitle is empty) without a trailing period.
func (a Article) Title() string {
	t := CleanMarkup(a.MedlineCitation.Article.ArticleTitle.InnerXML)
	if t == "" {
		t = CleanMarkup(a.MedlineCitation.Article.VernacularTitle.InnerXML)
	}
	t = strings.TrimSuffix(t, ".")
	return strings.TrimSpace(t)
}

// Abstract returns the primary abstract text (or the first OtherAbstract when empty).
func (a Article) Abstract() string {
	if s := formatAbstractBlocks(a.MedlineCitation.Article.Abstract.AbstractText); s != "" {
		return s
	}
	for _, oa := range a.MedlineCitation.OtherAbstracts {
		if s := formatAbstractBlocks(oa.AbstractText); s != "" {
			return s
		}
	}
	return ""
}

// OtherAbstracts returns decoded alternate-language abstracts from <OtherAbstract>.
func (a Article) OtherAbstracts() []LocalizedAbstract {
	var out []LocalizedAbstract
	for _, oa := range a.MedlineCitation.OtherAbstracts {
		txt := formatAbstractBlocks(oa.AbstractText)
		if txt == "" {
			continue
		}
		out = append(out, LocalizedAbstract{
			Language: strings.TrimSpace(oa.Language),
			Type:     strings.TrimSpace(oa.Type),
			Text:     txt,
		})
	}
	return out
}

func formatAbstractBlocks(blocks []AbstractText) string {
	var parts []string
	for _, b := range blocks {
		txt := CleanMarkup(b.InnerXML)
		if txt == "" {
			continue
		}
		if label := CleanText(b.Label); label != "" {
			parts = append(parts, label+": "+txt)
		} else {
			parts = append(parts, txt)
		}
	}
	return strings.Join(parts, "\n")
}

// DOI returns the normalized DOI from PubmedData.ArticleIdList or ELocationID.
func (a Article) DOI() string {
	for _, id := range a.PubmedData.ArticleIdList.ArticleIDs {
		if strings.EqualFold(strings.TrimSpace(id.IdType), "doi") {
			if d, ok := ident.NormalizeDOI(id.Value); ok {
				return d
			}
		}
	}
	for _, el := range a.MedlineCitation.Article.ELocationIDs {
		if strings.EqualFold(strings.TrimSpace(el.EIdType), "doi") {
			if d, ok := ident.NormalizeDOI(el.Value); ok {
				return d
			}
		}
	}
	return ""
}

// PMCID returns the PubMed Central identifier (e.g. "PMC9278773") if present.
func (a Article) PMCID() string {
	for _, id := range a.PubmedData.ArticleIdList.ArticleIDs {
		if strings.EqualFold(strings.TrimSpace(id.IdType), "pmc") {
			if pmc := strings.ToUpper(strings.TrimSpace(id.Value)); strings.HasPrefix(pmc, "PMC") {
				return pmc
			}
		}
	}
	return ""
}

// PMCURL returns the canonical HTTPS PubMed Central landing URL when PMCID is present.
func (a Article) PMCURL() string {
	pmc := a.PMCID()
	if pmc == "" {
		return ""
	}
	return "https://pmc.ncbi.nlm.nih.gov/articles/" + url.PathEscape(pmc) + "/"
}

// JournalTitle returns the full journal title, falling back to MedlineTA.
func (a Article) JournalTitle() string {
	if t := CleanText(a.MedlineCitation.Article.Journal.Title); t != "" {
		return t
	}
	return CleanText(a.MedlineCitation.MedlineJournalInfo.MedlineTA)
}

// JournalAbbrev returns the ISO journal abbreviation, falling back to MedlineTA.
func (a Article) JournalAbbrev() string {
	if s := CleanText(a.MedlineCitation.Article.Journal.ISOAbbreviation); s != "" {
		return s
	}
	return CleanText(a.MedlineCitation.MedlineJournalInfo.MedlineTA)
}

// Volume returns the cleaned journal volume string.
func (a Article) Volume() string {
	return CleanText(a.MedlineCitation.Article.Journal.JournalIssue.Volume)
}

// Issue returns the cleaned journal issue string.
func (a Article) Issue() string {
	return CleanText(a.MedlineCitation.Article.Journal.JournalIssue.Issue)
}

// Pages returns MedlinePgn, or StartPage[-EndPage] when MedlinePgn is absent.
func (a Article) Pages() string {
	p := a.MedlineCitation.Article.Pagination
	if s := CleanText(p.MedlinePgn); s != "" {
		return s
	}
	sp := CleanText(p.StartPage)
	ep := CleanText(p.EndPage)
	if sp != "" && ep != "" && sp != ep {
		return sp + "-" + ep
	}
	return sp
}

// Language returns the trimmed language code.
func (a Article) Language() string {
	return strings.TrimSpace(a.MedlineCitation.Article.Language)
}

// Date returns the ISO-8601 date prefix and year, preferring PubDate and
// enriching month/day from ArticleDate when PubDate only specifies a year.
func (a Article) Date() (string, *int) {
	pd := a.MedlineCitation.Article.Journal.JournalIssue.PubDate
	dateStr, yearPtr := ParsePubDate(pd.Year, pd.Month, pd.Day, pd.MedlineDate)
	if len(dateStr) <= 4 {
		for _, ad := range a.MedlineCitation.Article.ArticleDates {
			adStr, adYear := ParsePubDate(ad.Year, ad.Month, ad.Day, "")
			if adYear != nil && (yearPtr == nil || *adYear == *yearPtr) && len(adStr) > len(dateStr) {
				return adStr, adYear
			}
		}
	}
	return dateStr, yearPtr
}

// Creators returns ordered model.Creator values from AuthorList.
func (a Article) Creators() []model.Creator {
	var out []model.Creator
	for _, au := range a.MedlineCitation.Article.AuthorList.Authors {
		var orcid string
		for _, id := range au.Identifiers {
			if strings.EqualFold(strings.TrimSpace(id.Source), "ORCID") {
				orcid = provider.CleanORCID(id.Value)
				break
			}
		}
		last := CleanText(au.LastName)
		fore := CleanText(au.ForeName)
		coll := CleanText(au.CollectiveName)
		if last == "" && fore == "" && coll == "" {
			continue
		}
		c := model.Creator{
			Family: last,
			Given:  fore,
			ORCID:  orcid,
			Role:   "author",
		}
		if last == "" && fore == "" {
			c.Literal = coll
		}
		out = append(out, c)
	}
	return out
}

// MeSHTerms returns deduplicated MeSH descriptors (with qualifiers when present).
func (a Article) MeSHTerms() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(term string) {
		term = CleanText(term)
		if term == "" || seen[term] {
			return
		}
		seen[term] = true
		out = append(out, term)
	}
	for _, h := range a.MedlineCitation.MeshHeadingList.Headings {
		desc := CleanText(h.DescriptorName.Value)
		if desc == "" {
			continue
		}
		add(desc)
		for _, q := range h.QualifierNames {
			if qv := CleanText(q.Value); qv != "" {
				add(desc + "/" + qv)
			}
		}
	}
	return out
}

// Keywords returns deduplicated author keywords from KeywordList.
func (a Article) Keywords() []string {
	seen := make(map[string]bool)
	var out []string
	for _, kl := range a.MedlineCitation.KeywordLists {
		for _, kw := range kl.Keywords {
			txt := CleanMarkup(kw.InnerXML)
			if txt == "" || seen[txt] {
				continue
			}
			seen[txt] = true
			out = append(out, txt)
		}
	}
	return out
}

// PublicationTypes returns cleaned PubMed publication type labels.
func (a Article) PublicationTypes() []string {
	var out []string
	for _, pt := range a.MedlineCitation.Article.PublicationTypeList.Types {
		if v := CleanText(pt.Value); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// PaperType maps PubMed PublicationTypes to Armari's canonical paper type and
// preprint flag.
func (a Article) PaperType() (paperType string, isPreprint bool) {
	paperType = "article"
	for _, pt := range a.PublicationTypes() {
		l := strings.ToLower(pt)
		if strings.Contains(l, "preprint") {
			return "preprint", true
		}
		if strings.Contains(l, "congress") || strings.Contains(l, "conference") {
			paperType = "conference"
		}
	}
	return paperType, false
}

var monthMap = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

// ParsePubDate parses PubMed Year/Month/Day or MedlineDate into an ISO-8601
// date prefix and year pointer.
func ParsePubDate(yearStr, monthStr, dayStr, medlineDate string) (string, *int) {
	yStr := strings.TrimSpace(yearStr)
	if yStr == "" && len(medlineDate) >= 4 {
		yStr = strings.TrimSpace(medlineDate[:4])
	}
	y, err := strconv.Atoi(yStr)
	if err != nil || y < 1800 || y > 2100 {
		return "", nil
	}
	year := y

	m := 0
	mStr := strings.ToLower(strings.TrimSpace(monthStr))
	if len(mStr) >= 3 {
		if mm, ok := monthMap[mStr[:3]]; ok {
			m = mm
		}
	}
	if m == 0 && mStr != "" {
		if mm, err := strconv.Atoi(mStr); err == nil && mm >= 1 && mm <= 12 {
			m = mm
		}
	}
	if m == 0 {
		return fmt.Sprintf("%04d", y), &year
	}

	d, _ := strconv.Atoi(strings.TrimSpace(dayStr))
	if d >= 1 && d <= 31 {
		return fmt.Sprintf("%04d-%02d-%02d", y, m, d), &year
	}
	return fmt.Sprintf("%04d-%02d", y, m), &year
}

// DoGetFunc optionally overrides HTTP transport execution (for example, to
// delegate through scrape.SourceClient retry and ScrapeError classification).
type DoGetFunc func(ctx context.Context, rawURL string, meta privacy.RequestMeta, headers map[string]string) ([]byte, error)

// ClientConfig configures a shared PubMed E-utilities HTTP client.
type ClientConfig struct {
	BaseURL          string
	APIKey           string
	MinInterval      time.Duration
	DisableRateLimit bool
	Timeout          time.Duration
	HTTPClient       *http.Client
	Privacy          privacy.Checker
	DoGet            DoGetFunc
}

// HTTPError describes a non-2xx HTTP response from NCBI E-utilities.
type HTTPError struct {
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

// Error implements error.
func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("pubmed: HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("pubmed: HTTP %d", e.StatusCode)
}

// Client performs privacy-checked, rate-limited NCBI E-utilities requests.
type Client struct {
	baseURL     string
	apiKey      string
	minInterval time.Duration
	httpClient  *http.Client
	doGetHook   DoGetFunc

	mu          sync.Mutex
	nextAllowed time.Time
}

// NewClient constructs a PubMed Client whose transport is always wrapped with
// privacy.RoundTripper (defaulting to ModeOffline fail-closed if Privacy is nil).
func NewClient(cfg ClientConfig) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	baseHTTP := cfg.HTTPClient
	if baseHTTP == nil {
		baseHTTP = &http.Client{Timeout: timeout}
	} else {
		cp := *baseHTTP
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		baseHTTP = &cp
	}
	checker := cfg.Privacy
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	minInterval := cfg.MinInterval
	if minInterval == 0 {
		minInterval = MinIntervalForAPIKey(apiKey)
	}
	if cfg.DisableRateLimit {
		minInterval = 0
	}
	return &Client{
		baseURL:     baseURL,
		apiKey:      apiKey,
		minInterval: minInterval,
		httpClient:  privacy.WrapClient(baseHTTP, checker),
		doGetHook:   cfg.DoGet,
	}
}

// SearchIDs executes esearch.fcgi and returns matching PMIDs.
func (c *Client) SearchIDs(ctx context.Context, kind privacy.RequestKind, paperID string, private bool, term, field string, limit int) ([]string, error) {
	if c == nil {
		return nil, errors.New("pubmed: client is nil")
	}
	if strings.TrimSpace(term) == "" {
		return nil, errors.New("pubmed: search term is required")
	}
	reqURL := BuildESearchURL(c.baseURL, term, field, c.apiKey, limit)
	body, err := c.doGet(ctx, reqURL, privacy.RequestMeta{
		Kind:    kind,
		PaperID: paperID,
		Private: private,
		Source:  model.DiscoverSourcePubMed,
	}, map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	resp, err := ParseESearch(body)
	if err != nil {
		return nil, fmt.Errorf("pubmed: decode esearch JSON: %w", err)
	}
	return resp.ESearchResult.IDList, nil
}

// FetchByPMIDs executes efetch.fcgi and returns decoded PubMed articles.
func (c *Client) FetchByPMIDs(ctx context.Context, kind privacy.RequestKind, paperID string, private bool, pmids []string) ([]Article, error) {
	if c == nil {
		return nil, errors.New("pubmed: client is nil")
	}
	cleaned := make([]string, 0, len(pmids))
	for _, id := range pmids {
		if norm, ok := NormalizePMID(id); ok {
			cleaned = append(cleaned, norm)
		}
	}
	if len(cleaned) == 0 {
		return nil, errors.New("pubmed: at least one valid PMID is required")
	}
	reqURL := BuildEFetchURL(c.baseURL, cleaned, c.apiKey)
	body, err := c.doGet(ctx, reqURL, privacy.RequestMeta{
		Kind:    kind,
		PaperID: paperID,
		Private: private,
		Source:  model.DiscoverSourcePubMed,
	}, nil)
	if err != nil {
		return nil, err
	}
	articles, err := ParseArticleSet(body)
	if err != nil {
		return nil, fmt.Errorf("pubmed: decode efetch XML: %w", err)
	}
	return articles, nil
}

func (c *Client) doGet(ctx context.Context, rawURL string, meta privacy.RequestMeta, headers map[string]string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.doGetHook != nil {
		body, err := c.doGetHook(ctx, rawURL, meta, headers)
		if err != nil {
			return nil, c.redactError(err)
		}
		return body, nil
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	reqCtx := privacy.WithRequestMeta(ctx, meta)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, c.redactError(fmt.Errorf("pubmed: build request: %w", err))
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, c.redactError(err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	resp.Body.Close()
	if readErr != nil {
		return nil, c.redactError(readErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}
	snippet := pathutil.TruncateUTF8(strings.TrimSpace(string(body)), maxErrorSnippetBytes)
	snippet = RedactSecret(snippet, c.apiKey)
	return nil, &HTTPError{
		StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		Message:    snippet,
	}
}

// RedactSecret replaces raw and URL-escaped forms of secret in s.
func RedactSecret(s, secret string) string {
	if s == "" || secret == "" {
		return s
	}
	out := strings.ReplaceAll(s, secret, "[redacted]")
	if enc := url.QueryEscape(secret); enc != secret {
		out = strings.ReplaceAll(out, enc, "[redacted]")
	}
	if penc := url.PathEscape(secret); penc != secret {
		out = strings.ReplaceAll(out, penc, "[redacted]")
	}
	return out
}

// RedactError removes raw and URL-encoded forms of secret from err (including
// URLs inside *url.Error) while preserving privacy.ErrDenied, context.Canceled,
// and context.DeadlineExceeded error chains.
func RedactError(err error, secret string) error {
	if err == nil || strings.TrimSpace(secret) == "" {
		return err
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		redURL := RedactSecret(ue.URL, secret)
		redInner := RedactError(ue.Err, secret)
		if redURL != ue.URL || redInner != ue.Err {
			cp := *ue
			cp.URL = redURL
			cp.Err = redInner
			return &cp
		}
		return err
	}
	msg := err.Error()
	redacted := RedactSecret(msg, secret)
	if redacted == msg {
		return err
	}
	if errors.Is(err, privacy.ErrDenied) {
		return fmt.Errorf("%s: %w", redacted, privacy.ErrDenied)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", redacted, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", redacted, context.DeadlineExceeded)
	}
	return errors.New(redacted)
}

func (c *Client) redactError(err error) error {
	return RedactError(err, c.apiKey)
}

func (c *Client) waitRateLimit(ctx context.Context) error {
	if c.minInterval <= 0 {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	var wait time.Duration
	if !c.nextAllowed.IsZero() && c.nextAllowed.After(now) {
		wait = c.nextAllowed.Sub(now)
		c.nextAllowed = c.nextAllowed.Add(c.minInterval)
	} else {
		c.nextAllowed = now.Add(c.minInterval)
	}
	c.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRetryAfter(val string) time.Duration {
	return retryafter.Parse(val, time.Now())
}
