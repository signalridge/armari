import { html, nothing, type TemplateResult } from "lit-html";
import type { CreatorInput, PaperGetOut } from "../../../api/ops.gen";
import { regenerateCitationKey } from "../../card/state";
import {
  libraryStore,
  updatePaperMetadata,
  type PaperUpdatePatch,
} from "../state/library";
import { buildHighlightSlices, sanitizePaperText } from "../../../ui/sanitizer";
import { button, iconButton, textarea, textInput } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { toSentenceCaseTitle } from "../../../ui/creators";
import { formatPaperStatusLabel, useMessages } from "../../../i18n/i18n";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { refreshDetailView } from "./detailShared";

export function renderInlineMarkdownNodes(raw: string): Array<string | TemplateResult> {
  const text = sanitizePaperText(raw);
  const parts: Array<string | TemplateResult> = [];
  const tokenRe = /`([^`\n]+)`|\*\*([^*\n]+)\*\*|\*([^*\n]+)\*/g;
  let lastIdx = 0;
  let match: RegExpExecArray | null;
  while ((match = tokenRe.exec(text)) !== null) {
    if (match.index > lastIdx) {
      parts.push(text.slice(lastIdx, match.index));
    }
    if (match[1] !== undefined) {
      parts.push(html`<code>${match[1]}</code>`);
    } else if (match[2] !== undefined) {
      parts.push(html`<strong>${match[2]}</strong>`);
    } else if (match[3] !== undefined) {
      parts.push(html`<em>${match[3]}</em>`);
    }
    lastIdx = match.index + match[0].length;
  }
  if (lastIdx < text.length) {
    parts.push(text.slice(lastIdx));
  }
  return parts;
}

export function renderSafeMarkdownBlocks(md: string): TemplateResult {
  void buildHighlightSlices;
  const lines = sanitizePaperText(md).replace(/\r\n/g, "\n").split("\n");
  const blocks: TemplateResult[] = [];
  let listItems: string[] = [];
  let codeLines: string[] | null = null;

  const flushList = () => {
    if (listItems.length > 0) {
      const items = listItems;
      listItems = [];
      blocks.push(html`<ul>${items.map((li) => html`<li>${renderInlineMarkdownNodes(li)}</li>`)}</ul>`);
    }
  };

  for (const line of lines) {
    if (line.trim().startsWith("```")) {
      flushList();
      if (codeLines === null) {
        codeLines = [];
      } else {
        blocks.push(html`<pre><code>${codeLines.join("\n")}</code></pre>`);
        codeLines = null;
      }
      continue;
    }
    if (codeLines !== null) {
      codeLines.push(line);
      continue;
    }
    const trimmed = line.trim();
    if (!trimmed) {
      flushList();
      continue;
    }
    const headingMatch = /^(#{1,6})\s+(.+)$/.exec(trimmed);
    if (headingMatch) {
      flushList();
      const level = headingMatch[1]!.length;
      const content = headingMatch[2]!;
      blocks.push(
        level <= 2
          ? html`<h4>${renderInlineMarkdownNodes(content)}</h4>`
          : html`<h5>${renderInlineMarkdownNodes(content)}</h5>`,
      );
      continue;
    }
    const bulletMatch = /^[-*+]\s+(.+)$/.exec(trimmed);
    if (bulletMatch) {
      listItems.push(bulletMatch[1]!);
      continue;
    }
    flushList();
    blocks.push(html`<p>${renderInlineMarkdownNodes(trimmed)}</p>`);
  }
  flushList();
  if (codeLines !== null && codeLines.length > 0) {
    blocks.push(html`<pre><code>${codeLines.join("\n")}</code></pre>`);
  }

  return html`<div class="insp-md">${blocks}</div>`;
}

export interface MetadataEditDraft {
  paperId: string;
  revision: number;
  title: string;
  type: string;
  status: string;
  venue: string;
  venueShort: string;
  year: string;
  date: string;
  volume: string;
  issue: string;
  pages: string;
  publisher: string;
  doi: string;
  arxivId: string;
  pmid: string;
  url: string;
  language: string;
  citationKey: string;
  abstract: string;
  initialPaper: PaperGetOut;
  creators: Array<{ role: string; given: string; family: string; literal: string; orcid?: string }>;
  busy: boolean;
  error: string | null;
}

