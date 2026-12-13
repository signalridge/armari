import { html, nothing, type TemplateResult } from "lit-html";
import type { PaperGetOut } from "../../../api/ops.gen";
import { openReader } from "../../../shell/app";
import { openExportDialog } from "../../cite/state";
import { regenerateCitationKey } from "../../card/state";
import { copyBibtexForPaper, libraryStore, selectPaper } from "../state/library";
import { annotationMarkColorVar } from "../../../ui/annotationColor";
import { badge } from "../../../ui/badge";
import { emptyState } from "../../../ui/controls";
import { list, listItem } from "../../../ui/list";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { card } from "../../../ui/section";
import { toolbar } from "../../../ui/toolbar";
import { truncate } from "../../../ui/truncate";
import { formatVenueBadge } from "../../../ui/venue";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard } from "../../../ui/platform";
import { ensureAnnotationsLoaded, ensureReferencesLoaded, sideCache } from "./detailShared";

export function renderAnnotationsTab(paper: PaperGetOut): TemplateResult {
  ensureAnnotationsLoaded(paper);
  const { m } = useMessages();
  if (sideCache.annotationsLoading && !sideCache.annotationsLoaded) {
    return html`<div class="muted">${m.backendLoading()}</div>`;
  }
  if (sideCache.annotations.length === 0) {
    return emptyState({
      iconName: "highlighter",
      title: m.detailTabAnnotations(),
      description: m.detailAnnotationsEmpty(),
      compact: true,
    });
  }
  return list({
    ariaLabel: m.detailTabAnnotations(),
    density: "compact",
    divided: true,
    role: "list",
    items: sideCache.annotations.map((ann) => {
      const quote = sanitizePaperText(ann.text || ann.comment || m.readerAnnotationNoQuote());
      // The page already sits in the trailing badge; the subtitle is the comment only.
      const sub = ann.comment && ann.text ? sanitizePaperText(ann.comment) : "";
      return listItem({
        id: ann.id,
        role: "listitem",
        title: quote,
        subtitle: sub,
        // Same colour as the highlight on the page; the quote text carries the meaning, the swatch is a glance cue.
        leading: html`<span class="detail-hl-mark" style=${`background-color: ${annotationMarkColorVar(ann.color)}`} aria-hidden="true"></span>`,
        trailing: badge({ label: m.listPageLabel(String(ann.page || 1)), className: "detail-page-badge" }),
        onClick: () => openReader(paper.id, ann.attachmentId, ann.page, ann.locator ?? null),
      });
    }),
  });
}

export function renderRefsTab(paper: PaperGetOut): TemplateResult {
  ensureReferencesLoaded(paper);
  const lib = libraryStore.get();
  const { m } = useMessages();
  const parsedRefs = sideCache.references;

  return html`<div class="insp-stack">
    ${toolbar({
      ariaLabel: m.detailTabRefs(),
      overflowLabel: m.toolbarMoreActions(),
      className: "refs-toolbar",
      leading: html`<span class="mono muted ui-truncate ui-truncate-1" title=${paper.citationKey || ""}>
        ${paper.citationKey || m.settingsValueNotSet()}
      </span>`,
      items: [
        {
          id: "regen-key",
          label: m.regenCiteKeyBtn(),
          iconName: "refresh-cw",
          variant: "secondary",
          priority: 5,
          onSelect: () => void regenerateCitationKey(paper.id, paper.revision),
        },
        {
          id: "cite-export",
          label: m.detailCiteExportBtn(),
          iconName: "quote",
          variant: "secondary",
          priority: 8,
          onSelect: () => openExportDialog({ tab: "formatted", paperId: paper.id, scopeKind: "selected" }),
        },
        {
          id: "copy-bib",
          label: m.copyBibtex(),
          iconName: "copy",
          variant: "secondary",
          disabled: lib.detailBibtex === null,
          priority: 9,
          onSelect: () => void copyBibtexForPaper(paper, copyToClipboard, m.filerefCopied()),
        },
      ],
    })}

    ${lib.detailRelated.length > 0
      ? html`<div class="insp-stack">
          <div class="meta-label-text">${m.detailRelatedHeading()}</div>
          ${card({
            padding: "none",
            children: list({
              ariaLabel: m.detailRelatedHeading(),
              density: "compact",
              divided: true,
              role: "list",
              items: lib.detailRelated.map((rel) =>
                listItem({
                  id: `rel-${rel.paperId}`,
                  role: "listitem",
                  title: sanitizePaperText(rel.title),
                  subtitle: [
                    formatVenueBadge(rel.venue, undefined, rel.year).text,
                    rel.citationRelation && rel.citationRelation !== "none" ? rel.citationRelation : "",
                  ]
                    .filter(Boolean)
                    .join(" · "),
                  trailing: html`<span class="mono muted">${rel.score.toFixed(2)}</span>`,
                  onClick: () => selectPaper(rel.paperId),
                }),
              ),
            }),
          })}
        </div>`
      : nothing}

    ${parsedRefs.length > 0
      ? html`<div class="insp-stack">
          <div class="meta-label-text">${m.detailParsedRefsHeading()}</div>
          ${card({
            padding: "none",
            children: list({
              ariaLabel: m.detailParsedRefsHeading(),
              density: "compact",
              divided: true,
              role: "list",
              items: parsedRefs.map((ref) => {
                const title = sanitizePaperText(ref.title || ref.raw || "");
                const meta = [ref.authors, ref.doi, ref.year].filter(Boolean).join(" · ");
                return listItem({
                  id: `ref-${ref.id}`,
                  role: "listitem",
                  title: title || m.settingsValueNotSet(),
                  subtitle: meta || undefined,
                  trailing: ref.matchedPaperId
                    ? badge({ label: m.workspaceLibrary(), tone: "accent" })
                    : nothing,
                  onClick: ref.matchedPaperId ? () => selectPaper(ref.matchedPaperId!) : undefined,
                });
              }),
            }),
          })}
        </div>`
      : lib.detailRelated.length === 0
        ? html`<div class="muted">${m.detailReferencesEmpty()}</div>`
        : nothing}
  </div>`;
}
