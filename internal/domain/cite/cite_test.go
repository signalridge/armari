package cite

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "update golden files")

func goldenEntries() []Entry {
	return []Entry{
		{
			Type:        TypeArticle,
			Title:       "Deep Residual Learning for ImageNet & LLM Recognition: 100% Accuracy?",
			Creators:    []Creator{{Family: "He", Given: "Kaiming"}, {Family: "Müller", Given: "Hans"}, {Family: "张", Given: "伟"}},
			Year:        2024,
			Date:        "2024-05-12",
			Venue:       "IEEE Transactions on Pattern Analysis & Machine Intelligence",
			VenueShort:  "IEEE TPAMI",
			Volume:      "46",
			Issue:       "5",
			Pages:       "100-120",
			Publisher:   "IEEE",
			DOI:         "10.1109/TPAMI.2024.0001",
			PMID:        "38123456",
			URL:         "https://example.com/papers/100_percent~test",
			Language:    "en",
			Abstract:    "We evaluate PyTorch & ResNet-50 on #1 benchmark ($O(n)$ cost, ~99% recall, ^2 scaling, \\test).",
			CitationKey: "he2024deep",
			Keywords:    []string{"deep learning", "computer vision"},
			Extra: map[string]any{
				"issn": "0162-8828",
			},
		},
		{
			Type:        TypeConference,
			Title:       "Attention Is All You Need with BERT-based Models",
			Creators:    []Creator{{Family: "Vaswani", Given: "Ashish"}, {Family: "LeCun", Given: "Yann"}},
			Year:        2017,
			Venue:       "Advances in Neural Information Processing Systems (NeurIPS)",
			Volume:      "30",
			Pages:       "5998-6008",
			Publisher:   "Curran Associates",
			URL:         "https://proceedings.neurips.cc/paper/2017",
			CitationKey: "vaswani2017attention",
			Extra: map[string]any{
				"address": "Long Beach, CA",
			},
		},
		{
			Type:     TypePreprint,
			Title:    "A Bayesian approach to Markov chains in Go and macOS",
			Creators: []Creator{{Family: "Smith", Given: "Alice"}},
			Year:     2025,
			Date:     "2025-02",
			ArXivID:  "2502.12345",
			URL:      "https://arxiv.org/abs/2502.12345",
			Abstract: "Preprint on arXiv.",
			// CitationKey intentionally left empty to verify draft temporary key generation.
			Extra: map[string]any{
				"primary_class": "cs.LG",
			},
		},
		{
			Type:        TypeBook,
			Title:       "The Elements of Statistical Learning",
			Creators:    []Creator{{Family: "Hastie", Given: "Trevor"}, {Family: "Tibshirani", Given: "Robert"}, {Family: "Friedman", Given: "Jerome"}},
			Year:        2009,
			Venue:       "Springer Series in Statistics",
			Publisher:   "Springer",
			DOI:         "10.1007/978-0-387-84858-7",
			CitationKey: "hastie2009elements",
			Extra: map[string]any{
				"isbn":    "9780387848587",
				"edition": "2nd",
				"address": "New York",
			},
		},
		{
			Type:        TypeChapter,
			Title:       "Convolutional Block Attention Module",
			Creators:    []Creator{{Family: "Woo", Given: "Sanghyun"}, {Family: "Ferrari", Given: "Vittorio", Role: RoleEditor}, {Family: "陈", Given: "静", Role: RoleTranslator}},
			Year:        2018,
			Venue:       "Computer Vision - ECCV 2018",
			Pages:       "3-19",
			Publisher:   "Springer",
			DOI:         "10.1007/978-3-030-01234-2_1",
			CitationKey: "woo2018convolutional",
			Extra: map[string]any{
				"chapter": "1",
				"isbn":    "9783030012342",
			},
		},
		{
			Type:        TypeThesis,
			Title:       "Distributed Consensus in Fault-Tolerant Systems",
			Creators:    []Creator{{Family: "Ongaro", Given: "Diego"}},
			Year:        2014,
			Venue:       "Stanford University",
			URL:         "https://raft.github.io/raft.pdf",
			CitationKey: "ongaro2014distributed",
			Extra: map[string]any{
				"thesis_type": "PhD thesis",
				"address":     "Stanford, CA",
			},
		},
		{
			Type:        TypeReport,
			Title:       "GPT-4 Technical Report",
			Creators:    []Creator{{Literal: "OpenAI"}},
			Year:        2023,
			Venue:       "OpenAI Research",
			URL:         "https://openai.com/research/gpt-4",
			CitationKey: "openai2023gpt4",
			Extra: map[string]any{
				"report_type": "Technical Report",
			},
		},
		{
			Type:        TypeWebpage,
			Title:       "Go Programming Language Specification",
			Creators:    []Creator{{Literal: "The Go Authors"}},
			Year:        2024,
			Date:        "2024-08-01",
			Venue:       "go.dev",
			URL:         "https://go.dev/ref/spec",
			CitationKey: "thegoauthors2024go",
		},
		{
			Type:        TypeOther,
			Title:       "Unpublished Laboratory Dataset Notes",
			Creators:    []Creator{{Family: "Doe", Given: "Jane"}},
			Year:        2022,
			CitationKey: "doe2022unpublished",
			Extra: map[string]any{
				"note": "Internal archival artifact",
			},
		},
	}
}

