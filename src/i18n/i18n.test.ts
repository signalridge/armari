import { afterEach, describe, expect, test } from "bun:test";
import { createCatalog } from "mygo-runtime/i18n";
import { resetOpClient, setOpClientForTests } from "../api/client";
import { resolveSystemLocaleTag } from "../api/host";
import type { OpClient } from "../api/ops.gen";
import { languages, messagesIn } from "../locales";
import { appStore, refreshLocaleState, setLocale } from "../shell/app";
import { setActiveCatalogLocale } from "./localeState";
import { formatJobMessageLabel, useMessages } from "./i18n";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { resolve } from "node:path";
import { renderSettingsView } from "../features/settings/view/SettingsView";

function renderTemplateStrings(tpl: unknown, out: string[] = []): string[] {
  if (typeof tpl === "string") {
    out.push(tpl);
    return out;
  }
  if (!tpl || typeof tpl !== "object") return out;
  const maybe = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (Array.isArray(maybe.strings)) out.push(...maybe.strings);
  if (Array.isArray(maybe.values)) {
    for (const v of maybe.values) {
      if (Array.isArray(v)) {
        for (const item of v) renderTemplateStrings(item, out);
      } else {
        renderTemplateStrings(v, out);
      }
    }
  }
  return out;
}

afterEach(() => {
  resetOpClient();
  setActiveCatalogLocale("en");
  appStore.reset();
});

