package ident

import (
	"reflect"
	"testing"
)

func TestNormalizeDOI(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{name: "bare", input: "10.1145/3442188.3445922", want: "10.1145/3442188.3445922", wantOK: true},
		{name: "uppercase", input: "10.1109/CVPR.2021.00123", want: "10.1109/cvpr.2021.00123", wantOK: true},
		{name: "https doi.org", input: "https://doi.org/10.1038/s41586-021-03819-2", want: "10.1038/s41586-021-03819-2", wantOK: true},
		{name: "http dx.doi.org", input: "http://dx.doi.org/10.1007/978-3-030-58536-5_12", want: "10.1007/978-3-030-58536-5_12", wantOK: true},
		{name: "doi scheme with space", input: "DOI: 10.18653/v1/2021.acl-long.1", want: "10.18653/v1/2021.acl-long.1", wantOK: true},
		{name: "trailing punct", input: "https://doi.org/10.1145/3442188.3445922.", want: "10.1145/3442188.3445922", wantOK: true},
		{name: "internal parens", input: "10.1016/S0010-0277(02)00174-9", want: "10.1016/s0010-0277(02)00174-9", wantOK: true},
		{name: "subdivided registrant", input: "10.1000.10/abc", want: "10.1000.10/abc", wantOK: true},
		{name: "wrapped line", input: "https://doi.org/10.1145/\n3442188.3445922", want: "10.1145/3442188.3445922", wantOK: true},
		{name: "space after slash", input: "10.1145/ 3442188.3445922", want: "10.1145/3442188.3445922", wantOK: true},
		// Negative cases
		{name: "prose after doi", input: "10.1145/3442188 On the Dangers", wantOK: false},
		{name: "empty", input: "", wantOK: false},
		{name: "short registrant", input: "10.123/456", wantOK: false},
		{name: "leading zero registrant", input: "10.0001/abc", wantOK: false},
		{name: "no slash", input: "10.1234.5678", wantOK: false},
		{name: "empty suffix", input: "10.1234/", wantOK: false},
		{name: "punct only suffix", input: "10.1234/...", wantOK: false},
		{name: "non doi prefix", input: "11.1234/abc", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizeDOI(tc.input)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("NormalizeDOI(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestFindDOIs(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "url and dx forms",
			text: "Published at https://doi.org/10.1145/3442188.3445922 and http://dx.doi.org/10.1109/CVPR.2021.00123.",
			want: []string{"10.1145/3442188.3445922", "10.1109/cvpr.2021.00123"},
		},
		{
			name: "trailing punctuation and enclosing brackets",
			text: "See (10.1016/S0010-0277(02)00174-9). Also [https://doi.org/10.1038/nature14539]; and doi: 10.1126/science.1234567!",
			want: []string{"10.1016/s0010-0277(02)00174-9", "10.1038/nature14539", "10.1126/science.1234567"},
		},
		{
			name: "cross-line wrap after slash and hyphen",
			text: "DOI: 10.1145/\n  3442188.3445922\nPrint: 10.1007/978-3-030-\n58536-5_12.",
			want: []string{"10.1145/3442188.3445922", "10.1007/978-3-030-58536-5_12"},
		},
		{
			name: "soft-hyphen cross-line wrap",
			text: "DOI: 10.1109/TPAMI.\u00ad\n2024.1234567.",
			want: []string{"10.1109/tpami.2024.1234567"},
		},
		{
			name: "cross-line wrap after doi.org and dot",
			text: "Available at https://doi.org/\n10.1109/CVPR.\n2021.00123\nAbstract",
			want: []string{"10.1109/cvpr.2021.00123"},
		},
		{
			name: "sentence period before next line prose does not join",
			text: "We follow 10.1145/3442188.\nIn this paper, we propose a new method.",
			want: []string{"10.1145/3442188"},
		},
		{
			name: "deduplicates repeated DOIs",
			text: "doi:10.48550/arXiv.2106.15147 and https://doi.org/10.48550/ARXIV.2106.15147",
			want: []string{"10.48550/arxiv.2106.15147"},
		},
		{
			name: "negative lookalike strings",
			text: "IP 10.192.168.1/24, version 10.123/456, ratio 10.0001/200, embedded 210.1000/abc, dotted 1.10.1000/abc, empty 10.1234/",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FindDOIs(tc.text)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("FindDOIs() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFindDOIMatchesPositionsAndReferences(t *testing.T) {
	text := `Paper Title
DOI: https://doi.org/10.1145/3442188.3445922
Abstract: We study neural rendering.

References
[1] Vaswani et al. Attention Is All You Need. https://doi.org/10.5555/3295222.3295349.
`
	matches := FindDOIMatches(text)
	if len(matches) != 2 {
		t.Fatalf("got %d matches, want 2: %+v", len(matches), matches)
	}
	refOff := ReferencesOffset(text)
	if refOff <= 0 {
		t.Fatalf("expected valid ReferencesOffset, got %d", refOff)
	}

	if matches[0].DOI != "10.1145/3442188.3445922" {
		t.Errorf("match[0].DOI = %q", matches[0].DOI)
	}
	if matches[0].Start >= refOff {
		t.Errorf("match[0] should be before references (%d >= %d)", matches[0].Start, refOff)
	}
	if text[matches[0].Start:matches[0].End] != matches[0].Raw {
		t.Errorf("match[0] span mismatch: %q != %q", text[matches[0].Start:matches[0].End], matches[0].Raw)
	}

	if matches[1].DOI != "10.5555/3295222.3295349" {
		t.Errorf("match[1].DOI = %q", matches[1].DOI)
	}
	if matches[1].Start < refOff {
		t.Errorf("match[1] should be inside references (%d < %d)", matches[1].Start, refOff)
	}
	if text[matches[1].Start:matches[1].End] != matches[1].Raw {
		t.Errorf("match[1] span mismatch: %q != %q", text[matches[1].Start:matches[1].End], matches[1].Raw)
	}
}

func TestNormalizeArXiv(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantID      string
		wantVersion string
		wantOK      bool
	}{
		{name: "new bare", input: "2106.15147", wantID: "2106.15147", wantVersion: "", wantOK: true},
		{name: "new with version", input: "2106.15147v2", wantID: "2106.15147", wantVersion: "v2", wantOK: true},
		{name: "new 4-digit 2012", input: "1205.4321v1", wantID: "1205.4321", wantVersion: "v1", wantOK: true},
		{name: "new url pdf", input: "https://arxiv.org/pdf/2401.12345v3.pdf", wantID: "2401.12345", wantVersion: "v3", wantOK: true},
		{name: "new filename", input: "2401.12345v2.pdf", wantID: "2401.12345", wantVersion: "v2", wantOK: true},
		{name: "watermark", input: "arXiv:2106.15147v2 [cs.LG] 15 Jun 2021", wantID: "2106.15147", wantVersion: "v2", wantOK: true},
		{name: "old hep-th", input: "hep-th/9901001", wantID: "hep-th/9901001", wantVersion: "", wantOK: true},
		{name: "old math.AG with version", input: "arXiv:math.AG/0601001v2", wantID: "math.AG/0601001", wantVersion: "v2", wantOK: true},
		{name: "old uppercase prefix", input: "HEP-TH/9901001V1", wantID: "hep-th/9901001", wantVersion: "v1", wantOK: true},
		// Negative cases
		{name: "empty", input: "", wantOK: false},
		{name: "invalid month", input: "2113.15147", wantOK: false},
		{name: "pre-2007 new style", input: "0601.1234", wantOK: false},
		{name: "4-digit after 2015", input: "2106.1514", wantOK: false},
		{name: "5-digit before 2015", input: "1401.12345", wantOK: false},
		{name: "v0 invalid", input: "2106.15147v0", wantOK: false},
		{name: "unknown old archive", input: "foobar/9901001", wantOK: false},
		{name: "old zero sequence", input: "hep-th/9901000", wantOK: false},
		{name: "trailing garbage", input: "2106.15147 extra", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, ver, ok := NormalizeArXiv(tc.input)
			if ok != tc.wantOK || id != tc.wantID || ver != tc.wantVersion {
				t.Fatalf("NormalizeArXiv(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.input, id, ver, ok, tc.wantID, tc.wantVersion, tc.wantOK)
			}
		})
	}
}

func TestFindArXivIDs(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []ArXivID
	}{
		{
			name: "watermark format",
			text: "arXiv:2106.15147v2 [cs.LG] 15 Jun 2021\nTitle Here",
			want: []ArXivID{
				{
					ID:       "2106.15147",
					Version:  "v2",
					Category: "cs.LG",
					Date:     "15 Jun 2021",
					Raw:      "arXiv:2106.15147v2 [cs.LG] 15 Jun 2021",
					Start:    0,
					End:      38,
				},
			},
		},
		{
			name: "multiline watermark format",
			text: "arXiv:2106.15147v2\n[cs.LG]\n15 Jun 2021\nTitle Here",
			want: []ArXivID{
				{
					ID:       "2106.15147",
					Version:  "v2",
					Category: "cs.LG",
					Date:     "15 Jun 2021",
					Raw:      "arXiv:2106.15147v2\n[cs.LG]\n15 Jun 2021",
					Start:    0,
					End:      38,
				},
			},
		},
		{
			name: "old-style and new-style in text",
			text: "Compare hep-th/9901001 and math.AG/0601001v1 with https://arxiv.org/abs/2305.01234.",
			want: []ArXivID{
				{ID: "hep-th/9901001", Raw: "hep-th/9901001", Start: 8, End: 22},
				{ID: "math.AG/0601001", Version: "v1", Raw: "math.AG/0601001v1", Start: 27, End: 44},
				{ID: "2305.01234", Raw: "https://arxiv.org/abs/2305.01234", Start: 50, End: 82},
			},
		},
		{
			name: "arxiv DOI also yields arXiv ID",
			text: "DOI: 10.48550/arXiv.2106.15147",
			want: []ArXivID{
				{ID: "2106.15147", Raw: "arXiv.2106.15147", Start: 14, End: 30},
			},
		},
		{
			name: "non-arxiv DOI numeric suffix does not false positive",
			text: "DOI: 10.1109/ICDM.2012.00123 and 10.1145/2012.12345",
			want: nil,
		},
		{
			name: "non-arxiv path and lookalike numbers",
			text: "Path http://example.com/cs/0601001, float 1234.56789, version 2106.15147.3, long 2106.151478",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FindArXivIDs(tc.text)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("FindArXivIDs() =\n  %+v\nwant:\n  %+v", got, tc.want)
			}
			for _, item := range got {
				if tc.text[item.Start:item.End] != item.Raw {
					t.Errorf("span mismatch: text[%d:%d]=%q != Raw=%q",
						item.Start, item.End, tc.text[item.Start:item.End], item.Raw)
				}
			}
		})
	}
}

func TestIsArXivDOI(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"10.48550/arxiv.2301.00001", true},
		{"10.48550/arXiv.2301.00001v2", true},
		{"  10.48550/ARXIV.hep-th/9901001  ", true},
		{"10.1145/1234567.1234568", false},
		{"", false},
	} {
		if got := IsArXivDOI(tc.in); got != tc.want {
			t.Errorf("IsArXivDOI(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
