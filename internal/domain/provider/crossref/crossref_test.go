package crossref

import "testing"

func TestPickDate(t *testing.T) {
	d1 := &Date{DateParts: [][]int{{2024, 3, 15}}}
	d2 := &Date{DateParts: [][]int{{2023, 12}}}
	d3 := &Date{DateParts: [][]int{{2022}}}

	str, yr := PickDate(nil, d1, d2)
	if str != "2024-03-15" || yr == nil || *yr != 2024 {
		t.Fatalf("PickDate(d1) = (%q, %v)", str, yr)
	}
	str, yr = PickDate(d2)
	if str != "2023-12" || yr == nil || *yr != 2023 {
		t.Fatalf("PickDate(d2) = (%q, %v)", str, yr)
	}
	str, yr = PickDate(d3)
	if str != "2022" || yr == nil || *yr != 2022 {
		t.Fatalf("PickDate(d3) = (%q, %v)", str, yr)
	}
	if str, yr = PickDate(nil); str != "" || yr != nil {
		t.Fatalf("PickDate(nil) = (%q, %v)", str, yr)
	}
}

func TestExtractTitleAndMapType(t *testing.T) {
	if got := ExtractTitle(Work{}); got != "" {
		t.Fatalf("ExtractTitle empty = %q", got)
	}
	w := Work{
		Title:    []string{"Attention &amp; Transformers"},
		Subtitle: []string{"A Survey"},
	}
	if got := ExtractTitle(w); got != "Attention & Transformers: A Survey" {
		t.Fatalf("ExtractTitle with subtitle = %q", got)
	}
	wDup := Work{
		Title:    []string{"Attention: A Survey"},
		Subtitle: []string{"a survey"},
	}
	if got := ExtractTitle(wDup); got != "Attention: A Survey" {
		t.Fatalf("ExtractTitle duplicate subtitle = %q", got)
	}

	cases := []struct {
		in       string
		wantType string
		wantPre  bool
	}{
		{"journal-article", "article", false},
		{"proceedings-paper", "conference", false},
		{"posted-content", "preprint", true},
		{"monograph", "book", false},
		{"book-chapter", "chapter", false},
		{"dissertation", "thesis", false},
		{"report", "report", false},
		{"dataset", "other", false},
	}
	for _, tc := range cases {
		gotType, gotPre := MapType(tc.in)
		if gotType != tc.wantType || gotPre != tc.wantPre {
			t.Errorf("MapType(%q) = (%q, %v), want (%q, %v)", tc.in, gotType, gotPre, tc.wantType, tc.wantPre)
		}
	}
}
