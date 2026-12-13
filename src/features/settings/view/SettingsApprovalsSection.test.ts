import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient, OutboundApproval } from "../../../api/ops.gen";
import { settingsStore } from "../state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { denyApproval } from "../state/settings";
import { renderApprovalsSection } from "./SettingsApprovalsSection";

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (Array.isArray(maybe.strings)) {
    let out = "";
    for (let i = 0; i < maybe.strings.length; i++) {
      out += maybe.strings[i] ?? "";
      if (maybe.values && i < maybe.values.length) out += renderTemplateToText(maybe.values[i]);
    }
    return out;
  }
  return "";
}

const row = (id: string, purpose: string, createdAt: number, revokedAt: number | null, origin: string): OutboundApproval => ({
  id,
  libraryId: "l1",
  purpose,
  normalizedOrigin: origin,
  createdAt,
  revokedAt,
});

describe("External service approvals section", () => {
  const initial = settingsStore.get();
  afterEach(() => {
    resetOpClient();
    settingsStore.set(initial);
  });

  test("lists revoked built-in purposes with an Approve again action, not only active rows", () => {
    setActiveCatalogLocale("en");
    settingsStore.update((s) => ({
      ...s,
      approvals: [
        row("a1", "metadata", 1, 5, "https://api.crossref.org:443"),
        row("a2", "oa_pdf", 2, null, "https://arxiv.org:443"),
        row("a3", "site_scrape", 3, null, "https://example.org:443"),
      ],
    }));
    const text = renderTemplateToText(renderApprovalsSection());
    expect(text).toContain("Metadata lookup");
    expect(text).toContain("https://api.crossref.org:443");
    expect(text).toContain("Revoked");
    expect(text).toContain("Approve again");
    expect(text).toContain("Open-access PDF download");
    expect(text).toContain("Per-site metadata scraping");
  });

  test("deny is one approval.deny call (never a grant) followed by a reload with revoked rows", async () => {
    const calls: Array<[string, unknown]> = [];
    setOpClientForTests({
      approval: {
        grant: async () => {
          throw new Error("deny must not grant");
        },
        revoke: async () => {
          throw new Error("deny must not revoke separately");
        },
        deny: async (input: unknown) => {
          calls.push(["deny", input]);
          return { changed: true, policyRevision: 3 };
        },
        list: async (input: unknown) => {
          calls.push(["list", input]);
          return { items: [row("new1", "metadata", 9, 9, "https://api.crossref.org:443")], policyRevision: 3 };
        },
      },
    } as unknown as OpClient);
    const ok = await denyApproval("metadata", "https://api.crossref.org");
    expect(ok).toBe(true);
    expect(calls).toEqual([
      ["deny", { purpose: "metadata", targetUrl: "https://api.crossref.org" }],
      ["list", { includeRevoked: true }],
    ]);
    expect(settingsStore.get().approvals[0]?.revokedAt).toBe(9);
  });
});
