package shell

import (
	"context"
	"os"
	"strings"

	"github.com/egoist/mygo"
	"golang.org/x/text/language"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/locales"
)

// installLocaleListenersWith rebuilds native menus and updates open window titles
// whenever the application locale changes (App.SetLocale or OS language change).
func installLocaleListenersWith(ctx context.Context, rt *DesktopRuntime, emitAction func(string)) func() {
	return mygo.App.OnLocaleChanged(func(locale string) {
		installAppMenuForLocale(ctx, locale, rt, emitAction)
		updateOpenWindowTitles(rt)
		if rt != nil {
			rt.refreshTray(locale)
		}
	})
}

func updateOpenWindowTitles(rt *DesktopRuntime) {
	title := locales.AppTitle()
	if w := currentMainWindow(); w != nil {
		w.SetTitle(title)
	}
	if rt != nil {
		if qp := rt.QuickPaste(); qp != nil {
			qp.UpdateTitle(locales.QuickPasteTitle())
		}
	}
}

// resolveShellConfigLanguage maps a config.toml ui.language value to:
//   - chosen: the tag passed to mygo.App.SetLocale ("" for system-following)
//   - resolved: the explicit canonical language ("en", "zh-Hans", "zh-Hant", "ja", "de"),
//     or "" when following the OS preferred languages.
//
// Any explicit non-system preference whose translation is missing falls back to "en".
func resolveShellConfigLanguage(raw string) (chosen string, resolved string) {
	trimmed := stripPOSIXLocaleModifier(strings.TrimSpace(raw))
	lower := strings.ToLower(strings.ReplaceAll(trimmed, "_", "-"))
	if lower == "" || lower == "system" || lower == "auto" {
		return "", ""
	}
	parsed, err := language.Parse(strings.ReplaceAll(trimmed, "_", "-"))
	if err != nil || parsed == language.Und {
		return "en", "en"
	}
	region, _ := parsed.Region()
	if region.String() == "XA" || region.String() == "XB" {
		return "en", "en"
	}
	base, conf := parsed.Base()
	if conf == language.No {
		return "en", "en"
	}
	switch base.String() {
	case "en":
		return "en", "en"
	case "ja":
		return "ja", "ja"
	case "de":
		return "de", "de"
	case "zh":
		script, scriptConf := parsed.Script()
		if scriptConf == language.Exact && script.String() == "Hans" {
			return "zh-Hans", "zh-Hans"
		}
		if script.String() == "Hant" || region.String() == "TW" || region.String() == "HK" || region.String() == "MO" {
			return "zh-Hant", "zh-Hant"
		}
		return "zh-Hans", "zh-Hans"
	default:
		return "en", "en"
	}
}

func stripPOSIXLocaleModifier(raw string) string {
	if idx := strings.IndexAny(raw, ".@"); idx >= 0 {
		return raw[:idx]
	}
	return raw
}

// applyConfiguredUILanguage syncs MyGo's active locale from config.toml ui.language
// (M-C-27: config.toml is the single source of truth; no legacy migration per M-C-28).
// It returns the tag it asked mygo to show, or "" when the app follows the OS (or
// nothing was applied): SetLocale takes effect on the main thread a moment later, so
// a caller that rebuilds native UI right away must use the returned tag, not
// i18n.Locale(), which can still be the previous language.
func applyConfiguredUILanguage(cfgMgr *config.Manager, setLocale func(string)) string {
	if cfgMgr == nil || setLocale == nil {
		return ""
	}
	if strings.TrimSpace(os.Getenv("MYGO_LOCALE")) != "" {
		return ""
	}
	chosen, _ := resolveShellConfigLanguage(cfgMgr.Snapshot().Config.UI.Language)
	setLocale(chosen)
	return chosen
}
