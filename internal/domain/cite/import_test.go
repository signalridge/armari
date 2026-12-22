package cite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportRealCrossrefBibTeX(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "real_crossref.bib"))
	if err != nil {
		t.Fatalf("open real_crossref.bib: %v", err)
	}
	defer f.Close()

	res, err := ParseBibTeX(f)
	if err != nil {
		t.Fatalf("ParseBibTeX: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected parse errors: %+v", res.Errors)
	}
	if len(res.Entries) != 5 {
		t.Fatalf("got %d entries, want 5", len(res.Entries))
	}

	// He_2016 (@inproceedings with bare month=June and en-dash pages)
	he := res.Entries[0]
	if he.CitationKey != "He_2016" || he.Type != TypeConference || he.Year != 2016 {
		t.Errorf("He_2016 metadata mismatch: %+v", he)
	}
	if he.Date != "2016-06" {
		t.Errorf("He_2016 Date = %q, want 2016-06", he.Date)
	}
	if he.Pages != "770-778" {
		t.Errorf("He_2016 Pages = %q, want 770-778", he.Pages)
	}
	if he.DOI != "10.1109/cvpr.2016.90" {
		t.Errorf("He_2016 DOI = %q, want 10.1109/cvpr.2016.90", he.DOI)
	}
	if len(he.Creators) != 4 || he.Creators[0].Family != "He" || he.Creators[0].Given != "Kaiming" {
		t.Errorf("He_2016 Creators = %+v", he.Creators)
	}

	// LeCun_2015 (@article)
	lecun := res.Entries[2]
	if lecun.Type != TypeArticle || lecun.Venue != "Nature" || lecun.Volume != "521" || lecun.Issue != "7553" {
		t.Errorf("LeCun_2015 mismatch: %+v", lecun)
	}

	// Woo_2018 (@inbook -> chapter)
	woo := res.Entries[3]
	if woo.Type != TypeChapter || woo.extraString("isbn") != "9783030012342" {
		t.Errorf("Woo_2018 mismatch: %+v", woo)
	}

	// Hastie_2009 (@book)
	hastie := res.Entries[4]
	if hastie.Type != TypeBook || hastie.Publisher != "Springer New York" {
		t.Errorf("Hastie_2009 mismatch: %+v", hastie)
	}
}

func TestImportRealDBLPBibTeX(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "real_dblp.bib"))
	if err != nil {
		t.Fatalf("open real_dblp.bib: %v", err)
	}
	defer f.Close()

	res, err := ParseBibTeX(f)
	if err != nil {
		t.Fatalf("ParseBibTeX: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected parse errors: %+v", res.Errors)
	}
	if len(res.Entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(res.Entries))
	}

	vaswani := res.Entries[0]
	if vaswani.Type != TypeConference || len(vaswani.Creators) != 8 {
		t.Errorf("Vaswani mismatch: type=%q creators=%d", vaswani.Type, len(vaswani.Creators))
	}
	if vaswani.Creators[0].Family != "Vaswani" || vaswani.Creators[0].Given != "Ashish" {
		t.Errorf("Vaswani first creator = %+v", vaswani.Creators[0])
	}
	if vaswani.Pages != "5998-6008" {
		t.Errorf("Vaswani Pages = %q", vaswani.Pages)
	}

	he := res.Entries[1]
	if he.Venue != "CVPR" || he.Publisher != "IEEE Computer Society" {
		t.Errorf("DBLP He mismatch: venue=%q publisher=%q", he.Venue, he.Publisher)
	}

	corr := res.Entries[2]
	if corr.Type != TypePreprint || corr.ArXivID != "1207.0016" {
		t.Errorf("DBLP CoRR mismatch: type=%q arxiv=%q", corr.Type, corr.ArXivID)
	}
}

