package ops

import (
	"context"
	"fmt"
	"os"
	"strings"

	"golang.org/x/text/language"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

// LocaleOptionView describes one supported UI language choice.
type LocaleOptionView struct {
	Tag   string `json:"tag"`
	Label string `json:"label"`
}

// LocaleBackend optionally queries and notifies the native desktop shell when language changes.
type LocaleBackend interface {
	ActiveLanguage() string
	ApplyLanguage(tag string) (resolved string, err error)
	SupportedLanguages() []LocaleOptionView
}

// LocaleDeps holds dependencies for locale.* operations.
type LocaleDeps struct {
	Config      ConfigManager
	Locale      LocaleBackend
	DB          *store.DB
	Receipts    op.ReceiptStore
	Bus         *event.Bus
	memReceipts *memReceiptStore
}

// LocaleGetIn is the input for locale.get.
type LocaleGetIn struct{}

// LocaleStateOut is returned by locale.get and locale.set.
type LocaleStateOut struct {
	Configured string             `json:"configured"`
	Resolved   string             `json:"resolved"`
	Supported  []LocaleOptionView `json:"supported"`
	DryRun     bool               `json:"dryRun,omitzero"`
}

// LocaleSetIn is the input for locale.set.
type LocaleSetIn struct {
	IdempotentMeta
	Tag string `json:"tag" jsonschema:"BCP 47 language tag (en, zh-Hans, zh-Hant, ja, de, or system)"`
}

var defaultSupportedLocales = []LocaleOptionView{
	{Tag: "en", Label: "English"},
	{Tag: "zh-Hans", Label: "简体中文"},
	{Tag: "zh-Hant", Label: "繁體中文"},
	{Tag: "ja", Label: "日本語"},
	{Tag: "de", Label: "Deutsch"},
	{Tag: "system", Label: "跟随系统 / System"},
}

// RegisterLocale registers locale.get and locale.set on r.
func RegisterLocale(r *op.Registry, deps LocaleDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	if err := op.Register(r, op.Spec{
		Name:           "locale.get",
		Description:    "Get the configured UI language preference, resolved locale, and supported options.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(_ context.Context, _ op.Caller, _ LocaleGetIn) (LocaleStateOut, error) {
		return currentLocaleState(deps), nil
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "locale.set",
		Description:    "Set the UI language preference (en, zh-Hans, zh-Hant, ja, de, or system) and notify the desktop shell.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.LocalOnly()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in LocaleSetIn) (LocaleStateOut, error) {
		return handleLocaleSet(ctx, deps, caller, in)
	})
}

func currentLocaleState(deps LocaleDeps) LocaleStateOut {
	supported := defaultSupportedLocales
	if deps.Locale != nil {
		if s := deps.Locale.SupportedLanguages(); len(s) > 0 {
			supported = s
		}
	}
	configured := "system"
	if deps.Config != nil {
		if raw, ok := deps.Config.Get("ui.language"); ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				if norm, valid := normalizeLocaleTag(s); valid {
					configured = norm
				} else {
					configured = strings.TrimSpace(s)
				}
			}
		}
	}
	resolved := resolveLocaleTag(configured, deps.Locale)
	return LocaleStateOut{
		Configured: configured,
		Resolved:   resolved,
		Supported:  supported,
	}
}

func handleLocaleSet(ctx context.Context, deps LocaleDeps, caller op.Caller, in LocaleSetIn) (LocaleStateOut, error) {
	norm, ok := normalizeLocaleTag(in.Tag)
	if !ok {
		return LocaleStateOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported locale tag %q (supported: en, zh-Hans, zh-Hant, ja, de, system)", in.Tag))
	}
	cur := currentLocaleState(deps)
	if in.DryRun {
		return LocaleStateOut{
			Configured: norm,
			Resolved:   resolveLocaleTag(norm, deps.Locale),
			Supported:  cur.Supported,
			DryRun:     true,
		}, nil
	}

	inputHash, err := hashOpInput(struct{ Tag string }{norm})
	if err != nil {
		return LocaleStateOut{}, err
	}
	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "locale.set", in.IdempotentMeta),
		inputHash,
		func() (LocaleStateOut, LocaleStateOut, error) {
			if deps.Config != nil {
				expRev := deps.Config.Snapshot().Revision
				if _, err := deps.Config.Apply(ctx, map[string]any{"ui.language": norm}, expRev); err != nil {
					return LocaleStateOut{}, LocaleStateOut{}, err
				}
			}
			resolved := resolveLocaleTag(norm, deps.Locale)
			if deps.Locale != nil {
				if r, err := deps.Locale.ApplyLanguage(norm); err != nil {
					return LocaleStateOut{}, LocaleStateOut{}, errs.Wrap(errs.CodeInternal, "apply desktop locale", err)
				} else if r != "" {
					resolved = r
				}
			}
			out := LocaleStateOut{
				Configured: norm,
				Resolved:   resolved,
				Supported:  cur.Supported,
			}
			return out, out, nil
		},
	)
	if err != nil {
		return LocaleStateOut{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainConfig)
	}
	return out, nil
}

func normalizeLocaleTag(raw string) (string, bool) {
	trimmed := stripLocaleModifier(strings.TrimSpace(raw))
	lower := strings.ToLower(strings.ReplaceAll(trimmed, "_", "-"))
	switch lower {
	case "", "system", "auto":
		return "system", true
	}
	parsed, err := language.Parse(strings.ReplaceAll(trimmed, "_", "-"))
	if err != nil || parsed == language.Und {
		return "", false
	}
	region, _ := parsed.Region()
	if region.String() == "XA" || region.String() == "XB" {
		return "", false
	}
	base, conf := parsed.Base()
	if conf == language.No {
		return "", false
	}
	switch base.String() {
	case "en":
		return "en", true
	case "ja":
		return "ja", true
	case "de":
		return "de", true
	case "zh":
		script, scriptConf := parsed.Script()
		if scriptConf == language.Exact && script.String() == "Hans" {
			return "zh-Hans", true
		}
		if script.String() == "Hant" || region.String() == "TW" || region.String() == "HK" || region.String() == "MO" {
			return "zh-Hant", true
		}
		return "zh-Hans", true
	default:
		return "", false
	}
}

func stripLocaleModifier(raw string) string {
	if idx := strings.IndexAny(raw, ".@"); idx >= 0 {
		return raw[:idx]
	}
	return raw
}

func envSystemLanguage() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG", "LANGUAGE"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" || v == "C" || v == "POSIX" || strings.HasPrefix(v, "C.") {
			continue
		}
		// LANGUAGE may contain a colon-separated priority list.
		if k == "LANGUAGE" {
			if first, _, ok := strings.Cut(v, ":"); ok {
				v = strings.TrimSpace(first)
			}
		}
		if v != "" {
			return v
		}
	}
	return ""
}

func resolveLocaleTag(tag string, backend LocaleBackend) string {
	norm, ok := normalizeLocaleTag(tag)
	if ok && norm != "system" {
		return norm
	}
	if !ok && strings.TrimSpace(tag) != "" {
		// Explicit unsupported language preference falls back to English.
		return "en"
	}
	if backend != nil {
		if active := strings.TrimSpace(backend.ActiveLanguage()); active != "" {
			if activeNorm, valid := normalizeLocaleTag(active); valid && activeNorm != "system" {
				return activeNorm
			}
		}
	}
	if envLang := envSystemLanguage(); envLang != "" {
		if envNorm, valid := normalizeLocaleTag(envLang); valid && envNorm != "system" {
			return envNorm
		}
	}
	return "en"
}
