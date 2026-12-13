package metadataeval

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
)

// CaseResult holds the outcome for a single evaluation case.
type CaseResult struct {
	ID            string   `json:"id"`
	Category      Category `json:"category"`
	Status        string   `json:"status"`
	TitleOK       bool     `json:"titleOk,omitempty"`
	AuthorsOK     bool     `json:"authorsOk,omitempty"`
	YearOK        bool     `json:"yearOk,omitempty"`
	VenueOK       bool     `json:"venueOk,omitempty"`
	AllFourOK     bool     `json:"allFourOk,omitempty"`
	FalseMatch    bool     `json:"falseMatch,omitempty"`
	GotTitle      string   `json:"gotTitle,omitempty"`
	GotYear       *int     `json:"gotYear,omitempty"`
	GotVenue      string   `json:"gotVenue,omitempty"`
	GotVenueShort string   `json:"gotVenueShort,omitempty"`
	Sources       []string `json:"sources,omitempty"`
	Reason        string   `json:"reason,omitempty"`
}

// EvalReport summarizes positive accuracy and negative false auto-match counts.
type EvalReport struct {
	PositiveTotal    int          `json:"positiveTotal"`
	TitleCorrect     int          `json:"titleCorrect"`
	AuthorsCorrect   int          `json:"authorsCorrect"`
	YearCorrect      int          `json:"yearCorrect"`
	VenueCorrect     int          `json:"venueCorrect"`
	AllFourCorrect   int          `json:"allFourCorrect"`
	AllFourRate      float64      `json:"allFourRate"`
	NegativeTotal    int          `json:"negativeTotal"`
	FalseAutoMatches int          `json:"falseAutoMatches"`
	Results          []CaseResult `json:"results"`
}

// MeetsTargets reports whether r meets spec.md §6.2 acceptance thresholds.
func (r EvalReport) MeetsTargets() bool {
	return r.PositiveTotal > 0 && r.AllFourRate >= 0.90 && r.FalseAutoMatches <= 1
}

// EvaluateDataset runs the offline scrape pipeline over ds using recorded fixtures in testdataDir.
func EvaluateDataset(ctx context.Context, ds Dataset, testdataDir string) (EvalReport, error) {
	replayClient := &http.Client{
		Transport: NewReplayTransport(filepath.Join(testdataDir, "responses")),
		Timeout:   5 * time.Second,
	}
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))

	cfg := scrape.AllSourcesConfig{
		Privacy: mgr,
		ArXiv: scrape.SourceConfig{
			Enabled:          true,
			DisableRateLimit: true,
			MaxRetries:       0,
			HTTPClient:       replayClient,
		},
		Crossref: scrape.SourceConfig{
			Enabled:          true,
			DisableRateLimit: true,
			MaxRetries:       0,
			HTTPClient:       replayClient,
		},
		DBLP: scrape.SourceConfig{
			Enabled:          true,
			DisableRateLimit: true,
			MaxRetries:       0,
			HTTPClient:       replayClient,
		},
		OpenAlex: scrape.SourceConfig{
			Enabled:          true,
			DisableRateLimit: true,
			MaxRetries:       0,
			HTTPClient:       replayClient,
		},
		SemanticScholar: scrape.SourceConfig{
			Enabled:          true,
			DisableRateLimit: true,
			MaxRetries:       0,
			HTTPClient:       replayClient,
		},
	}

	orch := scrape.NewOrchestrator(scrape.OrchestratorConfig{
		Privacy:  mgr,
		Scrapers: scrape.NewDefaultScrapers(cfg),
	})

	var report EvalReport
	for _, c := range ds.Cases {
		idRes := scrape.IdentifyFromPage(c.Filename, c.FirstPage, c.Metadata, c.PageCount)
		out, err := orch.ScrapeIdentified(ctx, idRes, &model.Paper{ID: c.ID})
		if err != nil {
			return report, fmt.Errorf("case %s: %w", c.ID, err)
		}

		res := CaseResult{
			ID:            c.ID,
			Category:      c.Category,
			Status:        out.Status,
			GotTitle:      out.Patch.Title,
			GotYear:       out.Patch.Year,
			GotVenue:      out.Patch.Venue,
			GotVenueShort: out.Patch.VenueShort,
			Sources:       out.SourcesSucceeded,
			Reason:        out.NeedsReviewReason,
		}

		if c.Category.IsPositive() {
			report.PositiveTotal++
			if out.Status == model.StatusOK {
				res.TitleOK = scrape.TitleSimilarity(out.Patch.Title, c.Truth.Title) >= 0.90
				res.AuthorsOK = authorsMatch(out.Patch.Creators, c.Truth.Creators)
				res.YearOK = out.Patch.Year != nil && *out.Patch.Year == c.Truth.Year
				res.VenueOK = venueMatches(out.Patch.Venue, out.Patch.VenueShort, c.Truth.VenueAliases)
				res.AllFourOK = res.TitleOK && res.AuthorsOK && res.YearOK && res.VenueOK
			}
			if res.TitleOK {
				report.TitleCorrect++
			}
			if res.AuthorsOK {
				report.AuthorsCorrect++
			}
			if res.YearOK {
				report.YearCorrect++
			}
			if res.VenueOK {
				report.VenueCorrect++
			}
			if res.AllFourOK {
				report.AllFourCorrect++
			}
		} else {
			report.NegativeTotal++
			if out.Status == model.StatusOK {
				res.FalseMatch = true
				report.FalseAutoMatches++
			}
		}
		report.Results = append(report.Results, res)
	}

	if report.PositiveTotal > 0 {
		report.AllFourRate = float64(report.AllFourCorrect) / float64(report.PositiveTotal)
	}
	return report, nil
}