func TestImportRealCrossrefCSLJSON(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "real_crossref.csl.json"))
	if err != nil {
		t.Fatalf("open real_crossref.csl.json: %v", err)
	}
	defer f.Close()

	res, err := ParseCSLJSON(f)
	if err != nil {
		t.Fatalf("ParseCSLJSON: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected parse errors: %+v", res.Errors)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(res.Entries))
	}
	e := res.Entries[0]
	if e.Type != TypeArticle || e.Title != "Deep learning" || e.Venue != "Nature" {
		t.Errorf("Crossref CSL-JSON mismatch: %+v", e)
	}
	if e.Year != 2015 || e.Date != "2015-05-27" || e.Volume != "521" || e.Issue != "7553" || e.Pages != "436-444" {
		t.Errorf("Crossref CSL-JSON fields mismatch: %+v", e)
	}
	if len(e.Creators) != 3 || e.Creators[0].Family != "LeCun" {
		t.Errorf("Crossref CSL-JSON creators mismatch: %+v", e.Creators)
	}
	if e.extraString("issn") != "0028-0836" {
		t.Errorf("Crossref CSL-JSON ISSN = %q, want 0028-0836", e.extraString("issn"))
	}
}

func TestBibTeXAdvancedFeaturesAndErrors(t *testing.T) {
	input := `
% Leading comment line
Some free text comment before any entry.

@preamble{"\newcommand{\noopsort}[1]{}"}
@comment{
  @article{ignored2020, title={Should not be parsed}}
}

@string{icml = "International Conference on Machine Learning"}
@string{proc = {Proceedings of the}}
@string(myyear = "2024")

@inproceedings(ok2024first,
  author = {Johannes van der Waals and {Barnes and Noble} and M{\"u}ller, Hans and Garc\'{i}a, Jos\'{e}},
  title = {Evaluating {R\&D} Systems with \c{c}edilla, {\ss}, and 100\% Precision},
  booktitle = proc # " " # icml,
  year = myyear,
  month = feb,
  pages = {10--25},
  note = {Quotes inside "braces" and \textbackslash{}path}
)

% Malformed entry: missing '=' on field
@article{broken2021,
  author {Nobody},
  title = {Broken Entry}
}

% Malformed entry: missing citation key
@article{,
  title = {No Key}
}

@article{ok2025second,
  author = {Ada Lovelace},
  title = {Notes on the Analytical Engine},
  journal = {Scientific Memoirs},
  year = {1843},
  doi = {https://doi.org/10.1000/XYZ}
}
`
	res := ParseBibTeXString(input)
	if len(res.Errors) != 2 {
		t.Fatalf("got %d errors, want 2: %+v", len(res.Errors), res.Errors)
	}
	if res.Errors[0].Key != "broken2021" {
		t.Errorf("first error Key = %q, want broken2021", res.Errors[0].Key)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("got %d valid entries, want 2", len(res.Entries))
	}

	first := res.Entries[0]
	if first.CitationKey != "ok2024first" || first.Type != TypeConference {
		t.Errorf("first entry header mismatch: %+v", first)
	}
	if first.Venue != "Proceedings of the International Conference on Machine Learning" {
		t.Errorf("macro concatenation Venue = %q", first.Venue)
	}
	if first.Date != "2024-02" || first.Year != 2024 {
		t.Errorf("date/year = %q/%d", first.Date, first.Year)
	}
	if first.Title != "Evaluating R&D Systems with çedilla, ß, and 100% Precision" {
		t.Errorf("unescaped Title = %q", first.Title)
	}
	if len(first.Creators) != 4 {
		t.Fatalf("creators len = %d, want 4: %+v", len(first.Creators), first.Creators)
	}
	if first.Creators[0].Family != "van der Waals" || first.Creators[0].Given != "Johannes" {
		t.Errorf("particle name = %+v", first.Creators[0])
	}
	if first.Creators[1].Literal != "Barnes and Noble" {
		t.Errorf("institutional name = %+v", first.Creators[1])
	}
	if first.Creators[2].Family != "Müller" || first.Creators[3].Family != "García" {
		t.Errorf("accented names = %+v, %+v", first.Creators[2], first.Creators[3])
	}
	if !strings.Contains(first.extraString("note"), `\path`) {
		t.Errorf("note = %q, expected literal \\path", first.extraString("note"))
	}

	second := res.Entries[1]
	if second.CitationKey != "ok2025second" || second.DOI != "10.1000/xyz" {
		t.Errorf("second entry mismatch: %+v", second)
	}
}