const metaDrafts = new Map<string, MetadataEditDraft>();
let activeDraftPaperId: string | null = null;

function setPaperDraft(paperId: string, next: MetadataEditDraft | null): void {
  if (next === null) {
    metaDrafts.delete(paperId);
    if (activeDraftPaperId === paperId) activeDraftPaperId = null;
  } else {
    metaDrafts.set(paperId, next);
    activeDraftPaperId = paperId;
  }
}

export function resetDetailMetadataDraft(): void {
  metaDrafts.clear();
  activeDraftPaperId = null;
}

registerLibraryScopedReset(resetDetailMetadataDraft);

export function startPaperMetadataEdit(paper: PaperGetOut): void {
  setPaperDraft(paper.id, {
    paperId: paper.id,
    revision: paper.revision,
    initialPaper: paper,
    title: paper.title ?? "",
    type: paper.type || "article",
    status: paper.status || "draft",
    venue: paper.venue ?? "",
    venueShort: paper.venueShort ?? "",
    year: paper.year != null ? String(paper.year) : "",
    date: paper.date ?? "",
    volume: paper.volume ?? "",
    issue: paper.issue ?? "",
    pages: paper.pages ?? "",
    publisher: paper.publisher ?? "",
    doi: paper.doi ?? "",
    arxivId: paper.arxivId ?? "",
    pmid: paper.pmid ?? "",
    url: paper.url ?? "",
    language: paper.language ?? "",
    citationKey: paper.citationKey ?? "",
    abstract: paper.abstract ?? "",
    creators: (paper.creators ?? []).map((c) => ({
      role: c.role || "author",
      given: c.given ?? "",
      family: c.family ?? "",
      literal: c.literal ?? "",
      orcid: c.orcid || undefined,
    })),
    busy: false,
    error: null,
  });
  refreshDetailView();
}

export function cancelPaperMetadataEdit(paperId?: string): void {
  const targetId = paperId ?? libraryStore.get().detailPaper?.id ?? activeDraftPaperId;
  if (targetId) {
    setPaperDraft(targetId, null);
  } else {
    resetDetailMetadataDraft();
  }
  refreshDetailView();
}

export function getMetadataEditDraft(paperId?: string): MetadataEditDraft | null {
  const targetId = paperId ?? libraryStore.get().detailPaper?.id ?? activeDraftPaperId;
  if (!targetId) return null;
  return metaDrafts.get(targetId) ?? null;
}

export function syncMetadataDraftForPaper(paper: PaperGetOut): void {
  activeDraftPaperId = metaDrafts.has(paper.id) ? paper.id : activeDraftPaperId;
  if (paper.deletedAt != null) {
    setPaperDraft(paper.id, null);
  }
}

export function bumpMetadataDraftAfterQuickPatch(paper: PaperGetOut, startRev: number): void {
  const existing = metaDrafts.get(paper.id);
  if (existing && existing.revision === startRev) {
    setPaperDraft(paper.id, {
      ...existing,
      revision: paper.revision,
      initialPaper: paper,
    });
  }
}