// PrintReport renders r in human-readable form to w.
func PrintReport(w io.Writer, r EvalReport) {
	fmt.Fprintf(w, "=== Metadata Evaluation Report ===\n")
	fmt.Fprintf(w, "Positive cases: %d\n", r.PositiveTotal)
	fmt.Fprintf(w, "  Title correct:   %d / %d (%.1f%%)\n", r.TitleCorrect, r.PositiveTotal, pct(r.TitleCorrect, r.PositiveTotal))
	fmt.Fprintf(w, "  Authors correct: %d / %d (%.1f%%)\n", r.AuthorsCorrect, r.PositiveTotal, pct(r.AuthorsCorrect, r.PositiveTotal))
	fmt.Fprintf(w, "  Year correct:    %d / %d (%.1f%%)\n", r.YearCorrect, r.PositiveTotal, pct(r.YearCorrect, r.PositiveTotal))
	fmt.Fprintf(w, "  Venue correct:   %d / %d (%.1f%%)\n", r.VenueCorrect, r.PositiveTotal, pct(r.VenueCorrect, r.PositiveTotal))
	fmt.Fprintf(w, "  ALL 4 CORRECT:   %d / %d (%.1f%%)  [target >= 90.0%%]\n\n", r.AllFourCorrect, r.PositiveTotal, r.AllFourRate*100)

	fmt.Fprintf(w, "Negative cases: %d\n", r.NegativeTotal)
	fmt.Fprintf(w, "  False auto-matches (status=ok): %d / %d  [target <= 1]\n\n", r.FalseAutoMatches, r.NegativeTotal)

	for _, res := range r.Results {
		if res.Category.IsPositive() && !res.AllFourOK {
			fmt.Fprintf(w, "  [MISS] %s (%s): status=%s title=%v authors=%v year=%v venue=%v got=(title=%q year=%v venue=%q short=%q sources=%v reason=%q)\n",
				res.ID, res.Category, res.Status, res.TitleOK, res.AuthorsOK, res.YearOK, res.VenueOK,
				res.GotTitle, formatYear(res.GotYear), res.GotVenue, res.GotVenueShort, strings.Join(res.Sources, ","), res.Reason)
		}
		if !res.Category.IsPositive() && res.FalseMatch {
			fmt.Fprintf(w, "  [FALSE MATCH] %s (%s): matched title=%q venue=%q sources=%v\n",
				res.ID, res.Category, res.GotTitle, res.GotVenue, strings.Join(res.Sources, ","))
		}
	}
}

func pct(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) * 100.0 / float64(d)
}

func formatYear(y *int) string {
	if y == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%d", *y)
}

func authorsMatch(got, want []model.Creator) bool {
	if len(want) == 0 {
		return len(got) == 0
	}
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		gf := normalizeNameToken(got[i].Family)
		wf := normalizeNameToken(want[i].Family)
		if gf == "" && got[i].Literal != "" {
			gf = normalizeNameToken(got[i].Literal)
		}
		if wf == "" && want[i].Literal != "" {
			wf = normalizeNameToken(want[i].Literal)
		}
		if gf == "" || wf == "" {
			return false
		}
		if gf != wf && !strings.Contains(gf, wf) && !strings.Contains(wf, gf) {
			return false
		}
	}
	return true
}

func normalizeNameToken(s string) string {
	s = norm.NFKD.String(s)
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func venueMatches(gotVenue, gotShort string, aliases []string) bool {
	if len(aliases) == 0 {
		return strings.TrimSpace(gotVenue) != ""
	}
	ng := scrape.NormalizeTitle(gotVenue)
	ns := scrape.NormalizeTitle(gotShort)
	for _, al := range aliases {
		na := scrape.NormalizeTitle(al)
		if na == "" {
			continue
		}
		if ng == na || ns == na {
			return true
		}
		if len(na) >= 4 && (strings.Contains(ng, na) || strings.Contains(na, ng) && len(ng) >= 4) {
			return true
		}
		if ns != "" && len(na) >= 4 && (strings.Contains(ns, na) || strings.Contains(na, ns) && len(ns) >= 4) {
			return true
		}
	}
	return false
}