describe("five UI languages catalog and fallback (F-10)", () => {
  test("ships exact F-10 UI language set (en, zh-Hans, zh-Hant, ja, de) with 100% key parity and no RTL/Arabic", () => {
    expect([...languages].sort()).toEqual(["de", "en", "ja", "zh-Hans", "zh-Hant"]);

    const localesDir = resolve(import.meta.dir, "../../locales");
    expect(existsSync(resolve(localesDir, "ar.json"))).toBe(false);

    const jsonFiles = readdirSync(localesDir)
      .filter((f) => f.endsWith(".json"))
      .sort();
    expect(jsonFiles).toEqual(["de.json", "en.json", "ja.json", "zh-Hans.json", "zh-Hant.json"]);

    const enObj = JSON.parse(readFileSync(resolve(localesDir, "en.json"), "utf8")) as Record<
      string,
      unknown
    >;
    const sourceKeys = Object.keys(enObj)
      .filter((k) => !k.startsWith("@"))
      .sort();
    expect(sourceKeys.length).toBeGreaterThan(1000);

    for (const tag of ["zh-Hans", "zh-Hant", "ja", "de"] as const) {
      const rawText = readFileSync(resolve(localesDir, `${tag}.json`), "utf8");
      // Ensure no duplicate keys in raw JSON lines.
      const seen = new Set<string>();
      for (const line of rawText.split("\n")) {
        const m = /^\s*"((?:[^"\\]|\\.)*)"\s*:/.exec(line);
        if (!m?.[1]) continue;
        expect(seen.has(m[1])).toBe(false);
        seen.add(m[1]);
      }

      const parsed = JSON.parse(rawText) as Record<string, unknown>;
      expect(parsed["@@locale"]).toBe(tag);
      const targetKeys = Object.keys(parsed)
        .filter((k) => !k.startsWith("@"))
        .sort();
      expect(targetKeys).toEqual(sourceKeys);

      for (const k of sourceKeys) {
        const val = parsed[k];
        expect(typeof val).toBe("string");
        expect((val as string).trim().length).toBeGreaterThan(0);
      }
    }
  });

  test("renders distinct natural translations and plurals in all five languages", () => {
    expect(messagesIn("en").navSettings()).toBe("Settings");
    expect(messagesIn("zh-Hans").navSettings()).toBe("设置");
    expect(messagesIn("zh-Hant").navSettings()).toBe("設定");
    expect(messagesIn("ja").navSettings()).toBe("設定");
    expect(messagesIn("de").navSettings()).toBe("Einstellungen");

    // Region tags map to canonical catalog languages.
    expect(messagesIn("zh-TW").navAll()).toBe("全部文獻");
    expect(messagesIn("zh-CN").navAll()).toBe("全部文献");
    expect(messagesIn("ja-JP").navAll()).toBe("すべての論文");
    expect(messagesIn("de-DE").navAll()).toBe("Alle Paper");
    expect(messagesIn("en-GB").navAll()).toBe("All Papers");

    // System language follow normalizes regional variants to the supported locales.
    const supported = ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const;
    expect(resolveSystemLocaleTag("zh-TW", supported)).toBe("zh-Hant");
    expect(resolveSystemLocaleTag("zh_HK", supported)).toBe("zh-Hant");
    expect(resolveSystemLocaleTag("zh-MO", supported)).toBe("zh-Hant");
    expect(resolveSystemLocaleTag("zh-Hant-TW", supported)).toBe("zh-Hant");
    expect(resolveSystemLocaleTag("zh-Hans-HK", supported)).toBe("zh-Hans");
    expect(resolveSystemLocaleTag("zh_CN.UTF-8", supported)).toBe("zh-Hans");
    expect(resolveSystemLocaleTag("ja-JP", supported)).toBe("ja");
    expect(resolveSystemLocaleTag("de_AT.UTF-8", supported)).toBe("de");
    expect(resolveSystemLocaleTag("ar-SA", supported)).toBe("en");
    expect(resolveSystemLocaleTag("fr-FR", supported)).toBe("en");

    expect(messagesIn("de").listStars(1)).toBe("1 Stern");
    expect(messagesIn("de").listStars(3)).toBe("3 Sterne");
    expect(messagesIn("ja").toolbarResultCount(4)).toBe("4 件");
    expect(messagesIn("zh-Hant").toolbarResultCount(4)).toBe("4 篇");

    // ICU pluralization for count-bearing UI strings (singular vs plural).
    expect(messagesIn("en").importDialogTitle(1)).toBe("Import Paper (1 staged)");
    expect(messagesIn("en").importDialogTitle(3)).toBe("Import Papers (3 staged)");
    expect(messagesIn("en").emptySearchReset(1)).toBe("Clear filters (search 1 paper)");
    expect(messagesIn("en").emptySearchReset(2)).toBe("Clear filters (search all 2 papers)");
    expect(messagesIn("en").discoverResultsCount(1)).toBe("1 result");
    expect(messagesIn("en").discoverResultsCount(5)).toBe("5 results");
    expect(messagesIn("en").importBatchSummary(1, 1, 0)).toBe("Imported 1 · 1 duplicate · 0 failed");
    expect(messagesIn("en").importBatchSummary(2, 3, 1)).toBe("Imported 2 · 3 duplicates · 1 failed");
    expect(messagesIn("de").importDialogTitle(1)).toBe("Paper importieren (1 vorgemerkt)");
    expect(messagesIn("de").discoverResultsCount(1)).toBe("1 Ergebnis");
    expect(messagesIn("de").discoverResultsCount(4)).toBe("4 Ergebnisse");
    expect(messagesIn("de").importBatchSummary(1, 1, 0)).toBe("1 importiert · 1 Duplikat · 0 fehlgeschlagen");
    expect(messagesIn("de").importBatchSummary(2, 3, 0)).toBe("2 importiert · 3 Duplikate · 0 fehlgeschlagen");
    expect(messagesIn("zh-Hans").unreadInlineCount(2)).toBe("含 2 篇未读");
    expect(messagesIn("zh-Hant").jobsFailedInline(2)).toBe("2 項失敗");

    for (const tag of ["zh-Hans", "zh-Hant", "ja", "de"] as const) {
      expect(messagesIn(tag).scholarDisclosure()).not.toBe(messagesIn("en").scholarDisclosure());
      expect(messagesIn(tag).collectionBibOverwriteWarning()).not.toBe(
        messagesIn("en").collectionBibOverwriteWarning(),
      );
      expect(messagesIn(tag).settingsNavRemote()).not.toBe(messagesIn("en").settingsNavRemote());
      expect(messagesIn(tag).graphExpandBtn()).not.toBe(messagesIn("en").graphExpandBtn());
      expect(messagesIn(tag).discoverAddToLibrary()).not.toBe(messagesIn("en").discoverAddToLibrary());
      expect(messagesIn(tag).subscriptionsMarkAllRead()).not.toBe(messagesIn("en").subscriptionsMarkAllRead());
    }
  });

  test("falls back to English for unsupported locales (including removed Arabic) and missing keys", () => {
    expect(messagesIn("fr").navSettings()).toBe("Settings");
    expect(messagesIn("ar").navAll()).toBe("All Papers");
    expect(messagesIn("").navTrash()).toBe("Trash");

    const partial = createCatalog<{ greet(): string; untranslated(): string }>({
      source: "en",
      languages: ["en", "ja", "de"],
      fallbacks: { en: ["en"], ja: ["ja", "en"], de: ["de", "en"] },
      params: { greet: [], untranslated: [] },
      messages: {
        en: { greet: "Hello", untranslated: "English fallback" },
        ja: { greet: "こんにちは" },
        de: { greet: "Hallo" },
      },
    });
    expect(partial.messagesIn("ja").greet()).toBe("こんにちは");
    expect(partial.messagesIn("ja").untranslated()).toBe("English fallback");
    expect(partial.messagesIn("de").greet()).toBe("Hallo");
    expect(partial.messagesIn("fr").greet()).toBe("Hello");
  });

  test("setLocale and refreshLocaleState switch active language live", async () => {
    let configured = "en";
    let resolved = "en";
    const supported = [
      { tag: "en", label: "English" },
      { tag: "zh-Hans", label: "简体中文" },
      { tag: "zh-Hant", label: "繁體中文" },
      { tag: "ja", label: "日本語" },
      { tag: "de", label: "Deutsch" },
      { tag: "system", label: "System" },
    ];
    setOpClientForTests({
      locale: {
        get: async () => ({
          configured,
          resolved,
          supported,
        }),
        set: async (input: { tag: string }) => {
          configured = input.tag;
          resolved = input.tag === "system" ? "en" : input.tag;
          return {
            configured,
            resolved,
            supported,
          };
        },
      },
    } as unknown as OpClient);

    await setLocale("ja");
    expect(appStore.get().locale).toBe("ja");
    expect(appStore.get().chosenLocale).toBe("ja");
    expect(useMessages().m.navAll()).toBe("すべての論文");

    configured = "de";
    resolved = "de";
    await refreshLocaleState();
    expect(appStore.get().locale).toBe("de");
    expect(useMessages().m.navSettings()).toBe("Einstellungen");

    const html = renderTemplateStrings(
      renderSettingsView({ name: "settings", section: "language" }, []),
    ).join(" ");
    for (const label of ["English", "简体中文", "繁體中文", "日本語", "Deutsch"]) {
      expect(html).toContain(label);
    }
    expect(html).not.toContain("العربية");
  });

  test("no RTL rules or Arabic direction classes remain in CSS", () => {
    const srcRoot = resolve(import.meta.dir, "..");
    const cssFiles = (readdirSync(srcRoot, { recursive: true }) as string[])
      .filter((f) => f.endsWith(".css") && !f.endsWith("base.css")) // base.css owns the intentional html[dir=rtl] icon mirror
      .map((f) => resolve(srcRoot, f));
    expect(cssFiles.length).toBeGreaterThan(20);
    for (const filePath of cssFiles) {
      const content = readFileSync(filePath, "utf8");
      expect(content).not.toContain('[dir="rtl"]');
      expect(content).not.toContain("is-rtl-mirror");
    }
  });
});

