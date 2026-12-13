import { html, nothing, type TemplateResult } from "lit-html";
import type { AttachmentView, PaperGetOut } from "../../../api/ops.gen";
import { useMessages } from "../../../i18n/i18n";
import { navigate } from "../../../shell/app";
import { button } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import {
  ensureOcrOffer,
  ocrParseStore,
  ocrRunState,
  ocrServiceLabel,
  startOcrParse,
  type OcrOffer,
  type OcrRunState,
} from "../state/ocrParse";

/** The PDF whose missing text layer the notice is about: the main attachment, else the first. */
function ocrCandidate(paper: PaperGetOut): AttachmentView | null {
  const main = (paper.attachments ?? []).find((a) => a.role === "main") ?? paper.attachments?.[0];
  if (!main || main.contentType !== "application/pdf" || main.hasTextLayer !== false) return null;
  if (main.state === "missing" || main.state === "remote") return null;
  return main;
}

/**
 * Calm indicator for a scanned PDF (spec §8.3: `has_text_layer = 0`): the file has no text layer, so
 * full-text search skips it. With an enabled, reachable and approved layout parser (MinerU,
 * PaddleOCR, Docling) it offers to re-parse just this PDF; progress follows the job events and the
 * notice goes away once the paper reloads with a text layer. Otherwise it points to Settings.
 * Unknown (`null`) and non-PDF attachments show nothing.
 */
export function needsOcrNotice(paper: PaperGetOut): TemplateResult | typeof nothing {
  const main = ocrCandidate(paper);
  if (!main) return nothing;
  ensureOcrOffer(main.id);
  const offer = ocrParseStore.get().offers[main.id]?.offer ?? null;
  return renderNeedsOcr(main, offer, ocrRunState(main.id));
}

/** Pure view of the notice for a given offer and run state (exported for tests). */
export function renderNeedsOcr(att: Pick<AttachmentView, "id">, offer: OcrOffer | null, run: OcrRunState): TemplateResult {
  const { m } = useMessages();
  const openSettings = () => navigate({ name: "settings", section: "parsers" });
  const settingsButton = button({
    label: m.detailNeedsOcrAction(),
    size: "xs",
    variant: "secondary",
    onClick: openSettings,
  });

  let hint: TemplateResult | string = m.detailNeedsOcrHint();
  let action: TemplateResult = settingsButton;
  if (run.kind === "running") {
    action = button({
      label: m.detailNeedsOcrParsing(ocrServiceLabel(run.service)),
      size: "xs",
      variant: "secondary",
      disabled: true,
      loading: true,
    });
  } else if (offer?.status === "available") {
    const name = ocrServiceLabel(offer.service);
    hint = html`${m.detailNeedsOcrParseHint(name)}${offer.remote ? html` ${m.detailNeedsOcrRemoteNote(name)}` : nothing}`;
    action = button({
      label: m.detailNeedsOcrParseAction(name),
      size: "xs",
      variant: "primary",
      onClick: () => void startOcrParse(att),
    });
  } else if (offer?.status === "denied") {
    hint = m.detailNeedsOcrDenied();
  }

  return html`<div class="needs-ocr-notice" role="note" data-testid="needs-ocr-notice">
    <span class="needs-ocr-ic">${icon("file-text", 16)}</span>
    <div class="needs-ocr-body">
      <strong class="needs-ocr-title">${m.detailNeedsOcrTitle()}</strong>
      <div class="needs-ocr-hint">${hint}</div>
      ${run.kind === "failed"
        ? html`<div class="needs-ocr-hint" data-testid="needs-ocr-failed">${m.detailNeedsOcrFailed(run.reason)}</div>`
        : nothing}
      ${action}
    </div>
  </div>`;
}