function buildPaperUpdateFromDraft(
  baseline: PaperGetOut,
  draft: MetadataEditDraft,
): PaperUpdatePatch {
  const patch: PaperUpdatePatch = {};
  const trimmedTitle = draft.title.trim();
  if (trimmedTitle !== (baseline.title ?? "")) patch.title = trimmedTitle;
  if (draft.type !== (baseline.type || "article")) patch.type = draft.type;
  if (draft.status !== (baseline.status || "draft")) patch.status = draft.status;
  if (draft.venue !== (baseline.venue ?? "")) patch.venue = draft.venue || null;
  if (draft.venueShort !== (baseline.venueShort ?? "")) patch.venueShort = draft.venueShort || null;

  const trimmedYear = draft.year.trim();
  const parsedYear = trimmedYear ? Number(trimmedYear) : null;
  const origYear = baseline.year ?? null;
  if (
    (parsedYear === null && origYear !== null) ||
    (parsedYear !== null && Number.isInteger(parsedYear) && parsedYear !== origYear)
  ) {
    patch.year = parsedYear;
  }

  if (draft.date !== (baseline.date ?? "")) patch.date = draft.date || null;
  if (draft.volume !== (baseline.volume ?? "")) patch.volume = draft.volume || null;
  if (draft.issue !== (baseline.issue ?? "")) patch.issue = draft.issue || null;
  if (draft.pages !== (baseline.pages ?? "")) patch.pages = draft.pages || null;
  if (draft.publisher !== (baseline.publisher ?? "")) patch.publisher = draft.publisher || null;
  if (draft.doi !== (baseline.doi ?? "")) patch.doi = draft.doi || null;
  if (draft.arxivId !== (baseline.arxivId ?? "")) patch.arxivId = draft.arxivId || null;
  if (draft.pmid !== (baseline.pmid ?? "")) patch.pmid = draft.pmid || null;
  if (draft.url !== (baseline.url ?? "")) patch.url = draft.url || null;
  if (draft.language !== (baseline.language ?? "")) patch.language = draft.language || null;
  if (draft.citationKey.trim() !== (baseline.citationKey ?? "")) {
    patch.citationKey = draft.citationKey.trim() || null;
  }
  if (draft.abstract !== (baseline.abstract ?? "")) patch.abstract = draft.abstract || null;

  const cleanCreators: CreatorInput[] = draft.creators
    .map((c) => ({
      role: c.role || "author",
      given: c.given.trim() || undefined,
      family: c.family.trim(),
      literal: c.literal.trim() || undefined,
      orcid: c.orcid?.trim() || undefined,
    }))
    .filter((c) => Boolean(c.given || c.family || c.literal));

  const origCreators: CreatorInput[] = (baseline.creators ?? []).map((c) => ({
    role: c.role || "author",
    given: c.given?.trim() || undefined,
    family: c.family?.trim() ?? "",
    literal: c.literal?.trim() || undefined,
    orcid: c.orcid?.trim() || undefined,
  }));

  if (JSON.stringify(cleanCreators) !== JSON.stringify(origCreators)) {
    patch.creators = cleanCreators;
  }
  return patch;
}