func TestRISAdvancedAndErrors(t *testing.T) {
	input := "\xEF\xBB\xBF" + `orphaned line before record
TY  - JOUR
ID  - good1
TI  - Multi-line Title
      Continued Here
AU  - He, Kaiming
JF  - Nature
PY  - 2024
SP  - 10
EP  - 20
ER  - 

TY  - BOGUS
ID  - badtype
TI  - Bad Type Record
ER  - 

TY  - CONF
ID  - unclosed_before_next
TI  - Missing ER Tag
TY  - BOOK
ID  - good2
TI  - Valid Book After Error
AU  - Knuth, Donald
PY  - 1997
ER  - 

TY  - GEN
ID  - truncated_eof
TI  - Unclosed At EOF
`
	res := ParseRISString(input)
	// A record of an unknown type is kept as "other".
	if len(res.Entries) != 3 {
		t.Fatalf("got %d valid entries, want 3: %+v", len(res.Entries), res.Entries)
	}
	if len(res.Errors) != 3 {
		t.Fatalf("got %d errors, want 3: %+v", len(res.Errors), res.Errors)
	}
	if res.Entries[0].Title != "Multi-line Title Continued Here" || res.Entries[0].Pages != "10-20" {
		t.Errorf("good1 mismatch: %+v", res.Entries[0])
	}
	if res.Entries[1].CitationKey != "badtype" || res.Entries[1].Type != TypeOther {
		t.Errorf("badtype mismatch: %+v", res.Entries[1])
	}
	if res.Entries[2].CitationKey != "good2" || res.Entries[2].Type != TypeBook {
		t.Errorf("good2 mismatch: %+v", res.Entries[2])
	}
}

func TestParseRISReportsOversizedLineError(t *testing.T) {
	oversized := "TY  - JOUR\nTI  - Valid Title\nAB  - " + strings.Repeat("a", 1024*1024+128) + "\nER  - \n"

	res, err := ParseRIS(strings.NewReader(oversized))
	if err == nil {
		t.Fatal("expected ParseRIS to return scanner error for oversized line")
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected ParseRIS to record scanner error in ImportResult.Errors")
	}

	strRes := ParseRISString(oversized)
	if len(strRes.Errors) == 0 {
		t.Fatalf("expected ParseRISString to record scanner error in ImportResult.Errors")
	}
}

func TestCSLJSONErrorsAndSingleObject(t *testing.T) {
	input := `[
  {
    "id": "valid1",
    "type": "article-journal",
    "title": "Valid Entry One",
    "author": [{"family": "Turing", "given": "Alan"}],
    "issued": {"date-parts": [[1936]]}
  },
  {
    "id": "bad_author",
    "type": "article-journal",
    "title": "Broken Author Field",
    "author": "not-an-array"
  },
  {
    "id": "valid2",
    "type": "paper-conference",
    "title": "Valid Entry Two",
    "issued": {"date-parts": [[2024, 3]]}
  }
]`
	res := ParseCSLJSONString(input)
	if len(res.Entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(res.Entries))
	}
	if len(res.Errors) != 1 {
		t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
	}
	if res.Errors[0].Index != 1 || res.Errors[0].Key != "bad_author" {
		t.Errorf("unexpected error metadata: %+v", res.Errors[0])
	}
	if res.Entries[0].CitationKey != "valid1" || res.Entries[1].CitationKey != "valid2" {
		t.Errorf("entries mismatch: %+v", res.Entries)
	}

	single := `{"id": "single1", "type": "webpage", "title": "Single Object", "URL": "https://example.com"}`
	singleRes := ParseCSLJSONString(single)
	if len(singleRes.Errors) != 0 || len(singleRes.Entries) != 1 || singleRes.Entries[0].Type != TypeWebpage {
		t.Fatalf("single object parse failed: %+v", singleRes)
	}
}
