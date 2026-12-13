package semanticscholar

import "testing"

func TestMapType(t *testing.T) {
	cases := []struct {
		name     string
		pubTypes []string
		pubVenue *PublicationVenue
		venue    string
		journal  string
		doi      string
		wantType string
		wantPre  bool
	}{
		{"arxiv doi", nil, nil, "NeurIPS", "", "10.48550/arxiv.1706.03762", "preprint", true},
		{"preprint venue", nil, &PublicationVenue{Name: "bioRxiv"}, "", "", "", "preprint", true},
		{"venue conference", nil, &PublicationVenue{Type: "conference"}, "ICML", "", "", "conference", false},
		{"venue journal", nil, &PublicationVenue{Type: "journal"}, "JMLR", "", "", "article", false},
		{"pubType book", []string{"Book"}, nil, "Press", "", "", "book", false},
		{"pubType conference", []string{"Conference"}, nil, "ACL", "", "", "conference", false},
		{"empty venue fallback", nil, nil, "", "", "", "preprint", true},
		{"nonempty venue default", nil, nil, "Some Journal", "", "", "article", false},
	}
	for _, tc := range cases {
		gotType, gotPre := MapType(tc.pubTypes, tc.pubVenue, tc.venue, tc.journal, tc.doi)
		if gotType != tc.wantType || gotPre != tc.wantPre {
			t.Errorf("%s: MapType = (%q, %v), want (%q, %v)", tc.name, gotType, gotPre, tc.wantType, tc.wantPre)
		}
	}
}
