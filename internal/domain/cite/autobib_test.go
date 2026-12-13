package cite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutoBibAtomicWriteAndExternalModificationDetection(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "refs", "folder.bib")

	entries := []Entry{
		{
			ID:          "p-1",
			Type:        TypeArticle,
			Title:       "Deep Residual Learning",
			Creators:    []Creator{{Family: "He", Given: "Kaiming", Role: RoleAuthor}},
			Year:        2016,
			Venue:       "CVPR",
			CitationKey: "he2016deep",
		},
	}

	// 1. Fresh non-existent target writes atomically.
	res1, err := SyncBibTarget(target, "", entries)
	if err != nil {
		t.Fatalf("SyncBibTarget initial: %v", err)
	}
	if !res1.Written || res1.Paused || res1.SHA256 == "" {
		t.Fatalf("unexpected initial sync result: %+v", res1)
	}
	data1, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data1), "he2016deep") {
		t.Fatalf("expected written bibtex at %s, got err=%v content=%q", target, err, string(data1))
	}

	// 2. Unchanged entries -> no-op write (Written=false).
	res2, err := SyncBibTarget(target, res1.SHA256, entries)
	if err != nil {
		t.Fatalf("SyncBibTarget unchanged: %v", err)
	}
	if res2.Written || res2.Paused || res2.SHA256 != res1.SHA256 {
		t.Fatalf("expected no-op sync when unchanged, got %+v", res2)
	}

	// 3. Updated entries with matching on-disk hash -> atomic rewrite.
	entries2 := append(entries, Entry{
		ID:          "p-2",
		Type:        TypePreprint,
		Title:       "Attention Is All You Need",
		Creators:    []Creator{{Family: "Vaswani", Given: "Ashish", Role: RoleAuthor}},
		Year:        2017,
		CitationKey: "vaswani2017attention",
	})
	res3, err := SyncBibTarget(target, res1.SHA256, entries2)
	if err != nil {
		t.Fatalf("SyncBibTarget updated: %v", err)
	}
	if !res3.Written || res3.Paused || res3.SHA256 == res1.SHA256 {
		t.Fatalf("expected atomic rewrite on change, got %+v", res3)
	}

	// 4. External modification detected by hash -> paused, file NOT overwritten!
	externalContent := "% user hand-edited bib file\n@misc{custom2025, title={Custom}}\n"
	if err := os.WriteFile(target, []byte(externalContent), 0o644); err != nil {
		t.Fatalf("simulate external edit: %v", err)
	}
	res4, err := SyncBibTarget(target, res3.SHA256, entries)
	if err != nil {
		t.Fatalf("SyncBibTarget external mod: %v", err)
	}
	if !res4.Paused || res4.Written || res4.PauseReason != "external_modification" {
		t.Fatalf("expected paused on external modification, got %+v", res4)
	}
	after, _ := os.ReadFile(target)
	if string(after) != externalContent {
		t.Fatalf("externally modified file was overwritten! got %q", string(after))
	}
}
