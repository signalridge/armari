import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { appStore, closeImportDialog, openImportDialog } from "../../../shell/app";
import { settingsStore } from "../../settings/state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { parseStagedInput, renderImportDialog, submitStagedImports } from "./ImportDialog";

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

describe("ImportDialog UI v2 polish", () => {
  const initialApp = appStore.get();
  const initialSettings = settingsStore.get();

  afterEach(() => {
    closeImportDialog();
    const seq = appStore.get().importOpenSeq;
    appStore.set({ ...initialApp, importOpenSeq: seq });
    settingsStore.set(initialSettings);
    setActiveCatalogLocale("en");
  });

  test("explains privacy mode in plain words with privacy link, omits unlabeled plus & empty preview box, and drops check icon when disabled", () => {
    setActiveCatalogLocale("de");
    openImportDialog([], "standard");
    appStore.update((s) => ({
      ...s,
      headless: true,
      canExposePaths: false,
      importStagedPaths: [],
    }));
    settingsStore.update((s) => ({
      ...s,
      privacy: {
        defaultNetworkMode: "no_upstream",
        effectiveMode: "no_upstream",
        features: s.privacy?.features ?? {
          scrapeIdentifier: false,
          scrapeTitle: false,
          downloadPdf: false,
          layoutParse: false,
          embedding: false,
          extract: false,
          updateCheck: false,
        },
      },
    }));

    const emptyHtml = renderTemplateToText(renderImportDialog(() => {}));
    // (1) Plain-language privacy consequence + link to privacy settings
    expect(emptyHtml).toContain("Kein Upstream:");
    expect(emptyHtml).toContain("Spiegelserver");
    expect(emptyHtml).toContain("import-privacy-link");
    // (2) No unlabeled '+' icon box inside paste area
    expect(emptyHtml).not.toContain("import-drop-icon");
    // (3) Empty-preview box hidden until items are staged
    expect(emptyHtml).not.toContain("import-empty-hint");
    expect(emptyHtml).not.toContain("import-staged-box");
    // (4) Disabled primary button omits check icon
    const footerHtml = emptyHtml.split('<footer class="ui-dialog-footer">')[1] ?? "";
    expect(footerHtml).toContain("Paper importieren");
    expect(footerHtml).not.toContain("<svg");
  });

  test("URL import goes through import.identifier or paper.create + scrape.apply, and successful items are deselected before retry", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      scrape: {
        site: async ({ url }: { url: string }) => {
          calls.push({ op: "scrape.site", input: url });
          if (url.includes("openreview")) {
            return {
              candidate: {
                candidateToken: "tok-or",
                title: "OpenReview Paper",
                openAccessPdfUrl: "https://openreview.net/pdf?id=abc",
              },
            };
          }
          if (url.includes("acl")) {
            return {
              candidate: {
                candidateToken: "tok-acl",
                title: "ACL Paper",
                doi: "10.18653/v1/2024.acl-long.1",
                openAccessPdfUrl: "https://aclanthology.org/2024.acl-long.1.pdf",
              },
            };
          }
          throw new Error("network down");
        },
        apply: async (input: unknown) => {
          calls.push({ op: "scrape.apply", input });
          return { paperId: "p-or", source: "site", revision: 2, appliedFields: ["title", "open_access_pdf_url"] };
        },
      },
      paper: {
        create: async (input: unknown) => {
          calls.push({ op: "paper.create", input });
          return { id: "p-or", revision: 1 };
        },
      },
      import: {
        identifier: async (input: unknown) => {
          calls.push({ op: "import.identifier", input });
          return { paper: { id: "p-acl" }, duplicate: false };
        },
      },
    } as unknown as OpClient);

    const staged = parseStagedInput(
      [
        "https://openreview.net/forum?id=abc",
        "https://aclanthology.org/2024.acl-long.1/",
        "https://example.org/broken",
      ].join("\n"),
    );

    const res = await submitStagedImports(staged, "managed");
    expect(res.imported).toBe(2);
    expect(res.failed).toBe(1);

    // Non-DOI/arXiv URL created draft and called scrape.apply with candidateToken.
    expect(calls.some((c) => c.op === "paper.create")).toBe(true);
    expect(calls.some((c) => c.op === "scrape.apply" && (c.input as { candidateToken?: string }).candidateToken === "tok-or")).toBe(true);

    // DOI URL routed through import.identifier + scrape.apply for OA PDF.
    expect(calls.some((c) => c.op === "import.identifier" && (c.input as { identifier?: string }).identifier === "10.18653/v1/2024.acl-long.1")).toBe(true);

    // Succeeded items are deselected so retrying only submits the failed item.
    expect(staged[0]!.outcome).toBe("imported");
    expect(staged[0]!.selected).toBe(false);
    expect(staged[1]!.outcome).toBe("imported");
    expect(staged[1]!.selected).toBe(false);
    expect(staged[2]!.outcome).toBe("failed");
    expect(staged[2]!.selected).toBe(true);

    resetOpClient();
  });

  test("URL import without DOI fills the draft itself when applying the candidate token fails", async () => {
    const updated: Array<{ status?: string; title?: string; expectedRevision?: number }> = [];
    setOpClientForTests({
      scrape: {
        site: async () => ({ candidate: { candidateToken: "expired", title: "Site Paper", year: 2024 } }),
        apply: async () => {
          throw new Error("candidate token expired");
        },
      },
      paper: {
        create: async () => ({ id: "p-1", revision: 1 }),
        update: async (input: { status?: string; title?: string; expectedRevision?: number }) => {
          updated.push(input);
          return { id: "p-1", revision: 2 };
        },
      },
    } as unknown as OpClient);

    const staged = parseStagedInput("https://openreview.net/forum?id=abc");
    const res = await submitStagedImports(staged, "managed");
    expect(res).toMatchObject({ imported: 1, failed: 0 });
    expect(updated).toHaveLength(1);
    expect(updated[0]).toMatchObject({ status: "ok", title: "Site Paper", expectedRevision: 1 });

    resetOpClient();
  });

  test("PMID lines and EndNote text are recognized, and a PDF that was not attached is reported", async () => {
    const parsed = parseStagedInput("PMID: 31452104\nhttps://pubmed.ncbi.nlm.nih.gov/31452104/\n31452104.pdf");
    expect(parsed.map((i) => [i.kind, i.detectedId])).toEqual([
      ["pmid", "PMID:31452104"],
      ["pmid", "PMID:31452104"],
      ["pdf", undefined],
    ]);

    const formats: Array<string | undefined> = [];
    setOpClientForTests({
      import: {
        bibliography: async (input: { format?: string }) => {
          formats.push(input.format);
          return {
            items: [{ source: "x", outcome: "imported", paperId: "p1", attachmentError: "file not found" }],
            imported: 1,
            duplicates: 0,
            failed: 0,
          };
        },
      },
    } as unknown as OpClient);
    const endnote = parseStagedInput("%0 Journal Article\n%T A title with {braces}\n%A Smith, J @ X");
    const res = await submitStagedImports(endnote, "managed");
    expect(formats).toEqual(["endnote"]);
    expect(res).toMatchObject({ imported: 1, failed: 0 });
    expect(endnote[0]).toMatchObject({ outcome: "imported", warning: "file not found" });
    resetOpClient();
  });
});