export function renderMetadataEditForm(paper: PaperGetOut, draft: MetadataEditDraft): TemplateResult {
  const { m } = useMessages();
  const fs = paper.fieldSources ?? {};
  const lockBadge = (field: string) =>
    fs[field] === "user"
      ? html`<span class="meta-lock" title=${m.detailUserLockedHint()}>${icon("lock", 12)}</span>`
      : nothing;
  const hasExternalRevisionBump = paper.revision !== draft.revision;
  const yearInvalid = Boolean(draft.year.trim() && !/^\d{1,4}$/.test(draft.year.trim()));

  const submit = async () => {
    const curDraft = metaDrafts.get(paper.id) ?? draft;
    if (curDraft.busy) return;
    if (paper.revision !== curDraft.revision) {
      setPaperDraft(paper.id, { ...curDraft, error: m.detailEditorRevisionChangedWarning() });
      refreshDetailView();
      return;
    }
    if (!curDraft.title.trim()) {
      setPaperDraft(paper.id, { ...curDraft, error: m.detailTitleRequiredError() });
      refreshDetailView();
      return;
    }
    const trimmedYear = curDraft.year.trim();
    if (trimmedYear && !/^\d{1,4}$/.test(trimmedYear)) {
      setPaperDraft(paper.id, { ...curDraft, error: m.detailInvalidYearError() });
      refreshDetailView();
      return;
    }
    const patch = buildPaperUpdateFromDraft(curDraft.initialPaper, curDraft);
    if (Object.keys(patch).length === 0) {
      setPaperDraft(paper.id, null);
      refreshDetailView();
      return;
    }
    setPaperDraft(paper.id, { ...curDraft, busy: true, error: null });
    refreshDetailView();
    const res = await updatePaperMetadata(paper.id, curDraft.revision, patch, {
      showSavedToast: true,
    });
    if (res.ok) {
      setPaperDraft(paper.id, null);
    } else {
      const latest = metaDrafts.get(paper.id);
      if (latest) {
        setPaperDraft(paper.id, { ...latest, busy: false });
      }
    }
    refreshDetailView();
  };

  return html`<div class="meta-editor">
    <div class="insp-inline">
      <strong>${m.paperEditTitle()}</strong>
      <span class="grow"></span>
      <span class="mono muted">${m.revisionLabel(draft.revision)}</span>
    </div>

    ${hasExternalRevisionBump
      ? html`<div class="warn-box">
          <div class="insp-inline">
            ${icon("circle-alert", 14)}
            <span class="grow">${m.detailEditorRevisionChangedWarning()}</span>
            ${button({
              label: m.detailReloadLatestBtn(),
              size: "xs",
              variant: "secondary",
              onClick: () => startPaperMetadataEdit(paper),
            })}
          </div>
        </div>`
      : nothing}

    ${draft.error
      ? card({
          tone: "danger",
          padding: "sm",
          children: html`<div class="meta-val-err" role="alert">${draft.error}</div>`,
        })
      : nothing}

    <div class="meta-label-block">
      <div class="insp-inline">
        <span class="meta-label-text">${m.paperEditFieldTitle()} ${lockBadge("title")}</span>
        <span class="grow"></span>
        ${draft.title.trim()
          ? button({
              label: m.titleSentenceCaseBtn(),
              size: "xs",
              variant: "ghost",
              disabled: draft.busy,
              onClick: () => {
                const d = metaDrafts.get(paper.id);
                if (d) {
                  setPaperDraft(paper.id, { ...d, title: toSentenceCaseTitle(d.title), error: null });
                  refreshDetailView();
                }
              },
            })
          : nothing}
      </div>
      ${textInput({
        size: "sm",
        value: draft.title,
        disabled: draft.busy,
        ariaLabel: m.paperEditFieldTitle(),
        onInput: (val) => {
          const d = metaDrafts.get(paper.id);
          if (!d) return;
          const hadErr = Boolean(d.error);
          const wasBlank = !d.title.trim();
          const isBlank = !val.trim();
          d.title = val;
          d.error = null;
          if (hadErr || wasBlank !== isBlank) {
            refreshDetailView();
          }
        },
      })}
    </div>

    <div class="meta-two-col">
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldType()} ${lockBadge("type")}</span>
        ${select({
          size: "sm",
          ariaLabel: m.paperEditFieldType(),
          value: draft.type,
          disabled: draft.busy,
          options: [
            { value: "article", label: m.paperTypeArticle() },
            { value: "conference", label: m.paperTypeConference() },
            { value: "preprint", label: m.paperTypePreprint() },
            { value: "book", label: m.paperTypeBook() },
            { value: "chapter", label: m.paperTypeChapter() },
            { value: "thesis", label: m.paperTypeThesis() },
            { value: "report", label: m.paperTypeReport() },
            { value: "other", label: m.paperTypeOther() },
          ],
          onChange: (next) => {
            const d = metaDrafts.get(paper.id);
            if (d) {
              setPaperDraft(paper.id, { ...d, type: next });
              refreshDetailView();
            }
          },
        })}
      </label>

      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldStatus()}</span>
        ${select({
          size: "sm",
          ariaLabel: m.paperEditFieldStatus(),
          value: draft.status,
          disabled: draft.busy,
          options: [
            { value: "draft", label: formatPaperStatusLabel("draft", m) },
            { value: "needs_review", label: formatPaperStatusLabel("needs_review", m) },
            { value: "ok", label: formatPaperStatusLabel("ok", m) },
          ],
          onChange: (next) => {
            const d = metaDrafts.get(paper.id);
            if (d) {
              setPaperDraft(paper.id, { ...d, status: next });
              refreshDetailView();
            }
          },
        })}
      </label>
    </div>

    <div class="meta-label-block">
      <div class="insp-inline">
        <span class="meta-label-text">${m.paperEditCreatorsLabel()} ${lockBadge("creators")}</span>
        <span class="grow"></span>
        ${button({
          label: m.paperCreatorsAddBtn(),
          size: "xs",
          variant: "ghost",
          iconName: "plus",
          disabled: draft.busy,
          onClick: () => {
            const d = metaDrafts.get(paper.id);
            if (!d) return;
            setPaperDraft(paper.id, {
              ...d,
              creators: [...d.creators, { role: "author", given: "", family: "", literal: "" }],
            });
            refreshDetailView();
          },
        })}
      </div>
      <div class="insp-stack">
        ${draft.creators.map(
          (c, idx) => html`<div class="meta-creator-card">
            <div class="creator-edit-main">
              ${select({
                size: "sm",
                ariaLabel: m.paperEditCreatorsLabel(),
                value: c.role,
                disabled: draft.busy,
                options: [
                  { value: "author", label: m.paperCreatorRoleAuthor() },
                  { value: "editor", label: m.paperCreatorRoleEditor() },
                  { value: "translator", label: m.paperCreatorRoleTranslator() },
                ],
                onChange: (next) => {
                  const d = metaDrafts.get(paper.id);
                  if (!d) return;
                  setPaperDraft(paper.id, {
                    ...d,
                    creators: d.creators.map((item, i) =>
                      i === idx ? { ...item, role: next } : item,
                    ),
                  });
                  refreshDetailView();
                },
              })}
              ${textInput({
                size: "sm",
                placeholder: m.paperCreatorGiven(),
                ariaLabel: m.paperCreatorGiven(),
                value: c.given,
                disabled: draft.busy,
                onInput: (val) => {
                  const d = metaDrafts.get(paper.id);
                  if (!d) return;
                  const target = d.creators[idx];
                  if (target) target.given = val;
                },
              })}
              ${textInput({
                size: "sm",
                placeholder: m.paperCreatorFamily(),
                ariaLabel: m.paperCreatorFamily(),
                value: c.family,
                disabled: draft.busy,
                onInput: (val) => {
                  const d = metaDrafts.get(paper.id);
                  if (!d) return;
                  const target = d.creators[idx];
                  if (target) target.family = val;
                },
              })}
              ${iconButton({
                iconName: "x",
                size: "xs",
                ariaLabel: m.paperCreatorRemoveAria(),
                disabled: draft.busy,
                onClick: () => {
                  const d = metaDrafts.get(paper.id);
                  if (!d) return;
                  setPaperDraft(paper.id, {
                    ...d,
                    creators: d.creators.filter((_, i) => i !== idx),
                  });
                  refreshDetailView();
                },
              })}
            </div>
            ${textInput({
              size: "sm",
              placeholder: m.paperCreatorLiteral(),
              ariaLabel: m.paperCreatorLiteral(),
              value: c.literal,
              disabled: draft.busy,
              onInput: (val) => {
                const d = metaDrafts.get(paper.id);
                if (!d) return;
                const target = d.creators[idx];
                if (target) target.literal = val;
              },
            })}
          </div>`,
        )}
      </div>
    </div>

    <div class="meta-two-col">
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldVenue()} ${lockBadge("venue")}</span>
        ${textInput({
          size: "sm",
          value: draft.venue,
          ariaLabel: m.paperEditFieldVenue(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.venue = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldVenueShort()} ${lockBadge("venue_short")}</span>
        ${textInput({
          size: "sm",
          value: draft.venueShort,
          ariaLabel: m.paperEditFieldVenueShort(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.venueShort = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldYear()} ${lockBadge("year")}</span>
        ${textInput({
          size: "sm",
          value: draft.year,
          ariaLabel: m.paperEditFieldYear(),
          error: yearInvalid ? m.detailInvalidYearError() : undefined,
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (!d) return;
            const prevInvalid = Boolean(d.year.trim() && !/^\d{1,4}$/.test(d.year.trim()));
            const nextInvalid = Boolean(val.trim() && !/^\d{1,4}$/.test(val.trim()));
            const hadErr = Boolean(d.error);
            d.year = val;
            d.error = null;
            if (prevInvalid !== nextInvalid || hadErr) {
              refreshDetailView();
            }
          },
        })}
        ${yearInvalid ? html`<span class="meta-val-err">${m.detailInvalidYearError()}</span>` : nothing}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldDate()} ${lockBadge("date")}</span>
        ${textInput({
          size: "sm",
          placeholder: "YYYY-MM-DD",
          value: draft.date,
          ariaLabel: m.paperEditFieldDate(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.date = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldVolume()} ${lockBadge("volume")}</span>
        ${textInput({
          size: "sm",
          value: draft.volume,
          ariaLabel: m.paperEditFieldVolume(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.volume = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldIssue()} ${lockBadge("issue")}</span>
        ${textInput({
          size: "sm",
          value: draft.issue,
          ariaLabel: m.paperEditFieldIssue(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.issue = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldPages()} ${lockBadge("pages")}</span>
        ${textInput({
          size: "sm",
          value: draft.pages,
          ariaLabel: m.paperEditFieldPages(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.pages = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldPublisher()} ${lockBadge("publisher")}</span>
        ${textInput({
          size: "sm",
          value: draft.publisher,
          ariaLabel: m.paperEditFieldPublisher(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.publisher = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldDoi()} ${lockBadge("doi")}</span>
        ${textInput({
          size: "sm",
          className: "mono",
          value: draft.doi,
          ariaLabel: m.paperEditFieldDoi(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.doi = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldArxiv()} ${lockBadge("arxiv_id")}</span>
        ${textInput({
          size: "sm",
          className: "mono",
          value: draft.arxivId,
          ariaLabel: m.paperEditFieldArxiv(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.arxivId = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldPmid()} ${lockBadge("pmid")}</span>
        ${textInput({
          size: "sm",
          className: "mono",
          value: draft.pmid,
          ariaLabel: m.paperEditFieldPmid(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.pmid = val;
          },
        })}
      </label>
      <label class="meta-label-block">
        <span class="meta-label-text">${m.paperEditFieldLanguage()} ${lockBadge("language")}</span>
        ${textInput({
          size: "sm",
          value: draft.language,
          ariaLabel: m.paperEditFieldLanguage(),
          disabled: draft.busy,
          onInput: (val) => {
            const d = metaDrafts.get(paper.id);
            if (d) d.language = val;
          },
        })}
      </label>
    </div>

    <label class="meta-label-block">
      <span class="meta-label-text">${m.paperEditFieldUrl()} ${lockBadge("url")}</span>
      ${textInput({
        size: "sm",
        className: "mono",
        value: draft.url,
        ariaLabel: m.paperEditFieldUrl(),
        disabled: draft.busy,
        onInput: (val) => {
          const d = metaDrafts.get(paper.id);
          if (d) d.url = val;
        },
      })}
    </label>

    <div class="meta-label-block">
      <div class="insp-inline">
        <span class="meta-label-text">${m.paperEditFieldCitationKey()} ${lockBadge("citation_key")}</span>
        <span class="grow"></span>
        ${button({
          label: m.regenCiteKeyBtn(),
          iconName: "refresh-cw",
          size: "xs",
          variant: "ghost",
          disabled: draft.busy || hasExternalRevisionBump,
          onClick: async () => {
            await regenerateCitationKey(paper.id, draft.revision);
            const refreshed = libraryStore.get().detailPaper;
            const d = metaDrafts.get(paper.id);
            if (refreshed && refreshed.id === paper.id && d) {
              setPaperDraft(paper.id, {
                ...d,
                citationKey: refreshed.citationKey ?? "",
                revision: refreshed.revision,
                initialPaper: refreshed,
                error: null,
              });
              refreshDetailView();
            }
          },
        })}
      </div>
      ${textInput({
        size: "sm",
        className: "mono",
        value: draft.citationKey,
        placeholder: paper.status === "draft" ? m.detailCitationKeyDraftPlaceholder() : undefined,
        ariaLabel: m.paperEditFieldCitationKey(),
        disabled: draft.busy,
        onInput: (val) => {
          const d = metaDrafts.get(paper.id);
          if (d) d.citationKey = val;
        },
      })}
    </div>

    <label class="meta-label-block">
      <span class="meta-label-text">${m.paperEditFieldAbstract()} ${lockBadge("abstract")}</span>
      ${textarea({
        rows: 4,
        value: draft.abstract,
        disabled: draft.busy,
        onInput: (val) => {
          const d = metaDrafts.get(paper.id);
          if (d) d.abstract = val;
        },
      })}
    </label>

    <div class="insp-inline">
      <span class="grow"></span>
      ${button({
        label: m.settingsCancel(),
        size: "sm",
        variant: "secondary",
        disabled: draft.busy,
        onClick: () => cancelPaperMetadataEdit(paper.id),
      })}
      ${button({
        label: m.paperEditSave(),
        size: "sm",
        variant: "primary",
        disabled: draft.busy || hasExternalRevisionBump,
        onClick: () => void submit(),
      })}
    </div>
  </div>`;
}
