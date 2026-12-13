import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { useMessages } from "../../../i18n/i18n";
import { MINERU_TOKEN_SLOT, renderMineruSection, resetMineruDrafts } from "./SettingsMineruSection";

interface CapturedControl {
  kind: "button" | "select" | "input" | "toggle";
  label: string;
  placeholder?: string;
  onClick?: () => void;
  onChange?: (val: string) => void;
  onInput?: (val: string) => void;
  onToggle?: () => void;
}

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToText(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

function collectControls(tpl: unknown, out: CapturedControl[] = []): CapturedControl[] {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectControls(item, out);
    return out;
  }
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(maybe.strings) || !Array.isArray(maybe.values)) return out;

  const joined = maybe.strings.join(" ");
  if (joined.includes("<button") && joined.includes("@click=")) {
    const clickIdx = maybe.strings.findIndex((s) => s.includes("@click="));
    const roleSwitch = joined.includes('role="switch"');
    const handler = clickIdx >= 0 ? maybe.values[clickIdx] : undefined;
    if (typeof handler === "function") {
      if (roleSwitch) {
        out.push({ kind: "toggle", label: joined, onToggle: handler as () => void });
      } else {
        const text = renderTemplateToText(tpl);
        out.push({ kind: "button", label: text.trim(), onClick: handler as () => void });
      }
    }
  } else if (joined.includes("<select") && joined.includes("@change=")) {
    const changeIdx = maybe.strings.findIndex((s) => s.includes("@change="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const handler = changeIdx >= 0 ? maybe.values[changeIdx] : undefined;
    const aria = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    if (typeof handler === "function") {
      out.push({
        kind: "select",
        label: aria,
        onChange: (val: string) =>
          (handler as (e: Event) => void)({ target: { value: val } } as unknown as Event),
      });
    }
  } else if (joined.includes("<input") && joined.includes("@input=")) {
    const inputIdx = maybe.strings.findIndex((s) => s.includes("@input="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const placeholderIdx = maybe.strings.findIndex((s) => s.includes("placeholder="));
    const handler = inputIdx >= 0 ? maybe.values[inputIdx] : undefined;
    const aria = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    const placeholder = placeholderIdx >= 0 ? String(maybe.values[placeholderIdx] ?? "") : undefined;
    if (typeof handler === "function") {
      out.push({
        kind: "input",
        label: aria,
        placeholder,
        onInput: (val: string) =>
          (handler as (e: InputEvent) => void)({ target: { value: val } } as unknown as InputEvent),
      });
    }
  }

  for (const v of maybe.values) {
    collectControls(v, out);
  }
  return out;
}

const online = {
  defaultNetworkMode: "identifiers_and_title",
  effectiveMode: "identifiers_and_title",
  configRevision: "rev-1",
  policyRevision: 1,
  features: { scrapeIdentifier: true, scrapeTitle: true, downloadPdf: true, layoutParse: true, embedding: true, extract: true, updateCheck: true },
};

describe("SettingsMineruSection", () => {
  const initialApp = appStore.get();
  const initialSettings = settingsStore.get();

  afterEach(() => {
    resetMineruDrafts();
    appStore.set(initialApp);
    settingsStore.set(initialSettings);
    resetOpClient();
    setActiveCatalogLocale("en");
  });

  function seed(items: Record<string, unknown>, extra: Record<string, unknown> = {}): void {
    setActiveCatalogLocale("en");
    settingsStore.set({
      ...initialSettings,
      configRevision: "rev-1",
      configItems: items,
      privacy: online,
      ...extra,
    } as never);
  }

  test("local mode shows the service address and no cloud controls", () => {
    seed({ "services.mineru.enabled": true, "services.mineru.mode": "local", "services.mineru.url": "http://127.0.0.1:8000" });
    const tpl = renderMineruSection();
    const text = renderTemplateToText(tpl);
    const controls = collectControls(tpl);
    expect(text).toContain("http://127.0.0.1:8000");
    expect(text).not.toContain("uploaded in full");
    expect(controls.some((c) => c.kind === "input")).toBe(false);
  });

  test("cloud mode warns about the whole-PDF upload and asks for approval of mineru.net", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      approval: {
        list: async () => ({ items: [] }),
        grant: async (input: unknown) => {
          calls.push({ op: "approval.grant", input });
          return { policyRevision: 2 };
        },
      },
    } as unknown as OpClient);
    seed({ "services.mineru.enabled": true, "services.mineru.mode": "cloud", "services.mineru.cloud_model": "vlm" });
    const tpl = renderMineruSection();
    const text = renderTemplateToText(tpl);
    expect(text).toContain("mineru.net");
    expect(text).toContain("uploaded in full");
    expect(text).toContain("1,000 pages");
    const approve = collectControls(tpl).find((c) => c.kind === "button" && c.label.includes("Approve sending whole PDFs"));
    expect(approve).toBeDefined();
    approve!.onClick!();
    await Promise.resolve();
    expect(calls).toEqual([{ op: "approval.grant", input: { purpose: "parse", targetUrl: "https://mineru.net" } }]);
  });

  test("the token is write-only: saved to its slot and shown only as a set badge", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      secret: {
        set: async (input: unknown) => {
          calls.push({ op: "secret.set", input });
          return { slot: MINERU_TOKEN_SLOT, status: "configured" };
        },
        list: async () => ({ items: [{ slot: MINERU_TOKEN_SLOT, service: "mineru", backend: "memory", status: "configured" }] }),
      },
      setting: {
        get: async () => ({ revision: "rev-1", generation: 1, fileExists: true, higherVersion: false, warnings: [], sectionErrors: {}, items: {} }),
      },
    } as unknown as OpClient);
    seed({ "services.mineru.enabled": true, "services.mineru.mode": "cloud" });
    let tpl = renderMineruSection();
    const input = collectControls(tpl).find((c) => c.kind === "input");
    input!.onInput!("tok-SECRET-123");
    tpl = renderMineruSection();
    const save = collectControls(tpl).find((c) => c.kind === "button" && c.label.includes("Save token"));
    save!.onClick!();
    await new Promise((r) => setTimeout(r, 20));
    expect(calls[0]).toEqual({ op: "secret.set", input: { slot: MINERU_TOKEN_SLOT, value: "tok-SECRET-123" } });
    settingsStore.update((s) => ({ ...s, secrets: [{ slot: MINERU_TOKEN_SLOT, service: "mineru", backend: "memory", status: "configured" }] }));
    // A stored token only ever shows as a badge; the settings state holds no token value.
    resetMineruDrafts();
    const after = renderTemplateToText(renderMineruSection());
    expect(after).toContain("Token set");
    expect(after).not.toContain("tok-SECRET-123");
  });

  test("an approved origin shows the approval with a revoke button, and a blocking network mode hides approval", () => {
    seed(
      { "services.mineru.enabled": true, "services.mineru.mode": "cloud" },
      {
        approvals: [{ id: "a1", libraryId: "l", purpose: "parse", normalizedOrigin: "https://mineru.net:443", createdAt: 1, revokedAt: null }],
      },
    );
    let text = renderTemplateToText(renderMineruSection());
    expect(text).toContain("Revoke approval");
    expect(text).not.toContain("Approve sending whole PDFs");

    seed({ "services.mineru.enabled": true, "services.mineru.mode": "cloud" }, { privacy: { ...online, effectiveMode: "offline" } });
    const tpl = renderMineruSection();
    text = renderTemplateToText(tpl);
    expect(text).toContain("Nothing is sent to mineru.net");
    expect(collectControls(tpl).some((c) => c.kind === "button" && c.label.includes("Approve sending whole PDFs"))).toBe(false);
  });

  test("renders capabilitiesRow and localized secret placeholder without cloning settingsStore on input", () => {
    seed(
      { "services.mineru.enabled": true, "services.mineru.mode": "cloud" },
      {
        secrets: [{ slot: MINERU_TOKEN_SLOT, service: "mineru", backend: "memory", status: "configured" }],
        serviceStatuses: [
          {
            service: "mineru",
            available: true,
            capabilities: {
              engine: "mineru-vlm",
              provides: ["sections", "tables", "formulas_latex"],
              coords: "block",
              source: "probe",
            },
          },
        ],
      },
    );
    const beforeState = settingsStore.get();
    let refreshed = 0;
    const tpl = renderMineruSection(() => {
      refreshed += 1;
    });
    const text = renderTemplateToText(tpl);
    expect(text).toContain("Sections, Tables, Formulas (LaTeX)");
    expect(text).toContain("mineru-vlm");
    const { m } = useMessages();
    const input = collectControls(tpl).find((c) => c.kind === "input");
    expect(input?.placeholder).toBe(m.settingsSecretPlaceholderOverwrite());
    input!.onInput!("draft-val");
    expect(refreshed).toBe(1);
    expect(settingsStore.get()).toBe(beforeState);
  });
});
