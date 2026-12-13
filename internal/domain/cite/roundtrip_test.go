package cite

import (
	"reflect"
	"testing"
)

func TestRoundTripAllFormatsAndTypes(t *testing.T) {
	src := goldenEntries()
	// Give the draft entry an explicit key for deterministic round-trip comparison.
	src[2].CitationKey = "smith2025bayesian"

	tests := []struct {
		name   string
		export func([]Entry) ([]byte, error)
		parse  func(string) ImportResult
	}{
		{"BibTeX", ExportBibTeX, ParseBibTeXString},
		{"BibLaTeX", ExportBibLaTeX, ParseBibTeXString},
		{"RIS", ExportRIS, ParseRISString},
		{"CSL-JSON", ExportCSLJSON, ParseCSLJSONString},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.export(src)
			if err != nil {
				t.Fatalf("%s export error: %v", tc.name, err)
			}
			res := tc.parse(string(raw))
			if len(res.Errors) > 0 {
				t.Fatalf("%s round-trip parse errors: %+v", tc.name, res.Errors)
			}
			if len(res.Entries) != len(src) {
				t.Fatalf("%s entry count = %d, want %d", tc.name, len(res.Entries), len(src))
			}

			for i, want := range src {
				got := res.Entries[i]
				if got.Type != want.Type {
					t.Errorf("[%d %s] Type = %q, want %q", i, want.CitationKey, got.Type, want.Type)
				}
				if got.CitationKey != want.CitationKey {
					t.Errorf("[%d] CitationKey = %q, want %q", i, got.CitationKey, want.CitationKey)
				}
				if got.Title != want.Title {
					t.Errorf("[%d %s] Title = %q, want %q", i, want.CitationKey, got.Title, want.Title)
				}
				if got.Year != want.Year {
					t.Errorf("[%d %s] Year = %d, want %d", i, want.CitationKey, got.Year, want.Year)
				}
				if got.Venue != want.Venue {
					t.Errorf("[%d %s] Venue = %q, want %q", i, want.CitationKey, got.Venue, want.Venue)
				}
				if got.Volume != want.Volume {
					t.Errorf("[%d %s] Volume = %q, want %q", i, want.CitationKey, got.Volume, want.Volume)
				}
				if got.Issue != want.Issue {
					t.Errorf("[%d %s] Issue = %q, want %q", i, want.CitationKey, got.Issue, want.Issue)
				}
				if got.Pages != want.Pages {
					t.Errorf("[%d %s] Pages = %q, want %q", i, want.CitationKey, got.Pages, want.Pages)
				}
				if got.Publisher != want.Publisher {
					t.Errorf("[%d %s] Publisher = %q, want %q", i, want.CitationKey, got.Publisher, want.Publisher)
				}
				if got.DOI != normalizeDOI(want.DOI) {
					t.Errorf("[%d %s] DOI = %q, want %q", i, want.CitationKey, got.DOI, normalizeDOI(want.DOI))
				}
				if got.ArXivID != want.ArXivID {
					t.Errorf("[%d %s] ArXivID = %q, want %q", i, want.CitationKey, got.ArXivID, want.ArXivID)
				}
				if got.URL != want.URL {
					t.Errorf("[%d %s] URL = %q, want %q", i, want.CitationKey, got.URL, want.URL)
				}
				if got.Abstract != want.Abstract {
					t.Errorf("[%d %s] Abstract = %q, want %q", i, want.CitationKey, got.Abstract, want.Abstract)
				}
				wantCreators := make([]Creator, len(want.Creators))
				for j, c := range want.Creators {
					c.Role = c.EffectiveRole()
					wantCreators[j] = c
				}
				if !reflect.DeepEqual(got.Creators, wantCreators) {
					t.Errorf("[%d %s] Creators = %+v, want %+v", i, want.CitationKey, got.Creators, wantCreators)
				}
				if wantPC := want.extraString("primary_class"); wantPC != "" {
					if gotPC := got.extraString("primary_class"); gotPC != wantPC {
						t.Errorf("[%d %s] primary_class = %q, want %q", i, want.CitationKey, gotPC, wantPC)
					}
				}
			}
		})
	}
}
