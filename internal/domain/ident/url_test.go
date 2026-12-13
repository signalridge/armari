package ident

import "testing"

func TestExtractURLIdentifiers(t *testing.T) {
	tests := []struct {
		name        string
		rawURL      string
		wantDOI     string
		wantArXiv   string
		wantVersion string
	}{
		{
			name:    "acm doi url with query",
			rawURL:  "https://dl.acm.org/doi/10.1145/3442188.3445922?cid=123",
			wantDOI: "10.1145/3442188.3445922",
		},
		{
			name:    "wiley percent-encoded doi",
			rawURL:  "https://onlinelibrary.wiley.com/doi/10.1002%2Fadma.202000001#sec1",
			wantDOI: "10.1002/adma.202000001",
		},
		{
			name:    "springer article doi",
			rawURL:  "https://link.springer.com/article/10.1007/s11263-024-02164-x",
			wantDOI: "10.1007/s11263-024-02164-x",
		},
		{
			name:    "springer pdf url strips trailing .pdf",
			rawURL:  "https://link.springer.com/content/pdf/10.1007/s11263-024-02164-x.pdf",
			wantDOI: "10.1007/s11263-024-02164-x",
		},
		{
			name:    "biorxiv content url trims view suffix",
			rawURL:  "https://www.biorxiv.org/content/10.1101/2023.01.01.522400v1.full.pdf",
			wantDOI: "10.1101/2023.01.01.522400",
		},
		{
			name:        "arxiv abs with version",
			rawURL:      "https://arxiv.org/abs/2401.12345v2",
			wantArXiv:   "2401.12345",
			wantVersion: "v2",
		},
		{
			name:      "arxiv pdf url",
			rawURL:    "https://arxiv.org/pdf/2401.12345.pdf",
			wantArXiv: "2401.12345",
		},
		{
			name:      "arxiv doi url extracts both",
			rawURL:    "https://doi.org/10.48550/arXiv.2401.12345",
			wantDOI:   "10.48550/arxiv.2401.12345",
			wantArXiv: "2401.12345",
		},
		{
			name:   "ieee numeric document url has no doi",
			rawURL: "https://ieeexplore.ieee.org/document/9876543/",
		},
		{
			name:   "invalid non-http url",
			rawURL: "not a url",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractURLIdentifiers(tc.rawURL)
			if got.DOI != tc.wantDOI || got.ArXivID != tc.wantArXiv || got.ArXivVersion != tc.wantVersion {
				t.Fatalf("ExtractURLIdentifiers(%q) = %+v, want doi=%q arxiv=%q ver=%q",
					tc.rawURL, got, tc.wantDOI, tc.wantArXiv, tc.wantVersion)
			}
		})
	}
}
