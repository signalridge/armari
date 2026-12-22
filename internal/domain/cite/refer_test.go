package cite

import (
	"reflect"
	"testing"
)

func TestParseReferString(t *testing.T) {
	in := "\xEF\xBB\xBF%0 Journal Article\r\n" +
		"%T Attention in the brain\r\n" +
		"%A Lindsay, Grace W.\r\n" +
		"%A Miller, Kenneth D.\r\n" +
		"%J Neuron\r\n%V 103\r\n%N 5\r\n%P 884-899\r\n%D 2019\r\n" +
		"%R https://doi.org/10.1016/j.neuron.2019.06.019\r\n" +
		"%K attention\r\nvision\r\n" +
		"%X First line\r\nsecond line.\r\n" +
		"%+ Department of Something\r\nignored continuation\r\n" +
		"\r\n%0 Conference Proceedings\n%T Second paper\n%A Doe, Jane\n%B Proc. of X\n%D 2020\n"
	res := ParseReferString(in)
	if len(res.Errors) != 0 || len(res.Entries) != 2 {
		t.Fatalf("entries=%d errors=%v", len(res.Entries), res.Errors)
	}
	a := res.Entries[0]
	if a.Type != TypeArticle || a.Title != "Attention in the brain" || a.Venue != "Neuron" || a.Volume != "103" ||
		a.Issue != "5" || a.Pages != "884-899" || a.Year != 2019 || a.DOI != "10.1016/j.neuron.2019.06.019" {
		t.Fatalf("article = %+v", a)
	}
	if len(a.Creators) != 2 || a.Creators[1].Family != "Miller" || a.Creators[1].Given != "Kenneth D." {
		t.Fatalf("creators = %+v", a.Creators)
	}
	if !reflect.DeepEqual(a.Keywords, []string{"attention", "vision"}) || a.Abstract != "First line second line." {
		t.Fatalf("keywords=%q abstract=%q", a.Keywords, a.Abstract)
	}
	b := res.Entries[1]
	if b.Type != TypeConference || b.Venue != "Proc. of X" || b.Year != 2020 {
		t.Fatalf("conference = %+v", b)
	}

	if bad := ParseReferString("%0 Book\n%A Nobody\n"); len(bad.Entries) != 0 || len(bad.Errors) != 1 {
		t.Fatalf("record without title: %+v", bad)
	}
}

func TestParseBibFileField(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"jabref", `:files/smith2020.pdf:PDF`, []string{"files/smith2020.pdf"}},
		{"better bibtex", `Full Text:files/12/Smith 2020.pdf:application/pdf;Snapshot:files/13/x.html:text/html`, []string{"files/12/Smith 2020.pdf"}},
		{"name repeats", `Smith.pdf:/home/me/Smith.pdf:application/pdf`, []string{"/home/me/Smith.pdf"}},
		{"plain list", `a.pdf;b.pdf`, []string{"a.pdf", "b.pdf"}},
		{"escaped windows", `PDF:C\:\\Users\\me\\a\;b.pdf:application/pdf`, []string{`C:\Users\me\a;b.pdf`}},
		{"raw windows", `C:\Papers\a.pdf`, []string{`C:\Papers\a.pdf`}},
		{"mendeley", `:Users/me/Papers/a.pdf:pdf`, []string{"Users/me/Papers/a.pdf"}},
		{"no pdf", `:notes.txt:TXT`, nil},
	} {
		if got := parseBibFileField(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	res := ParseBibTeXString("@article{k, title={T}, file={:files/x_1.pdf:PDF}}")
	if len(res.Entries) != 1 || !reflect.DeepEqual(res.Entries[0].Files, []string{"files/x_1.pdf"}) {
		t.Fatalf("bibtex files = %+v", res.Entries)
	}
}

func TestDatasetAndSoftwareRoundTrip(t *testing.T) {
	entries := []Entry{
		{CitationKey: "imagenet", Type: TypeDataset, Title: "ImageNet", Year: 2009},
		{CitationKey: "pytorch", Type: TypeSoftware, Title: "PyTorch", Year: 2019},
	}
	check := func(format string, got []Entry) {
		t.Helper()
		if len(got) != 2 || got[0].Type != TypeDataset || got[1].Type != TypeSoftware {
			t.Errorf("%s round trip = %+v", format, got)
		}
	}
	ris, err := ExportRIS(entries)
	if err != nil {
		t.Fatal(err)
	}
	check("ris", ParseRISString(string(ris)).Entries)
	bib, err := ExportBibLaTeX(entries)
	if err != nil {
		t.Fatal(err)
	}
	check("biblatex", ParseBibTeXString(string(bib)).Entries)
	csl, err := ExportCSLJSON(entries)
	if err != nil {
		t.Fatal(err)
	}
	check("csl-json", ParseCSLJSONString(string(csl)).Entries)
	if got := EntryTypeForPaper("other", map[string]any{ExtraSubtypeKey: "dataset"}); got != TypeDataset {
		t.Errorf("stored dataset = %q", got)
	}
	if got := EntryTypeForPaper("other", map[string]any{ExtraSubtypeKey: "book"}); got != TypeOther {
		t.Errorf("unknown subtype = %q", got)
	}
}

func TestParseRISKeepsRecordsOfUnknownType(t *testing.T) {
	res := ParseRISString("TY  - PAT\nTI  - A Patent\nER  - \n")
	if len(res.Errors) != 0 || len(res.Entries) != 1 || res.Entries[0].Type != TypeOther || res.Entries[0].Title != "A Patent" {
		t.Fatalf("patent = %+v", res)
	}
}
