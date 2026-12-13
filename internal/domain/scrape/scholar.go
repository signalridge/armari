package scrape

import (
	"context"
	"net/url"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/provider"
)

// DefaultScholarSearchBaseURL is the user-browser Google Scholar search URL (M-P-05, spec.md §6.2).
const DefaultScholarSearchBaseURL = "https://scholar.google.com/scholar"

// ScholarDisclosureKey is the i18n catalog key in locales/*.json for ScholarDisclosure.
const ScholarDisclosureKey = "scholarDisclosure"

var scholarOriginURL = func() *url.URL {
	u, _ := url.Parse(DefaultScholarSearchBaseURL)
	return u
}()

// ScholarSearchRequest requests a privacy-checked Google Scholar browser search entry (M-P-05).
type ScholarSearchRequest struct {
	PaperID   string
	Private   bool
	Title     string
	Confirmed bool
}

// ScholarSearchPlan describes the pre-flight disclosure prompt or confirmed browser URL.
type ScholarSearchPlan struct {
	Title                string `json:"title"`
	URL                  string `json:"url,omitempty"`
	Disclosure           string `json:"disclosure"`
	DisclosureKey        string `json:"disclosureKey,omitempty"`
	RequiresConfirmation bool   `json:"requiresConfirmation"`
	Confirmed            bool   `json:"confirmed"`
}

// ScholarDisclosure returns the canonical English fallback notice required before
// sending a paper title to Google Scholar in the user's browser (spec.md §6.2, §13.3).
// UI clients should localize via ScholarDisclosureKey ("scholarDisclosure") in locales/*.json.
func ScholarDisclosure() string {
	return "Armari will open Google Scholar in your browser and send the paper title to Google (scholar.google.com). Confirm to continue."
}

// BuildScholarSearchURL builds the https://scholar.google.com/scholar?q=... search URL
// from a cleaned paper title without making any network requests.
func BuildScholarSearchURL(title string) (string, error) {
	cleaned := provider.CleanText(title)
	if cleaned == "" {
		return "", &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "scholar",
			Err:     ErrInvalidInput,
			Message: "paper title is required for Google Scholar search",
		}
	}
	u, err := url.Parse(DefaultScholarSearchBaseURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("q", cleaned)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// PrepareScholarSearch enforces privacy policy (private papers, offline/no_upstream,
// and identifiers-only modes all block disclosing titles to Google) and implements
// the two-step user gesture + disclosure gate for M-P-05.
func PrepareScholarSearch(ctx context.Context, checker privacy.Checker, req ScholarSearchRequest) (ScholarSearchPlan, error) {
	cleaned := provider.CleanText(req.Title)
	if cleaned == "" {
		return ScholarSearchPlan{}, &ScrapeError{
			Class:   model.ErrPermanent,
			Source:  "scholar",
			Err:     ErrInvalidInput,
			Message: "paper title is required for Google Scholar search",
		}
	}
	if checker == nil {
		checker = privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	}
	meta := privacy.RequestMeta{
		Kind:    privacy.KindScrapeTitle,
		PaperID: req.PaperID,
		Private: req.Private,
		Source:  "scholar",
	}
	if cc, ok := checker.(privacy.ContextChecker); ok {
		if err := cc.CheckContext(ctx, meta, scholarOriginURL); err != nil {
			return ScholarSearchPlan{}, err
		}
	} else if err := checker.Check(meta, scholarOriginURL); err != nil {
		return ScholarSearchPlan{}, err
	}

	if !req.Confirmed {
		return ScholarSearchPlan{
			Title:                cleaned,
			Disclosure:           ScholarDisclosure(),
			DisclosureKey:        ScholarDisclosureKey,
			RequiresConfirmation: true,
			Confirmed:            false,
		}, nil
	}

	searchURL, err := BuildScholarSearchURL(cleaned)
	if err != nil {
		return ScholarSearchPlan{}, err
	}
	return ScholarSearchPlan{
		Title:                cleaned,
		URL:                  searchURL,
		Disclosure:           ScholarDisclosure(),
		DisclosureKey:        ScholarDisclosureKey,
		RequiresConfirmation: false,
		Confirmed:            true,
	}, nil
}