func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0644); err != nil {
			t.Fatalf("update golden %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with -update to generate)", path, err)
	}
	if string(got) != string(want) {
		t.Errorf("golden mismatch for %s:\n--- got ---\n%s\n--- want ---\n%s", name, string(got), string(want))
	}
}

func TestExportGolden(t *testing.T) {
	entries := goldenEntries()
	// Snapshot the draft entry key to assert non-mutation.
	if entries[2].CitationKey != "" {
		t.Fatalf("expected draft entry to start with empty CitationKey")
	}

	formats := []struct {
		name   string
		golden string
		export func([]Entry) ([]byte, error)
	}{
		{"BibTeX", "export_all.bib.golden", ExportBibTeX},
		{"BibLaTeX", "export_all.biblatex.golden", ExportBibLaTeX},
		{"RIS", "export_all.ris.golden", ExportRIS},
		{"CSL-JSON", "export_all.csl.json.golden", ExportCSLJSON},
	}

	for _, f := range formats {
		t.Run(f.name, func(t *testing.T) {
			out, err := f.export(entries)
			if err != nil {
				t.Fatalf("%s export failed: %v", f.name, err)
			}
			if entries[2].CitationKey != "" {
				t.Fatalf("%s export mutated draft entry's CitationKey to %q", f.name, entries[2].CitationKey)
			}
			assertGolden(t, f.golden, out)
		})
	}
}

