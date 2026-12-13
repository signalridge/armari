package dblp

import (
	"encoding/json"
	"testing"
)

func TestParseAuthorObjectsAndStringOrSlice(t *testing.T) {
	objs := ParseAuthorObjects(json.RawMessage(`{"@pid":"123","text":"Ada Lovelace"}`))
	if len(objs) != 1 || objs[0].Text != "Ada Lovelace" {
		t.Fatalf("single obj = %+v", objs)
	}
	objs = ParseAuthorObjects(json.RawMessage(`["Alice","Bob"]`))
	if len(objs) != 2 || objs[1].Text != "Bob" {
		t.Fatalf("string array = %+v", objs)
	}
	if s := ParseStringOrSlice(json.RawMessage(`["ICML","NeurIPS"]`)); s != "ICML, NeurIPS" {
		t.Fatalf("ParseStringOrSlice slice = %q", s)
	}
	if s := ParseStringOrSlice(json.RawMessage(`"CVPR"`)); s != "CVPR" {
		t.Fatalf("ParseStringOrSlice string = %q", s)
	}
}

func TestParseAuthorsCleanTitleAndMapType(t *testing.T) {
	authors := ParseAuthors(json.RawMessage(`[{"text":"Wei Zhang 0001"},{"text":"Ada Lovelace"}]`))
	if len(authors) != 2 || authors[0].Family != "Zhang" || authors[0].Given != "Wei" {
		t.Fatalf("ParseAuthors = %+v", authors)
	}
	if got := CleanTitle("Attention Is All You Need."); got != "Attention Is All You Need" {
		t.Fatalf("CleanTitle = %q", got)
	}
	cases := []struct {
		dblpType string
		venue    string
		key      string
		wantType string
		wantPre  bool
	}{
		{"Journal Articles", "CoRR", "journals/corr/abs-1706-03762", "preprint", true},
		{"Conference and Workshop Papers", "NeurIPS", "conf/nips/1", "conference", false},
		{"Journal Articles", "JMLR", "journals/jmlr/1", "article", false},
		{"Parts in Books or Collections", "", "books/1", "chapter", false},
		{"Books and Theses", "", "books/2", "book", false},
		{"Informal Publications", "", "informal/1", "preprint", true},
		{"Editorship", "", "edit/1", "other", false},
	}
	for _, tc := range cases {
		gotType, gotPre := MapType(tc.dblpType, tc.venue, tc.key)
		if gotType != tc.wantType || gotPre != tc.wantPre {
			t.Errorf("MapType(%q, %q, %q) = (%q, %v), want (%q, %v)",
				tc.dblpType, tc.venue, tc.key, gotType, gotPre, tc.wantType, tc.wantPre)
		}
	}
}
