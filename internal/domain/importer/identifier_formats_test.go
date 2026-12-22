package importer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestParseIdentifierPMID(t *testing.T) {
	for _, in := range []string{"PMID: 31487196", "pmid:31487196", "https://pubmed.ncbi.nlm.nih.gov/31487196/"} {
		got, err := ParseIdentifier(in)
		if err != nil || got.PMID != "31487196" || got.DOI != "" || got.ArXivID != "" || got.DedupeKeyPart() != "pmid:31487196" {
			t.Errorf("ParseIdentifier(%q) = %+v, %v", in, got, err)
		}
	}
	if got, err := ParseIdentifier("31487196"); err == nil {
		t.Errorf("a bare number must not be read as a PMID: %+v", got)
	}
}

func TestParseBibliographyDetectsEndNote(t *testing.T) {
	const enw = "%0 Journal Article\n%T Attention in the brain\n%A Lindsay, Grace\n%D 2019\n"
	batch, err := ParseBibliography(BibFormatAuto, "scholar.enw", enw, ImportOptions{})
	if err != nil || len(batch.Entries) != 1 {
		t.Fatalf("ParseBibliography = %+v, %v", batch, err)
	}
}

func TestImportZoteroUsesBetterBibTeXKeys(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sqlitePath := filepath.Join(dir, "zotero.sqlite")
	createFullZotero7FixtureDB(t, sqlitePath)

	before, err := ImportZoteroSQLite(ctx, sqlitePath, ZoteroImportOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var target ZoteroItem
	for _, it := range before.Items {
		if it.PreferredKey == "" {
			target = it
		}
	}
	if target.ZoteroKey == "" {
		t.Fatal("fixture has no item without a citation key")
	}

	bbt, err := sql.Open("sqlite", filepath.Join(dir, "better-bibtex.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer bbt.Close()
	if _, err := bbt.Exec(`CREATE TABLE citationkey (itemID INTEGER, itemKey TEXT, libraryID INTEGER, citationKey TEXT, pinned INTEGER);
		INSERT INTO citationkey SELECT 1, ?, 1, 'generated2023key', 0;
		INSERT INTO citationkey SELECT 2, ?, 99, 'otherLibrary', 0;`, target.ZoteroKey, target.ZoteroKey); err != nil {
		t.Fatal(err)
	}
	after, err := ImportZoteroSQLite(ctx, sqlitePath, ZoteroImportOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	pinned := false
	for _, it := range after.Items {
		if it.ZoteroKey == target.ZoteroKey && it.PreferredKey != "generated2023key" {
			t.Errorf("item %s key = %q, want the Better BibTeX key", it.ZoteroKey, it.PreferredKey)
		}
		pinned = pinned || it.PreferredKey == "vaswani2017attention"
	}
	if !pinned {
		t.Error("the key pinned in Extra was lost")
	}
}