func TestCitationKeysGolden(t *testing.T) {
	cases := []struct {
		label string
		entry Entry
	}{
		{"standard_english", Entry{
			Creators: []Creator{{Family: "He", Given: "Kaiming"}},
			Year:     2016,
			Title:    "Deep Residual Learning for Image Recognition",
		}},
		{"stopwords_leading", Entry{
			Creators: []Creator{{Family: "Goodfellow", Given: "Ian"}},
			Year:     2014,
			Title:    "A Survey on the Art of Generative Adversarial Networks",
		}},
		{"all_stopwords_fallback", Entry{
			Creators: []Creator{{Family: "Shakespeare", Given: "William"}},
			Year:     1603,
			Title:    "To Be or Not to Be",
		}},
		{"german_umlauts", Entry{
			Creators: []Creator{{Family: "Müller", Given: "Hans"}},
			Year:     2021,
			Title:    "Über die Größe der Schrödingergleichung",
		}},
		{"german_eszett", Entry{
			Creators: []Creator{{Family: "Groß", Given: "Peter"}},
			Year:     2020,
			Title:    "The Measure of Signals",
		}},
		{"accented_latin", Entry{
			Creators: []Creator{{Family: "García-López", Given: "María"}},
			Year:     2023,
			Title:    "Évaluation of Café Systems",
		}},
		{"nordic_polish_latin", Entry{
			Creators: []Creator{{Family: "Łukasiewicz", Given: "Jan"}},
			Year:     1951,
			Title:    "Øresund Formal Logic",
		}},
		{"chinese_author_english_title", Entry{
			Creators: []Creator{{Family: "张", Given: "伟"}},
			Year:     2024,
			Title:    "On the Efficiency of Sparse Attention",
		}},
		{"chinese_compound_surname", Entry{
			Creators: []Creator{{Family: "欧阳", Given: "明"}},
			Year:     2022,
			Title:    "Graph Neural Networks",
		}},
		{"chinese_umlaut_pinyin", Entry{
			Creators: []Creator{{Family: "吕", Given: "布"}},
			Year:     2023,
			Title:    "Fast Matrix Multiplication",
		}},
		{"chinese_title", Entry{
			Creators: []Creator{{Family: "李", Given: "明"}},
			Year:     2025,
			Title:    "深度学习 综述",
		}},
		{"institutional_author", Entry{
			Creators: []Creator{{Literal: "World Health Organization"}},
			Date:     "2023-11-05",
			Title:    "Global Tuberculosis Report",
		}},
		{"missing_author_and_year", Entry{
			Title: "Anonymous Undated Note",
		}},
		{"latex_braced_title", Entry{
			Creators: []Creator{{Family: "Vaswani", Given: "Ashish"}},
			Year:     2017,
			Title:    "{Attention} is All You Need",
		}},
	}

	var b strings.Builder
	for _, tc := range cases {
		key := GenerateKey(tc.entry)
		b.WriteString(tc.label)
		b.WriteString(": ")
		b.WriteString(key)
		b.WriteByte('\n')
	}

	assertGolden(t, "citation_keys.golden", []byte(b.String()))
}

func TestUniqueKey(t *testing.T) {
	used := map[string]bool{}
	var got []string
	for i := 0; i < 30; i++ {
		k := Unique("he2016deep", func(s string) bool { return used[s] })
		used[k] = true
		got = append(got, k)
	}

	if got[0] != "he2016deep" {
		t.Fatalf("first key = %q, want he2016deep", got[0])
	}
	if got[1] != "he2016deepa" {
		t.Fatalf("second key = %q, want he2016deepa", got[1])
	}
	if got[2] != "he2016deepb" {
		t.Fatalf("third key = %q, want he2016deepb", got[2])
	}
	if got[26] != "he2016deepz" {
		t.Fatalf("27th key = %q, want he2016deepz", got[26])
	}
	if got[27] != "he2016deepaa" {
		t.Fatalf("28th key = %q, want he2016deepaa", got[27])
	}
	if got[28] != "he2016deepab" {
		t.Fatalf("29th key = %q, want he2016deepab", got[28])
	}
}

