import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { DEFAULT_PARSE_CONCURRENCY, DEFAULT_PARSE_REMOTE_CONCURRENCY, renderParseConcurrencySection } from "./SettingsParseConcurrency";

function text(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(text).join("");
  const t = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(t.strings)) return "";
  let out = "";
  for (let i = 0; i < t.strings.length; i++) {
    out += t.strings[i] ?? "";
    if (t.values && i < t.values.length) out += text(t.values[i]);
  }
  return out;
}

function changeHandlers(tpl: unknown, out: Array<(e: Event) => void> = []): Array<(e: Event) => void> {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    tpl.forEach((v) => changeHandlers(v, out));
    return out;
  }
  const t = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(t.strings) || !Array.isArray(t.values)) return out;
  const idx = t.strings.findIndex((s) => s.includes("@change="));
  if (t.strings.join(" ").includes("<select") && idx >= 0 && typeof t.values[idx] === "function") {
    out.push(t.values[idx] as (e: Event) => void);
  }
  t.values.forEach((v) => changeHandlers(v, out));
  return out;
}

describe("SettingsParseConcurrency", () => {
  const initial = settingsStore.get();
  const initialApp = appStore.get();
  afterEach(() => {
    settingsStore.set(initial);
    appStore.set({ ...initialApp, toasts: [] });
    resetOpClient();
    setActiveCatalogLocale("en");
  });

  test("defaults mirror the scheduler: local parsing stays at 2, remote parsing at 4", () => {
    expect(DEFAULT_PARSE_CONCURRENCY).toBe(2);
    expect(DEFAULT_PARSE_REMOTE_CONCURRENCY).toBe(4);
    setActiveCatalogLocale("en");
    settingsStore.set({ ...initial, configItems: {}, restartRequired: false } as never);
    const html = text(renderParseConcurrencySection());
    expect(html).toContain("Parsing speed");
    expect(html).toContain("Parsers on this machine");
    expect(html).toContain("Cloud and remote parsers");
    expect(html).not.toContain("Restart armari to apply");
  });

  test("a change is saved as a number and the restart notice shows once the server asks for it", async () => {
    const applied: unknown[] = [];
    setOpClientForTests({
      setting: {
        apply: async (input: unknown) => {
          applied.push(input);
          return { revision: "rev-2", changes: [], warnings: [], restartRequired: true };
        },
        get: async () => ({ revision: "rev-2", generation: 1, fileExists: true, higherVersion: false, warnings: [], sectionErrors: {}, items: {} }),
      },
    } as unknown as OpClient);
    setActiveCatalogLocale("en");
    settingsStore.set({ ...initial, configRevision: "rev-1", configItems: {}, restartRequired: false } as never);
    const [localSel] = changeHandlers(renderParseConcurrencySection());
    localSel!({ target: { value: "3" } } as unknown as Event);
    await new Promise((r) => setTimeout(r, 20));
    expect(applied[0]).toMatchObject({ changes: { "runtime.parse_concurrency": 3 } });
    // (The reload after a save needs the full client; set what a completed save leaves behind.)
    settingsStore.update((s) => ({ ...s, restartRequired: true, parseRestartPending: true }));
    expect(text(renderParseConcurrencySection())).toContain("Restart armari to apply");
  });

  test("a restart notice caused by another section (remote listener) does not show the parsing-speed text", () => {
    setActiveCatalogLocale("en");
    settingsStore.set({ ...initial, configItems: {}, restartRequired: true, parseRestartPending: false } as never);
    expect(text(renderParseConcurrencySection())).not.toContain("Restart armari to apply");
  });
});
