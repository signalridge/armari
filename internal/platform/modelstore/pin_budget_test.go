package modelstore

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestCatalogPinsAndBudgets(t *testing.T) {
	specs := Catalog()
	if len(specs) != 4 {
		t.Fatalf("expected 4 catalog specs, got %d", len(specs))
	}

	seen := map[string]bool{}
	for _, spec := range specs {
		if seen[spec.CanonicalID] {
			t.Fatalf("duplicate canonical ID %q", spec.CanonicalID)
		}
		seen[spec.CanonicalID] = true

		if strings.TrimSpace(spec.ModelRevision) == "" {
			t.Fatalf("%s must have a non-empty ModelRevision", spec.CanonicalID)
		}
		if strings.TrimSpace(spec.UpstreamRevision) == "" || len(spec.UpstreamRevision) != 40 {
			t.Fatalf("%s must have a 40-char pinned git commit UpstreamRevision, got %q", spec.CanonicalID, spec.UpstreamRevision)
		}
		if len(spec.ExpectedFiles) == 0 {
			t.Fatalf("%s has empty ExpectedFiles", spec.CanonicalID)
		}
		var totalBytes int64
		for _, ef := range spec.ExpectedFiles {
			if !IsSafeCacheRelativePath(ef.Path) {
				t.Fatalf("%s has unsafe file path %q", spec.CanonicalID, ef.Path)
			}
			if ef.Size <= 0 || ef.Size > MaxModelDownloadFileBytes {
				t.Fatalf("%s file %s size %d outside (0, %d]", spec.CanonicalID, ef.Path, ef.Size, MaxModelDownloadFileBytes)
			}
			decoded, err := hex.DecodeString(ef.SHA256)
			if err != nil || len(decoded) != 32 || ef.SHA256 != strings.ToLower(ef.SHA256) {
				t.Fatalf("%s file %s invalid lowercase sha256 %q", spec.CanonicalID, ef.Path, ef.SHA256)
			}
			totalBytes += ef.Size
		}
		if totalBytes > MaxModelDownloadTotalBytes {
			t.Fatalf("%s total size %d exceeds budget %d", spec.CanonicalID, totalBytes, MaxModelDownloadTotalBytes)
		}
		for _, req := range spec.RequiredFiles {
			if _, ok := ExpectedFile(spec.ExpectedFiles, req); !ok {
				t.Fatalf("%s required file %q missing from ExpectedFiles", spec.CanonicalID, req)
			}
		}
	}
}

func TestProfileResolution(t *testing.T) {
	cases := []struct {
		query     string
		wantName  string
		wantModel string
		wantDim   int
		wantLow   bool
	}{
		{query: "fast", wantName: "fast", wantModel: DefaultFastModel, wantDim: 256, wantLow: false},
		{query: "potion-multilingual-128M", wantName: "fast", wantModel: DefaultFastModel, wantDim: 256, wantLow: false},
		{query: "quality", wantName: "quality", wantModel: DefaultQualityModel, wantDim: 384, wantLow: true},
		{query: "multilingual-e5-small", wantName: "quality", wantModel: DefaultQualityModel, wantDim: 384, wantLow: true},
		{query: "max", wantName: "max", wantModel: DefaultMaxModel, wantDim: 1024, wantLow: true},
		{query: "BAAI/bge-m3", wantName: "max", wantModel: DefaultMaxModel, wantDim: 1024, wantLow: true},
	}

	for _, tc := range cases {
		p, ok := ResolveProfile(tc.query)
		if !ok {
			t.Fatalf("ResolveProfile(%q) failed", tc.query)
		}
		if p.Name != tc.wantName || p.Model != tc.wantModel || p.Dimension != tc.wantDim || p.LowPriority != tc.wantLow {
			t.Fatalf("ResolveProfile(%q) = %+v, want name=%s model=%s dim=%d low=%v",
				tc.query, p, tc.wantName, tc.wantModel, tc.wantDim, tc.wantLow)
		}
	}

	if _, ok := ResolveProfile(DefaultRerankerModel); ok {
		t.Fatalf("reranker %s must not resolve as an embedding profile", DefaultRerankerModel)
	}
	rSpec, ok := LookupSpec("bge-reranker-base")
	if !ok || rSpec.Kind != KindReranker {
		t.Fatalf("expected reranker lookup to succeed, got %+v ok=%v", rSpec, ok)
	}
}
