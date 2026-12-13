import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { messagesIn } from "../../../locales";
import { DEFAULT_LICENSE, DEFAULT_SOURCE_URL, appStore, openNoticesDialog } from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { renderLicensesSection, renderNoticesDialog } from "./AboutLicenseSection";
import { renderStatusBar } from "../../../shell/StatusBar";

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

describe("AGPL-3.0-or-later about, source link, and third-party notices", () => {
  beforeEach(() => {
    appStore.reset();
    settingsStore.reset();
  });

  afterEach(() => {
    appStore.reset();
    settingsStore.reset();
    resetOpClient();
  });

  test("renderLicensesSection displays AGPL-3.0-or-later, source link, and third-party notices trigger", () => {
    appStore.update((s) => ({
      ...s,
      version: "0.1.0",
      license: DEFAULT_LICENSE,
      sourceUrl: DEFAULT_SOURCE_URL,
    }));
    const htmlStr = renderTemplateToText(renderLicensesSection());
    expect(htmlStr).toContain("armari v0.1.0");
    expect(htmlStr).toContain("AGPL-3.0-or-later");
    expect(htmlStr).toContain(`href=${DEFAULT_SOURCE_URL}`);
    expect(htmlStr).toContain("Source code");
    expect(htmlStr).toContain("Third-party notices");
    expect(htmlStr).toContain("CC BY-SA 3.0");
  });

  test("renderLicensesSection honors runtime.source_url override", () => {
    settingsStore.update((s) => ({
      ...s,
      configItems: { ...s.configItems, "runtime.source_url": "https://fork.example.org/armari" },
    }));
    const htmlStr = renderTemplateToText(renderLicensesSection());
    expect(htmlStr).toContain("href=https://fork.example.org/armari");
  });

  test("StatusBar shows source link and third-party notices in web mode and hides them in desktop mode", () => {
    appStore.update((s) => ({
      ...s,
      headless: true,
      canExposePaths: false,
      sourceUrl: "https://fork.example.org/armari",
    }));
    const webHtml = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(webHtml).toContain("href=https://fork.example.org/armari");
    expect(webHtml).toContain("Source code");
    expect(webHtml).toContain("Third-party notices");

    const settingsWebHtml = renderTemplateToText(
      renderStatusBar({ name: "settings", section: "general" }),
    );
    expect(settingsWebHtml).not.toContain("Third-party notices");
    expect(settingsWebHtml).not.toContain("Source code");

    appStore.update((s) => ({
      ...s,
      headless: false,
      canExposePaths: true,
    }));
    const desktopHtml = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(desktopHtml).not.toContain("Third-party notices");
  });

  test("openNoticesDialog fetches notice.get and renders notices modal", async () => {
    setOpClientForTests({
      notice: {
        get: async () => ({
          license: DEFAULT_LICENSE,
          sourceUrl: DEFAULT_SOURCE_URL,
          notices: "# Third-Party Notices\nSample notice body",
        }),
      },
    } as never);

    await openNoticesDialog();
    const modalHtml = renderTemplateToText(renderNoticesDialog());
    expect(modalHtml).toContain("Third-party notices");
    expect(modalHtml).toContain("Sample notice body");
    expect(modalHtml).toContain(`href=${DEFAULT_SOURCE_URL}`);
  });

  test("new AGPL i18n keys exist across all 5 active catalogs", () => {
    for (const tag of ["en", "zh-Hans", "zh-Hant", "de", "ja"] as const) {
      const msgs = messagesIn(tag);
      expect(msgs.aboutFreeSoftwareDesc()).toContain("AGPL-3.0-or-later");
      expect(msgs.aboutSourceCode().length).toBeGreaterThan(0);
      expect(msgs.aboutThirdPartyNotices().length).toBeGreaterThan(0);
    }
  });
});
