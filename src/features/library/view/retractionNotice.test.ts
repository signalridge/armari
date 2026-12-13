import { nothing } from "lit-html";
import { describe, expect, test } from "bun:test";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { getActiveMessages } from "../../../i18n/localeState";
import { formatJobKindLabel } from "../../../i18n/i18n";
import { retractionBadge, retractionBanner } from "./retractionNotice";

const m = getActiveMessages();

describe("retraction notice", () => {
  test("a retracted paper gets a danger badge and a banner linking to the notice", () => {
    const r = {
      status: "retracted",
      noticeDois: ["10.1000/notice"],
      noticeUrl: "https://doi.org/10.1000/notice",
      reasons: ["Data fabrication"],
    };
    const badgeOut = flattenTemplate(retractionBadge(r, m) as never);
    expect(badgeOut.markup).toContain("ui-badge-danger");
    expect(JSON.stringify(badgeOut.values)).toContain(m.retractionBadgeRetracted());

    const banner = flattenTemplate(retractionBanner(r, m) as never);
    expect(banner.markup).toContain("retraction-banner");
    expect(banner.markup).toContain("is-danger");
    expect(JSON.stringify(banner.values)).toContain("https://doi.org/10.1000/notice");
    expect(JSON.stringify(banner.values)).toContain("Data fabrication");
  });

  test("concern and correction use the warning tone", () => {
    const c = flattenTemplate(retractionBadge({ status: "concern" }, m) as never);
    expect(c.markup).toContain("ui-badge-warn");
    const k = flattenTemplate(retractionBanner({ status: "corrected" }, m) as never);
    expect(k.markup).not.toContain("is-danger");
    expect(JSON.stringify(k.values)).toContain(m.retractionBannerCorrected());
  });

  test("clean, unchecked and missing results show nothing", () => {
    for (const r of [{ status: "clean" }, { status: "unchecked" }, null, undefined]) {
      expect(retractionBadge(r, m)).toBe(nothing);
      expect(retractionBanner(r, m)).toBe(nothing);
    }
  });

  test("the retraction job has its own label", () => {
    expect(formatJobKindLabel("retraction_check", m)).toBe(m.jobKindRetraction());
  });
});

describe("retraction badge placement", () => {
  test("both library layouts render the retraction badge", async () => {
    for (const f of ["libraryRows.ts", "libraryTable.ts"]) {
      const src = await Bun.file(new URL(`./${f}`, import.meta.url)).text();
      expect(src).toContain("retractionBadge(p.retraction");
    }
  });
});