describe("job quota message", () => {
  const raw =
    "graph: provider openalex quota exhausted: OpenAlex daily request budget used up; add an API key or wait for the reset (resets at 2026-12-08T00:00:00Z)";

  test("OpenAlex daily budget shows a localized message with the reset time in every locale", () => {
    for (const locale of ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const) {
      setActiveCatalogLocale(locale);
      const m = messagesIn(locale);
      const out = formatJobMessageLabel(raw, m);
      expect(out).not.toContain("graph: provider");
      expect(out).not.toContain("{time}");
      expect(out).toContain("2026");
    }
    setActiveCatalogLocale("en");
  });

  test("cloud parser daily quota errors are localized in every locale", () => {
    const raws = [
      "paddleocr cloud daily page quota used up; will retry after it resets",
      "mineru cloud daily quota reached (code A0211); will retry later",
    ];
    for (const locale of ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const) {
      setActiveCatalogLocale(locale);
      for (const r of raws) {
        const out = formatJobMessageLabel(r, messagesIn(locale));
        expect(out).not.toMatch(/cloud daily/);
        expect(out.length).toBeGreaterThan(0);
      }
    }
    setActiveCatalogLocale("en");
  });

  test("an unparsable reset time falls back to the raw message", () => {
    const out = formatJobMessageLabel(raw.replace("2026-12-08T00:00:00Z", "soon"), messagesIn("en"));
    expect(out).toContain("OpenAlex daily request budget used up");
  });
});
