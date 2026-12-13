import { html, nothing, type TemplateResult } from "lit-html";
import type { RetractionView } from "../../../api/ops.gen";
import type { Messages } from "../../../locales";
import { badge } from "../../../ui/badge";
import { icon } from "../../../ui/icons";

/** The statuses worth flagging; "clean" and anything unknown show nothing. */
type FlaggedStatus = "retracted" | "concern" | "corrected";

function flaggedStatus(r: RetractionView | null | undefined): FlaggedStatus | null {
  const s = r?.status;
  return s === "retracted" || s === "concern" || s === "corrected" ? s : null;
}

function badgeLabel(s: FlaggedStatus, m: Messages): string {
  switch (s) {
    case "retracted":
      return m.retractionBadgeRetracted();
    case "concern":
      return m.retractionBadgeConcern();
    case "corrected":
      return m.retractionBadgeCorrected();
  }
}

function bannerText(s: FlaggedStatus, m: Messages): string {
  switch (s) {
    case "retracted":
      return m.retractionBannerRetracted();
    case "concern":
      return m.retractionBannerConcern();
    case "corrected":
      return m.retractionBannerCorrected();
  }
}

/** Compact badge for a library row; nothing unless the paper is retracted, flagged or corrected. */
export function retractionBadge(
  r: RetractionView | null | undefined,
  m: Messages,
): TemplateResult | typeof nothing {
  const s = flaggedStatus(r);
  if (!s) return nothing;
  return badge({
    label: badgeLabel(s, m),
    tone: s === "retracted" ? "danger" : "warn",
    title: bannerText(s, m),
    className: "retraction-badge",
  });
}

/** Detail-pane banner with the reasons and a link to the notice. */
export function retractionBanner(
  r: RetractionView | null | undefined,
  m: Messages,
): TemplateResult | typeof nothing {
  const s = flaggedStatus(r);
  if (!s || !r) return nothing;
  const reasons = (r.reasons ?? []).filter((x) => x.trim() !== "");
  return html`<div
    class="retraction-banner ${s === "retracted" ? "is-danger" : "is-warn"}"
    role="alert"
    data-testid="retraction-banner"
    data-status=${s}
  >
    <span class="retraction-banner-ic">${icon(s === "retracted" ? "circle-x" : "triangle-alert", 16)}</span>
    <div class="retraction-banner-body">
      <strong class="retraction-banner-title">${bannerText(s, m)}</strong>
      ${reasons.length > 0 ? html`<div class="retraction-banner-reasons">${reasons.join(" · ")}</div>` : nothing}
      ${r.noticeUrl
        ? html`<a
            class="retraction-banner-link"
            href=${r.noticeUrl}
            target="_blank"
            rel="noopener noreferrer"
            data-testid="retraction-notice-link"
            >${m.retractionNoticeLink()}${icon("external-link", 12)}</a
          >`
        : nothing}
    </div>
  </div>`;
}
