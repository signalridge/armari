package ops_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
)

type testLocaleBackend struct {
	active  string
	applied []string
}

func (b *testLocaleBackend) ActiveLanguage() string {
	if b.active != "" {
		return b.active
	}
	return "en"
}

func (b *testLocaleBackend) ApplyLanguage(tag string) (string, error) {
	b.applied = append(b.applied, tag)
	if tag == "system" {
		return b.ActiveLanguage(), nil
	}
	return tag, nil
}

func (b *testLocaleBackend) SupportedLanguages() []ops.LocaleOptionView {
	return []ops.LocaleOptionView{
		{Tag: "en", Label: "English"},
		{Tag: "zh-Hans", Label: "简体中文"},
		{Tag: "zh-Hant", Label: "繁體中文"},
		{Tag: "ja", Label: "日本語"},
		{Tag: "de", Label: "Deutsch"},
		{Tag: "system", Label: "System"},
	}
}

func TestLocaleFiveLanguagesAndConfigFallback(t *testing.T) {
	ctx := context.Background()
	bus := event.NewBus(event.Options{})
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()

	backend := &testLocaleBackend{active: "zh-Hans"}
	reg := op.NewRegistry()
	if err := ops.RegisterLocale(reg, ops.LocaleDeps{Config: cfgMgr, Locale: backend, Bus: bus}); err != nil {
		t.Fatalf("RegisterLocale: %v", err)
	}
	owner := localOwnerCaller()

	// All 5 UI languages (and common region/POSIX variants) must normalize and persist to config.toml.
	cases := []struct {
		input string
		want  string
	}{
		{"en", "en"},
		{"en-GB", "en"},
		{"zh-Hans", "zh-Hans"},
		{"zh-CN", "zh-Hans"},
		{"zh-Hans-HK", "zh-Hans"},
		{"zh-Hant", "zh-Hant"},
		{"zh-TW", "zh-Hant"},
		{"zh-HK", "zh-Hant"},
		{"zh-MO", "zh-Hant"},
		{"zh_TW.UTF-8", "zh-Hant"},
		{"ja", "ja"},
		{"ja-JP", "ja"},
		{"ja_JP.UTF-8", "ja"},
		{"de", "de"},
		{"de-DE", "de"},
		{"de_AT.UTF-8", "de"},
	}
	for _, tc := range cases {
		raw, err := json.Marshal(ops.LocaleSetIn{Tag: tc.input})
		if err != nil {
			t.Fatal(err)
		}
		res, err := reg.Invoke(ctx, owner, "locale.set", raw)
		if err != nil {
			t.Fatalf("locale.set(%q): %v", tc.input, err)
		}
		var out ops.LocaleStateOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatal(err)
		}
		if out.Configured != tc.want || out.Resolved != tc.want {
			t.Fatalf("locale.set(%q) = %+v, want configured/resolved=%q", tc.input, out, tc.want)
		}
		if v, ok := cfgMgr.Get("ui.language"); !ok || v != tc.want {
			t.Fatalf("config ui.language after %q = (%v, %v), want %q", tc.input, v, ok, tc.want)
		}
	}

	// Removed Arabic must be rejected by locale.set.
	if _, err := reg.Invoke(ctx, owner, "locale.set", []byte(`{"tag":"ar"}`)); err == nil {
		t.Fatal("expected locale.set(\"ar\") to fail after F-10 removed Arabic")
	}

	// Editing config.toml to an unsupported explicit language (e.g. "fr") must fall back to "en",
	// not to the OS active language ("zh-Hans").
	if err := os.WriteFile(cfgPath, []byte("[ui]\nlanguage = \"fr\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfgMgr.Reload(ctx); err != nil {
		t.Fatalf("cfgMgr.Reload: %v", err)
	}
	res, err := reg.Invoke(ctx, owner, "locale.get", []byte("{}"))
	if err != nil {
		t.Fatalf("locale.get: %v", err)
	}
	var got ops.LocaleStateOut
	if err := json.Unmarshal(res.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if got.Configured != "fr" || got.Resolved != "en" {
		t.Fatalf("unsupported config ui.language='fr' got %+v, want configured='fr' resolved='en'", got)
	}
	if len(got.Supported) < 5 {
		t.Fatalf("expected all 5 supported languages, got %+v", got.Supported)
	}
}
