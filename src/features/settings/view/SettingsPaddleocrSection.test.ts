import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { PADDLEOCR_TOKEN_SLOT, renderPaddleocrSection, resetPaddleocrDrafts } from "./SettingsPaddleocrSection";
import { capabilitiesRow } from "./parserCapabilities";
import { useMessages } from "../../../i18n/i18n";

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

describe("SettingsPaddleocrSection", () => {
  const initialApp = appStore.get();
  const initialSettings = settingsStore.get();

  afterEach(() => {
    resetPaddleocrDrafts();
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

  test("local mode shows the service address, the shared options and no cloud controls", () => {
    seed({ "services.paddleocr.enabled": true, "services.paddleocr.mode": "local", "services.paddleocr.url": "http://127.0.0.1:8080" });
    const tpl = renderPaddleocrSection();
    const text = renderTemplateToText(tpl);
    const controls = collectControls(tpl);
    expect(text).toContain("http://127.0.0.1:8080");
    expect(text).toContain("Read charts into data");
    expect(text).not.toContain("uploaded in full");
    expect(controls.some((c) => c.kind === "input")).toBe(false);
  });

  test("cloud mode warns about the whole-PDF upload and asks for approval of the AI Studio origin", async () => {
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
    seed({ "services.paddleocr.enabled": true, "services.paddleocr.mode": "cloud", "services.paddleocr.cloud_model": "PaddleOCR-VL-1.5" });
    const tpl = renderPaddleocrSection();
    const text = renderTemplateToText(tpl);
    expect(text).toContain("Baidu AI Studio");
    expect(text).toContain("uploaded in full");
    expect(text).toContain("1,000 pages");
    const approve = collectControls(tpl).find((c) => c.kind === "button" && c.label.includes("Approve sending whole PDFs"));
    expect(approve).toBeDefined();
    approve!.onClick!();
    await Promise.resolve();
    expect(calls).toEqual([{ op: "approval.grant", input: { purpose: "parse", targetUrl: "https://paddleocr.aistudio-app.com" } }]);
  });

  test("the token is write-only: saved to its slot and shown only as a set badge", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      secret: {
        set: async (input: unknown) => {
          calls.push({ op: "secret.set", input });
          return { slot: PADDLEOCR_TOKEN_SLOT, status: "configured" };
        },
        list: async () => ({ items: [{ slot: PADDLEOCR_TOKEN_SLOT, service: "paddleocr", backend: "memory", status: "configured" }] }),
      },
      setting: {
        get: async () => ({ revision: "rev-1", generation: 1, fileExists: true, higherVersion: false, warnings: [], sectionErrors: {}, items: {} }),
      },
    } as unknown as OpClient);
    seed({ "services.paddleocr.enabled": true, "services.paddleocr.mode": "cloud" });
    let tpl = renderPaddleocrSection();
    const input = collectControls(tpl).find((c) => c.kind === "input");
    input!.onInput!("tok-SECRET-123");
    tpl = renderPaddleocrSection();
    const save = collectControls(tpl).find((c) => c.kind === "button" && c.label.includes("Save token"));
    save!.onClick!();
    await new Promise((r) => setTimeout(r, 20));
    expect(calls[0]).toEqual({ op: "secret.set", input: { slot: PADDLEOCR_TOKEN_SLOT, value: "tok-SECRET-123" } });
    settingsStore.update((s) => ({ ...s, secrets: [{ slot: PADDLEOCR_TOKEN_SLOT, service: "paddleocr", backend: "memory", status: "configured" }] }));
    resetPaddleocrDrafts();
    const after = renderTemplateToText(renderPaddleocrSection());
    expect(after).toContain("Token set");
    expect(after).not.toContain("tok-SECRET-123");
  });

  test("an approved origin shows a revoke button, and a blocking network mode hides approval", () => {
    seed(
      { "services.paddleocr.enabled": true, "services.paddleocr.mode": "cloud" },
      {
        approvals: [{ id: "a1", libraryId: "l", purpose: "parse", normalizedOrigin: "https://paddleocr.aistudio-app.com:443", createdAt: 1, revokedAt: null }],
      },
    );
    let text = renderTemplateToText(renderPaddleocrSection());
    expect(text).toContain("Revoke approval");
    expect(text).not.toContain("Approve sending whole PDFs");

    seed({ "services.paddleocr.enabled": true, "services.paddleocr.mode": "cloud" }, { privacy: { ...online, effectiveMode: "offline" } });
    const tpl = renderPaddleocrSection();
    text = renderTemplateToText(tpl);
    expect(text).toContain("Nothing is sent to Baidu AI Studio");
    expect(collectControls(tpl).some((c) => c.kind === "button" && c.label.includes("Approve sending whole PDFs"))).toBe(false);
  });

  test("capabilities show what the service provides, and say where that came from", () => {
    setActiveCatalogLocale("en");
    const { m } = useMessages();
    const none = renderTemplateToText(capabilitiesRow(m, undefined));
    expect(none).toContain("Not probed yet");
    expect(none).toContain("press Probe Services");
    const unreachable = renderTemplateToText(capabilitiesRow(m, undefined, true));
    expect(unreachable).toContain("did not answer");
    expect(unreachable).not.toContain("Not probed yet");
    const probed = renderTemplateToText(
      capabilitiesRow(m, {
        engine: "paddleocr-vl",
        provides: ["sections", "tables", "formulas_latex", "references_raw"],
        coords: "block",
        source: "probe",
      }),
    );
    expect(probed).toContain("Sections, Tables, Formulas (LaTeX), Reference strings");
    expect(probed).toContain("Positions: per block");
    expect(probed).toContain("paddleocr-vl");
    expect(probed).toContain("Read from the service");
    const stat = renderTemplateToText(capabilitiesRow(m, { provides: ["tables"], coords: "sentence", source: "static" }));
    expect(stat).toContain("armari's knowledge");
    expect(stat).toContain("per sentence");
  });

  test("uses localized overwrite placeholder, PaddleOCR-specific revoke message, and capabilities row", async () => {
    const revokedIds: string[] = [];
    setOpClientForTests({
      approval: {
        list: async () => ({ items: [] }),
        revoke: async (input: { approvalId: string }) => {
          revokedIds.push(input.approvalId);
          return {};
        },
      },
    } as unknown as OpClient);
    seed(
      { "services.paddleocr.enabled": true, "services.paddleocr.mode": "cloud" },
      {
        secrets: [{ slot: PADDLEOCR_TOKEN_SLOT, service: "paddleocr", backend: "memory", status: "configured" }],
        approvals: [{ id: "pad-1", libraryId: "l", purpose: "parse", normalizedOrigin: "https://paddleocr.aistudio-app.com:443", createdAt: 1, revokedAt: null }],
        serviceStatuses: [
          {
            service: "paddleocr",
            available: true,
            capabilities: {
              engine: "paddleocr-vl",
              provides: ["sections", "charts"],
              coords: "block",
              source: "probe",
            },
          },
        ],
      },
    );
    const { m } = useMessages();
    expect(m.settingsPaddleocrRevokeBtn()).toBe("Revoke approval");

    const beforeState = settingsStore.get();
    let refreshed = 0;
    const tpl = renderPaddleocrSection(() => {
      refreshed += 1;
    });
    const controls = collectControls(tpl);
    const input = controls.find((c) => c.kind === "input");
    expect(input?.placeholder).toBe(m.settingsSecretPlaceholderOverwrite());
    expect(input?.placeholder).not.toBe("••••••••");

    input!.onInput!("draft-val");
    expect(refreshed).toBe(1);
    expect(settingsStore.get()).toBe(beforeState);

    const revokeBtn = controls.find(
      (c) => c.kind === "button" && c.label.includes(m.settingsPaddleocrRevokeBtn()),
    );
    expect(revokeBtn).toBeDefined();
    revokeBtn!.onClick!();
    await Promise.resolve();
    expect(revokedIds).toEqual(["pad-1"]);
    expect(renderTemplateToText(tpl)).toContain("Sections, Charts");
  });
});
