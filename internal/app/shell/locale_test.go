package shell

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/egoist/mygo/i18n"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/locales"
)

func TestResolveShellConfigLanguage(t *testing.T) {
	cases := []struct {
		raw          string
		wantChosen   string
		wantResolved string
	}{
		{"", "", ""},
		{"system", "", ""},
		{"AUTO", "", ""},
		{"en", "en", "en"},
		{"en-GB", "en", "en"},
		{"zh", "zh-Hans", "zh-Hans"},
		{"zh-CN", "zh-Hans", "zh-Hans"},
		{"zh-Hans", "zh-Hans", "zh-Hans"},
		{"zh-TW", "zh-Hant", "zh-Hant"},
		{"zh-HK", "zh-Hant", "zh-Hant"},
		{"zh-MO", "zh-Hant", "zh-Hant"},
		{"zh-Hant", "zh-Hant", "zh-Hant"},
		{"zh_TW.UTF-8", "zh-Hant", "zh-Hant"},
		{"zh-Hans-HK", "zh-Hans", "zh-Hans"},
		{"ja", "ja", "ja"},
		{"ja-JP", "ja", "ja"},
		{"ja_JP.UTF-8", "ja", "ja"},
		{"de", "de", "de"},
		{"de-DE", "de", "de"},
		{"de-AT", "de", "de"},
		{"de_AT.UTF-8", "de", "de"},
		// Unsupported explicit preferences (including removed Arabic) fall back to English.
		{"ar", "en", "en"},
		{"ar-SA", "en", "en"},
		{"fr", "en", "en"},
		{"invalid!!!", "en", "en"},
	}
	for _, tc := range cases {
		chosen, resolved := resolveShellConfigLanguage(tc.raw)
		if chosen != tc.wantChosen || resolved != tc.wantResolved {
			t.Errorf("resolveShellConfigLanguage(%q) = (%q, %q), want (%q, %q)", tc.raw, chosen, resolved, tc.wantChosen, tc.wantResolved)
		}
	}
}

func TestApplyConfiguredUILanguageFromConfigToml(t *testing.T) {
	t.Setenv("MYGO_LOCALE", "")

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	mgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer mgr.Close()

	// Default ui.language = "system" clears explicit locale override ("").
	var applied []string
	applyConfiguredUILanguage(mgr, func(tag string) { applied = append(applied, tag) })
	if len(applied) != 1 || applied[0] != "" {
		t.Fatalf("default applied = %v, want [\"\"]", applied)
	}

	// Explicit ui.language across all 5 languages (and regional forms) resolves canonically.
	for _, tc := range []struct {
		cfgVal string
		want   string
	}{
		{"en", "en"},
		{"ja-JP", "ja"},
		{"de-DE", "de"},
		{"zh-TW", "zh-Hant"},
		{"zh-Hans", "zh-Hans"},
		// Unsupported explicit language falls back to English ("en").
		{"ar", "en"},
		{"fr", "en"},
	} {
		rev := mgr.Snapshot().Revision
		if _, err := mgr.Apply(context.Background(), map[string]any{"ui.language": tc.cfgVal}, rev); err != nil {
			t.Fatalf("Apply ui.language=%q: %v", tc.cfgVal, err)
		}
		applied = nil
		applyConfiguredUILanguage(mgr, func(tag string) { applied = append(applied, tag) })
		if len(applied) != 1 || applied[0] != tc.want {
			t.Fatalf("cfg %q applied = %v, want [%q]", tc.cfgVal, applied, tc.want)
		}
	}

	// MYGO_LOCALE override prevents config.toml from overwriting debug locale.
	t.Setenv("MYGO_LOCALE", "en-XA")
	applied = nil
	applyConfiguredUILanguage(mgr, func(tag string) { applied = append(applied, tag) })
	if len(applied) != 0 {
		t.Fatalf("expected MYGO_LOCALE override to suppress apply, got %v", applied)
	}
}

func TestCatalogAndAutonymsForAllFiveLanguages(t *testing.T) {
	want := []string{"en", "zh-Hans", "zh-Hant", "ja", "de"}
	langs := locales.Catalog.Languages()
	if slices.Contains(langs, "ar") {
		t.Fatalf("locales.Catalog.Languages() = %v, must not include removed 'ar'", langs)
	}
	for _, tag := range want {
		if !slices.Contains(langs, tag) {
			t.Errorf("locales.Catalog.Languages() = %v, missing %q", langs, tag)
		}
		if autonym := i18n.Autonym(tag); autonym == "" {
			t.Errorf("i18n.Autonym(%q) is empty", tag)
		}
		msgs := locales.In(tag)
		if msgs.MenuFile() == "" || msgs.MenuFile() == "menuFile" {
			t.Errorf("MenuFile(%q) = %q", tag, msgs.MenuFile())
		}
		if msgs.SchemaMismatchQuit() == "" || msgs.SchemaMismatchQuit() == "schemaMismatchQuit" {
			t.Errorf("SchemaMismatchQuit(%q) = %q", tag, msgs.SchemaMismatchQuit())
		}
		if menu := buildAppMenuWithOverrides(context.Background(), msgs, nil, nil, nil); menu == nil {
			t.Errorf("buildAppMenuWithOverrides(%q) returned nil", tag)
		}
	}

	// Unsupported locale falls back to English in Go catalog.
	if got := locales.In("fr").NavSettings(); got != "Settings" {
		t.Fatalf("locales.In(\"fr\").NavSettings() = %q, want \"Settings\"", got)
	}
	if got := locales.In("ar").NavSettings(); got != "Settings" {
		t.Fatalf("locales.In(\"ar\").NavSettings() = %q, want \"Settings\"", got)
	}
	if got := locales.In("ja-JP").NavSettings(); got != "設定" {
		t.Fatalf("locales.In(\"ja-JP\").NavSettings() = %q, want \"設定\"", got)
	}
	if got := locales.In("de-AT").NavSettings(); got != "Einstellungen" {
		t.Fatalf("locales.In(\"de-AT\").NavSettings() = %q, want \"Einstellungen\"", got)
	}
	if got := locales.In("zh-TW").NavSettings(); got != "設定" {
		t.Fatalf("locales.In(\"zh-TW\").NavSettings() = %q, want \"設定\"", got)
	}

	// Partial catalog falls back per missing key to English source.
	partialFS := fstest.MapFS{
		"en.json": &fstest.MapFile{Data: []byte(`{"@@locale":"en","hello":"Hello","onlyEn":"English only"}`)},
		"ja.json": &fstest.MapFile{Data: []byte(`{"@@locale":"ja","hello":"こんにちは"}`)},
	}
	cat, err := i18n.NewCatalog(partialFS, "en")
	if err != nil {
		t.Fatalf("i18n.NewCatalog: %v", err)
	}
	if got := cat.Format("ja", "hello", nil); got != "こんにちは" {
		t.Fatalf("partial cat ja hello = %q, want こんにちは", got)
	}
	if got := cat.Format("ja", "onlyEn", nil); got != "English only" {
		t.Fatalf("partial cat ja missing key = %q, want 'English only'", got)
	}
}
