package openalex

import "testing"

func TestSanitizeFilterValue(t *testing.T) {
	got := SanitizeFilterValue(`Attention, Is: "All|You"   Need`)
	if got != "Attention Is All You Need" {
		t.Fatalf("SanitizeFilterValue = %q", got)
	}
}

func TestReconstructAbstract(t *testing.T) {
	inv := map[string][]int{
		"world": {1},
		"Hello": {0},
		"again": {2},
		"bad":   {-1},
	}
	if got := ReconstructAbstract(inv); got != "Hello world again" {
		t.Fatalf("ReconstructAbstract = %q", got)
	}
	if got := ReconstructAbstract(nil); got != "" {
		t.Fatalf("ReconstructAbstract(nil) = %q, want empty", got)
	}
}

func TestExtractVenue(t *testing.T) {
	if v, p := ExtractVenue(nil); v != "" || p != "" {
		t.Fatalf("ExtractVenue(nil) = (%q, %q)", v, p)
	}
	loc := &Location{
		RawSourceName: "Advances in Neural Information Processing Systems 30",
		Source: &Source{
			DisplayName:      "neural information processing systems",
			HostOrganization: "NeurIPS Foundation",
			Type:             "conference",
		},
	}
	v, p := ExtractVenue(loc)
	if v != "Advances in Neural Information Processing Systems 30" || p != "NeurIPS Foundation" {
		t.Fatalf("ExtractVenue lowercase display = (%q, %q)", v, p)
	}
	loc2 := &Location{
		RawSourceName: "raw",
		Source:        &Source{DisplayName: "Nature Machine Intelligence"},
	}
	if v2, _ := ExtractVenue(loc2); v2 != "Nature Machine Intelligence" {
		t.Fatalf("ExtractVenue proper display = %q", v2)
	}
}

func TestMapType(t *testing.T) {
	cases := []struct {
		name     string
		workType string
		loc      *Location
		venue    string
		doi      string
		wantType string
		wantPre  bool
	}{
		{"arxiv doi", "article", nil, "", "10.48550/arxiv.1706.03762", "preprint", true},
		{"repository", "article", &Location{Source: &Source{Type: "repository"}}, "", "", "preprint", true},
		{"conference article", "article", &Location{Source: &Source{Type: "conference"}}, "NeurIPS", "", "conference", false},
		{"journal article", "article", &Location{Source: &Source{Type: "journal"}}, "Nature", "", "article", false},
		{"book chapter", "book-chapter", nil, "", "", "chapter", false},
		{"dissertation", "dissertation", nil, "", "", "thesis", false},
		{"other", "dataset", nil, "", "", "other", false},
	}
	for _, tc := range cases {
		gotType, gotPre := MapType(tc.workType, tc.loc, tc.venue, tc.doi)
		if gotType != tc.wantType || gotPre != tc.wantPre {
			t.Errorf("%s: MapType = (%q, %v), want (%q, %v)", tc.name, gotType, gotPre, tc.wantType, tc.wantPre)
		}
	}
}
