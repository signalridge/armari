import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { appStore, closeImportDialog, openImportDialog } from "../../../shell/app";
import { settingsStore } from "../../settings/state/settings";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderImportDialog } from "./ImportDialog";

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
});