func TestDraftExportGeneratesUniqueTempKeys(t *testing.T) {
	entries := []Entry{
		{Type: TypeArticle, Title: "Deep Learning", Creators: []Creator{{Family: "He", Given: "Kaiming"}}, Year: 2020},
		{Type: TypeArticle, Title: "Deep Learning", Creators: []Creator{{Family: "He", Given: "Kaiming"}}, Year: 2020},
	}
	out, err := ExportBibTeX(entries)
	if err != nil {
		t.Fatalf("ExportBibTeX: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "@article{he2020deep,") || !strings.Contains(s, "@article{he2020deepa,") {
		t.Fatalf("expected unique temporary keys he2020deep and he2020deepa in:\n%s", s)
	}
	if entries[0].CitationKey != "" || entries[1].CitationKey != "" {
		t.Fatalf("draft entries should not be mutated")
	}
}

func TestDraftExportDoesNotStealFormalKey(t *testing.T) {
	draft := Entry{
		Type:     TypeArticle,
		Title:    "Deep Learning Draft",
		Creators: []Creator{{Family: "He", Given: "Kaiming"}},
		Year:     2016,
	}
	formal := Entry{
		Type:        TypeArticle,
		Title:       "Deep Residual Learning",
		Creators:    []Creator{{Family: "He", Given: "Kaiming"}},
		Year:        2016,
		CitationKey: "he2016deep",
	}
	formalA := Entry{
		Type:        TypeArticle,
		Title:       "Another Deep Paper",
		Creators:    []Creator{{Family: "He", Given: "Kaiming"}},
		Year:        2016,
		CitationKey: "he2016deepa",
	}

	assertBibKeyForTitle := func(t *testing.T, out string, wantKey, wantTitle string) {
		t.Helper()
		header := "@article{" + wantKey + ","
		idx := strings.Index(out, header)
		if idx < 0 {
			t.Fatalf("missing key %q in:\n%s", wantKey, out)
		}
		rest := out[idx:]
		if end := strings.Index(rest, "\n}"); end >= 0 {
			rest = rest[:end]
		}
		if !strings.Contains(rest, wantTitle) {
			t.Fatalf("key %q matched wrong entry (want title %q):\n%s", wantKey, wantTitle, rest)
		}
	}

	assertRISKeyForTitle := func(t *testing.T, out string, wantKey, wantTitle string) {
		t.Helper()
		records := strings.Split(strings.TrimSpace(out), "\n\n")
		for _, rec := range records {
			if strings.Contains(rec, "ID  - "+wantKey+"\n") {
				if !strings.Contains(rec, "TI  - "+wantTitle+"\n") {
					t.Fatalf("RIS key %q matched wrong entry (want title %q):\n%s", wantKey, wantTitle, rec)
				}
				return
			}
		}
		t.Fatalf("RIS missing key %q in:\n%s", wantKey, out)
	}

	assertCSLKeyForTitle := func(t *testing.T, out []byte, wantKey, wantTitle string) {
		t.Helper()
		var items []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		if err := json.Unmarshal(out, &items); err != nil {
			t.Fatalf("unmarshal CSL-JSON: %v", err)
		}
		for _, it := range items {
			if it.ID == wantKey {
				if it.Title != wantTitle {
					t.Fatalf("CSL-JSON key %q matched title %q, want %q", wantKey, it.Title, wantTitle)
				}
				return
			}
		}
		t.Fatalf("CSL-JSON missing key %q", wantKey)
	}

	orders := []struct {
		name    string
		entries []Entry
		draftK  string
	}{
		{"draft_before_formal", []Entry{draft, formal}, "he2016deepa"},
		{"formal_before_draft", []Entry{formal, draft}, "he2016deepa"},
		{"draft_before_formal_and_suffixed", []Entry{draft, formal, formalA}, "he2016deepb"},
	}

	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			for _, fmtCase := range []struct {
				name   string
				export func([]Entry) ([]byte, error)
				check  func(*testing.T, []byte, string, string)
			}{
				{
					"BibTeX",
					ExportBibTeX,
					func(t *testing.T, b []byte, k, title string) { assertBibKeyForTitle(t, string(b), k, title) },
				},
				{
					"BibLaTeX",
					ExportBibLaTeX,
					func(t *testing.T, b []byte, k, title string) { assertBibKeyForTitle(t, string(b), k, title) },
				},
				{
					"RIS",
					ExportRIS,
					func(t *testing.T, b []byte, k, title string) { assertRISKeyForTitle(t, string(b), k, title) },
				},
				{
					"CSL-JSON",
					ExportCSLJSON,
					assertCSLKeyForTitle,
				},
			} {
				t.Run(fmtCase.name, func(t *testing.T) {
					out, err := fmtCase.export(ord.entries)
					if err != nil {
						t.Fatalf("%s export: %v", fmtCase.name, err)
					}
					fmtCase.check(t, out, "he2016deep", formal.Title)
					fmtCase.check(t, out, ord.draftK, draft.Title)
					if len(ord.entries) == 3 {
						fmtCase.check(t, out, "he2016deepa", formalA.Title)
					}
				})
			}
		})
	}
}
