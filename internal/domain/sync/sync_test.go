package sync

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestDeterministicJSONAndSharding(t *testing.T) {
	t.Parallel()
	p := SyncPaper{
		ID:         "0193a7c2-0000-7000-8000-0000000000ab",
		Title:      "Deterministic Sync <Test> & More",
		Status:     model.StatusOK,
		Type:       "article",
		ReadStatus: model.ReadUnread,
		AddedAt:    1700000000123,
		UpdatedAt:  1700000000456,
		Extra: map[string]any{
			"z_key": 1,
			"a_key": "hello",
		},
		Creators:    []SyncCreator{},
		Tags:        []SyncTagRef{},
		Collections: []string{},
		Attachments: []SyncAttachment{},
	}

	b1, err := MarshalDeterministicJSON(p)
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON 1: %v", err)
	}
	b2, err := MarshalDeterministicJSON(p)
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON 2: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("non-deterministic JSON output:\n%s\nvs\n%s", b1, b2)
	}
	s := string(b1)
	if !strings.HasSuffix(s, "\n") || strings.HasSuffix(s, "\n\n") {
		t.Fatalf("expected single trailing newline, got: %q", s[max(0, len(s)-10):])
	}
	if !strings.Contains(s, `"Deterministic Sync <Test> & More"`) {
		t.Fatalf("expected unescaped HTML chars in JSON, got:\n%s", s)
	}
	// Verify lexicographic key order: "a_key" before "z_key", "abstract" before "title".
	if strings.Index(s, `"a_key"`) > strings.Index(s, `"z_key"`) {
		t.Fatalf("expected extra keys sorted lexicographically:\n%s", s)
	}
	if strings.Index(s, `"abstract"`) > strings.Index(s, `"title"`) {
		t.Fatalf("expected top-level keys sorted lexicographically:\n%s", s)
	}

	if got := PaperShard(p.ID); got != "ab" {
		t.Fatalf("PaperShard = %q, want ab", got)
	}
}

func TestShardingScale20k(t *testing.T) {
	t.Parallel()
	const totalPapers = 20000
	buckets := make(map[string]int, 256)
	for i := 0; i < totalPapers; i++ {
		u, err := uuid.NewV7()
		if err != nil {
			t.Fatalf("uuid.NewV7: %v", err)
		}
		buckets[PaperShard(u.String())]++
	}
	if len(buckets) > 256 {
		t.Fatalf("too many shard dirs: %d", len(buckets))
	}
	maxPerShard := 0
	for _, cnt := range buckets {
		if cnt > maxPerShard {
			maxPerShard = cnt
		}
	}
	if maxPerShard >= 10000 {
		t.Fatalf("max entries in one shard dir = %d, want < 10000", maxPerShard)
	}
	// Up to 4 synced files per paper (paper.json, annotations.json, extraction-edits.json, pdf) => <= 80,000 < 100,000.
	if totalPapers*4 >= 100000 {
		t.Fatalf("projected file count >= 100000")
	}
}
