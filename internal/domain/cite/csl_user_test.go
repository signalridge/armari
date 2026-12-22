package cite

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testUserCSL = `<?xml version="1.0" encoding="utf-8"?>
<style xmlns="http://purl.org/net/xbiblio/csl" class="in-text" version="1.0" default-locale="en-US">
  <info><title>Test Journal</title><id>http://www.zotero.org/styles/test-journal</id>
    <category citation-format="author"/><updated>2026-01-01T00:00:00+00:00</updated></info>
  <citation><layout prefix="[" suffix="]"><names variable="author"><name form="short"/></names></layout></citation>
  <bibliography><layout suffix="!"><text variable="title"/></layout></bibliography>
</style>`

func TestUserStylesLifecycle(t *testing.T) {
	src := filepath.Join(t.TempDir(), "Downloaded Style.csl")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "styles")
	styles := NewUserStyles(dir)
	if got := styles.List(); len(got) != 0 {
		t.Fatalf("styles in a missing directory: %+v", got)
	}

	write(testUserCSL)
	info, err := styles.Add(src)
	if err != nil || info.ID != "test-journal" || info.Title != "Test Journal" || info.Category != "author" {
		t.Fatalf("Add = %+v, %v", info, err)
	}
	entries := []Entry{{ID: "p1", Type: TypeArticle, Title: "A Title", Creators: []Creator{{Family: "Doe", Given: "Jane", Role: "author"}}}}
	res, err := styles.Format("Test-Journal", "", entries, CSLFormatOptions{})
	if err != nil || res.Style != "test-journal" || strings.TrimSpace(res.Text) != "A Title!" {
		t.Fatalf("Format = %+v, %v", res, err)
	}
	if res, err := styles.Format("apa", "", entries, CSLFormatOptions{}); err != nil || res.Style != StyleAPA {
		t.Fatalf("bundled style = %+v, %v", res, err)
	}

	// Adding a newer copy replaces the style in use.
	write(strings.Replace(testUserCSL, `suffix="!"`, `suffix="?"`, 1))
	if _, err := styles.Add(src); err != nil {
		t.Fatal(err)
	}
	if res, err := styles.Format("test-journal", "", entries, CSLFormatOptions{}); err != nil || strings.TrimSpace(res.Text) != "A Title?" {
		t.Fatalf("Format after update = %+v, %v", res, err)
	}

	// A broken file dropped into the directory is ignored.
	if err := os.WriteFile(filepath.Join(dir, "broken.csl"), []byte("<style"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := styles.List(); len(got) != 1 || got[0].ID != "test-journal" {
		t.Fatalf("List = %+v", got)
	}

	for name, content := range map[string]string{
		"not xml":   "hello",
		"no title":  strings.Replace(testUserCSL, "Test Journal", "", 1),
		"dependent": `<style xmlns="http://purl.org/net/xbiblio/csl" version="1.0"><info><title>Dep</title><id>http://www.zotero.org/styles/dep</id><link href="http://www.zotero.org/styles/ieee" rel="independent-parent"/></info></style>`,
	} {
		write(content)
		if _, err := styles.Add(src); !errors.Is(err, ErrInvalidCSLStyle) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	write(strings.Replace(testUserCSL, "styles/test-journal", "styles/ieee", 1))
	if _, err := styles.Add(src); !errors.Is(err, ErrCSLStyleBundled) {
		t.Errorf("replacing a bundled style: %v", err)
	}

	if err := styles.Remove("../test-journal"); !errors.Is(err, ErrCSLStyleNotFound) {
		t.Errorf("Remove outside the directory: %v", err)
	}
	if err := styles.Remove("ieee"); !errors.Is(err, ErrCSLStyleBundled) {
		t.Errorf("Remove bundled: %v", err)
	}
	if err := styles.Remove("test-journal"); err != nil || styles.Resolve("test-journal") != "" {
		t.Errorf("Remove: %v", err)
	}
	var none *UserStyles
	if none.Resolve("ieee") != StyleIEEE || none.Resolve("other") != "" || none.List() != nil {
		t.Error("nil UserStyles must serve bundled styles only")
	}
}
