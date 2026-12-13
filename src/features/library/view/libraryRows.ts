import { html, nothing, type TemplateResult } from "lit-html";
import type { PaperSearchHitView, PaperSummaryView, PassageHitView } from "../../../api/ops.gen";
import { appStore, openDetailDrawer, openReader, showToast } from "../../../shell/app";
import { downloadRemoteAttachment, syncStore } from "../../settings/state";
import {
  formatPaperCreators,
  libraryStore,
  registerLibraryScrollContainer,
  selectPaper,
  selectPaperRange,
  togglePaperMultiSelect,
  type CompactColumnKey,
} from "../state/library";
import { badge, tag, type TagDotIndex } from "../../../ui/badge";
import { button, iconButton, rowCheck } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { buildHighlightSlices, sanitizePaperText, windowSnippetAroundHit } from "../../../ui/sanitizer";
import { formatPaperStatusLabel, useMessages } from "../../../i18n/i18n";
import { copyToClipboard, formatPlatformPath, shortHash } from "../../../ui/platform";
import { formatVenueBadge } from "../../../ui/venue";
import { focusClickedRow } from "../state/listFocus";
import { retractionBadge } from "./retractionNotice";

export const SEARCH_ROW_HEIGHT = 108;
export let activeSearchHitKey: string | null = null;

export function resolveTagDotIndex(color: string | undefined, fallbackIdx = 0): TagDotIndex {
  const m = /--tag-([1-6])/.exec(color ?? "");
  if (m?.[1]) {
    return Number(m[1]) as TagDotIndex;
  }
  return ((Math.abs(fallbackIdx) % 6) + 1) as TagDotIndex;
}

function stripMarkdownSyntax(raw: string): string {
  return sanitizePaperText(raw)
    .replace(/^#{1,6}\s+/gm, "")
    .replace(/\*\*([^*]+)\*\*/g, "$1")
    .replace(/\*([^*]+)\*/g, "$1")
    .replace(/`([^`]+)`/g, "$1")
    .replace(/\s+/g, " ")
    .trim();
}

export function scheduleScrollContainerSync(onRefresh?: () => void): void {
  if (typeof document === "undefined") return;
  queueMicrotask(() => {
    registerLibraryScrollContainer(
      document.querySelector<HTMLElement>("[data-library-scroll]"),
      onRefresh,
    );
  });
}

/** The Needs Review bucket lists only flagged papers, so a per-row "Needs Review" chip there says nothing. */
function inNeedsReviewBucket(): boolean {
  const sel = libraryStore.get().selection;
  return sel.kind === "bucket" && sel.bucket === "needs_review";
}

export function breadcrumbLabel(): string {
  const lib = libraryStore.get();
  const { m } = useMessages();
  switch (lib.selection.kind) {
    case "bucket":
      switch (lib.selection.bucket) {
        case "unread":
          return m.navUnread();
        case "needs_review":
          return m.navNeedsReview();
        case "mcp_added":
          return m.navMcpAdded();
        case "trash":
          return m.navTrash();
        default:
          return m.navAll();
      }
    case "collection": {
      const cid = lib.selection.collectionId;
      return lib.collections.find((c) => c.id === cid)?.name ?? cid;
    }
    case "tag":
      return lib.selection.tagName;
    case "smartFilter":
      return lib.selection.name;
  }
}

export function handleRowSelectClick(e: MouseEvent, paperId: string, hitKey?: string): void {
  activeSearchHitKey = hitKey ?? null;
  focusClickedRow(e);
  if (e.shiftKey) {
    selectPaperRange(paperId);
    return;
  }
  if (e.metaKey || e.ctrlKey) {
    togglePaperMultiSelect(paperId);
    return;
  }
  selectPaper(paperId);
  openDetailDrawer();
}

export function renderRowCheckButton(paperId: string, title: string, checked: boolean): TemplateResult {
  const { m } = useMessages();
  const label = m.selectPaperAria(title);
  return rowCheck({
    checked,
    ariaLabel: label,
    onClick: (e: MouseEvent) => {
      e.stopPropagation();
      togglePaperMultiSelect(paperId);
    },
  });
}

export function columnLabel(key: CompactColumnKey): string {
  const { m } = useMessages();
  switch (key) {
    case "status":
      return "";
    case "title":
      return m.tableColTitle();
    case "authors":
      return m.tableColAuthors();
    case "venue":
      return m.tableColVenue();
    case "year":
      return m.tableColYear();
    case "citationKey":
      return m.tableColCitationKey();
    case "addedAt":
      return m.tableColAddedAt();
    case "fileState":
      return m.tableColFileState();
    case "metadataStatus":
      return m.tableColMetadataStatus();
    case "cardTldr":
      return m.tableColCardTldr();
    case "cardType":
      return m.tableColCardType();
    case "cardMethod":
      return m.tableColCardMethod();
    case "cardBestResult":
      return m.tableColCardBestResult();
  }
}

export function columnWidthStyle(key: CompactColumnKey): string {
  switch (key) {
    case "status":
      return "width:52px;min-width:52px";
    case "title":
      return "width:42%;min-width:180px";
    case "authors":
      return "width:24%;min-width:120px";
    case "venue":
      return "width:112px;min-width:92px";
    case "year":
      return "width:68px;min-width:60px";
    case "citationKey":
      return "width:124px;min-width:104px";
    case "addedAt":
      return "width:96px;min-width:88px";
    case "fileState":
    case "metadataStatus":
      return "width:92px;min-width:84px";
    case "cardTldr":
      return "width:210px;min-width:150px";
    case "cardType":
      return "width:96px;min-width:84px";
    case "cardMethod":
      return "width:148px;min-width:116px";
    case "cardBestResult":
      return "width:164px;min-width:124px";
  }
}

export function renderComfortableRow(
  p: PaperSummaryView,
  selected: boolean,
  checked: boolean,
): TemplateResult {
  const { m } = useMessages();
  const cleanTitle = sanitizePaperText(p.title);
  const authors = formatPaperCreators(p.creators);
  const authorDisplay = authors || m.detailNoAuthors();
  const app = appStore.get();
  const sync = syncStore.get();
  const remotePdfAtt =
    app.capabilities.remoteSync && p.mainFile && p.mainFile.state === "remote" ? p.mainFile : null;
  const downloadingRemote = Boolean(remotePdfAtt && sync.downloadingAttachmentIds[remotePdfAtt.id]);
  const firstTag = p.tags?.[0];
  const venue = formatVenueBadge(p.venue, p.venueShort, p.year);

  return html`<article
    class="ui-list-item is-interactive c-row ${selected ? "is-selected" : ""} ${checked ? "is-checked" : ""}"
    role="option"
    aria-selected=${selected ? "true" : "false"}
    tabindex=${selected ? "0" : "-1"}
    data-paper-id=${p.id}
    @click=${(e: MouseEvent) => handleRowSelectClick(e, p.id)}
    @dblclick=${() => openReader(p.id, p.mainFile?.id)}
  >
    <div class="c-head">
      <span class="lib-gutter">
        ${renderRowCheckButton(p.id, cleanTitle, checked)}
        <span class="lib-unread-slot">
          ${p.readStatus === "unread"
            ? html`<span class="unread-dot" aria-label=${m.listUnreadDotAria()} title=${m.listUnreadDotAria()}></span>`
            : nothing}
        </span>
      </span>
      <span class="c-title ui-truncate ui-truncate-1" title=${cleanTitle}>${cleanTitle}</span>
      ${venue.text
        ? html`<span class="c-venue" title=${venue.tooltip}>${venue.text}</span>`
        : nothing}
    </div>
    <div class="c-meta">
      <span class="c-authors ui-truncate ui-truncate-1 grow ${authors ? "" : "muted"}" title=${authorDisplay}>
        ${authorDisplay}
      </span>
      ${p.status === "needs_review" && !inNeedsReviewBucket()
        ? badge({ label: formatPaperStatusLabel("needs_review", m), tone: "warn" })
        : nothing}
      ${p.flagged
        ? html`<span class="lib-flag-ic" aria-label=${m.toolbarFlag()} title=${m.toolbarFlag()}>${icon("flag", 12, { active: true })}</span>`
        : nothing}
      ${retractionBadge(p.retraction, m)}
      ${p.private ? badge({ label: m.privateBadge(), tone: "agent" }) : nothing}
      ${firstTag
        ? tag({
            label: firstTag.name,
            colorIndex: resolveTagDotIndex(firstTag.color, 0),
          })
        : nothing}
      ${remotePdfAtt
        ? html`<button
            type="button"
            class="lib-cloud-btn"
            data-testid="remote-attachment-download"
            ?disabled=${downloadingRemote}
            aria-label=${downloadingRemote ? m.syncRemotePdfDownloadingAria() : m.syncRemotePdfDownloadAria()}
            title=${downloadingRemote ? m.syncRemotePdfDownloadingAria() : m.syncRemotePdfDownloadAria()}
            @click=${(e: MouseEvent) => {
              e.stopPropagation();
              void downloadRemoteAttachment(remotePdfAtt.id, p.id);
            }}
          >
            ${icon("cloud", 14)}
          </button>`
        : p.hasPdf
          ? html`<span class="lib-stat" role="img" aria-label=${m.controlledAttachment()} title=${m.controlledAttachment()}>${icon("file-text", 12)}</span>`
          : nothing}
    </div>
  </article>`;
}

function resolveChunkDisplayKind(
  kind: string | undefined,
  locator: { attachmentId?: string } | null | undefined,
  section?: string,
): "note" | "abstract" | "body" {
  const k = (kind ?? "").trim().toLowerCase();
  if (k === "note") return "note";
  if (k === "abstract") return "abstract";
  if (locator?.attachmentId) return "body";
  if ((section ?? "").trim().toLowerCase() === "notes") return "note";
  return "abstract";
}

function computeFallbackQueryHighlights(rawText: string, rawQuery: string): number[][] {
  if (!rawText || !rawQuery.trim()) return [];
  const terms = rawQuery
    .trim()
    .split(/\s+/)
    .filter((tok) => {
      if (!tok || tok.startsWith("-")) return false;
      if (/^(?:AND|OR|NOT)$/i.test(tok)) return false;
      if (/^[a-z_][a-z0-9_-]*:/i.test(tok)) return false;
      return true;
    })
    .map((tok) => tok.replace(/^["'(]+|["'),.;:!?]+$/g, "").toLowerCase())
    .filter((tok) => tok.length > 0);
  if (terms.length === 0) return [];

  const runes = Array.from(rawText);
  const lowerRunes = runes.map((r) => r.toLowerCase());
  const rawIntervals: Array<[number, number]> = [];
  for (const term of terms) {
    const tRunes = Array.from(term);
    const n = tRunes.length;
    if (n === 0 || n > lowerRunes.length) continue;
    for (let i = 0; i <= lowerRunes.length - n; i++) {
      let ok = true;
      for (let j = 0; j < n; j++) {
        if (lowerRunes[i + j] !== tRunes[j]) {
          ok = false;
          break;
        }
      }
      if (ok) {
        rawIntervals.push([i, i + n]);
      }
    }
  }
  if (rawIntervals.length === 0) return [];
  rawIntervals.sort((a, b) => a[0] - b[0] || a[1] - b[1]);
  const merged: number[][] = [];
  let cur: [number, number] = [...rawIntervals[0]!];
  for (let i = 1; i < rawIntervals.length; i++) {
    const next = rawIntervals[i]!;
    if (next[0] <= cur[1]) {
      if (next[1] > cur[1]) cur[1] = next[1];
    } else {
      merged.push(cur);
      cur = [...next];
    }
  }
  merged.push(cur);
  return merged;
}

/** Names the query words a result matched after a match-any search. */
function renderMatchedTerms(terms: string[] | undefined): TemplateResult | typeof nothing {
  if (!terms || terms.length === 0) return nothing;
  const { m } = useMessages();
  const text = m.searchMatchedTerms(terms.join(", "));
  return html`<span class="c-venue" title=${text} data-matched-terms>${text}</span>`;
}

export function renderPaperHitRow(
  hit: PaperSearchHitView,
  hitKey: string,
  selected: boolean,
  checked: boolean,
): TemplateResult {
  const app = appStore.get();
  const { m } = useMessages();
  const isWeb = app.headless || !app.canExposePaths;
  const snippet = hit.snippets?.[0];
  const windowedSnippet = windowSnippetAroundHit(snippet?.text ?? "", snippet?.highlights);
  const cleanTitle = sanitizePaperText(hit.title);
  const venue = formatVenueBadge(hit.venue, undefined, hit.year);
  const authorDisplay = hit.authors.join(", ") || m.detailNoAuthors();
  const chunkKind = snippet
    ? resolveChunkDisplayKind(snippet.kind, snippet.locator, snippet.section)
    : "body";
  const fileLabel = hit.file
    ? isWeb
      ? m.controlledAttachment()
      : formatPlatformPath(hit.file.path || hit.file.attachmentId, app.platform, true)
    : "";

  return html`<article
    class="ui-list-item is-interactive s-row ${selected ? "is-selected" : ""} ${checked ? "is-checked" : ""}"
    role="option"
    aria-selected=${selected ? "true" : "false"}
    tabindex=${selected ? "0" : "-1"}
    data-paper-id=${hit.paperId}
    @click=${(e: MouseEvent) => handleRowSelectClick(e, hit.paperId, hitKey)}
    @dblclick=${() =>
      openReader(
        hit.paperId,
        snippet?.locator?.attachmentId || snippet?.file?.attachmentId || hit.file?.attachmentId,
        snippet?.locator?.page ?? undefined,
        snippet?.locator ?? null,
      )}
  >
    <div class="c-head">
      ${renderRowCheckButton(hit.paperId, cleanTitle, checked)}
      <span class="c-title ui-truncate ui-truncate-1" title=${cleanTitle}>${cleanTitle}</span>
      ${venue.text ? html`<span class="c-venue" title=${venue.tooltip}>${venue.text}</span>` : nothing}
      ${renderMatchedTerms(hit.matchedTerms)}
    </div>
    <div class="s-authors ui-truncate ui-truncate-1 ${hit.authors.length > 0 ? "" : "muted"}" title=${authorDisplay} data-authors>
      ${authorDisplay}
    </div>
    ${snippet
      ? html`<div class="s-snippet">
          ${chunkKind === "note"
            ? badge({ label: m.detailTabNotes() })
            : chunkKind === "abstract"
              ? badge({ label: m.abstractHeading() })
              : html`<span class="s-where">
                  ${snippet.section || snippet.locator?.pageLabel || m.matchedHitLabel()} · ${m.listPageLabel(String(snippet.locator?.page ?? 1))}
                </span>`}
          <span
            class="ui-truncate ui-truncate-1"
            data-paper-content
            title=${chunkKind === "note" ? stripMarkdownSyntax(snippet.text) : sanitizePaperText(snippet.text)}
          >
            ${chunkKind === "note" && (!snippet.highlights || snippet.highlights.length === 0)
              ? stripMarkdownSyntax(snippet.text)
              : buildHighlightSlices(windowedSnippet.text, windowedSnippet.highlights).map((sl) =>
                  sl.mark ? html`<mark class="hit">${sl.text}</mark>` : html`${sl.text}`,
                )}
          </span>
        </div>`
      : nothing}
    ${hit.file
      ? html`<div class="s-file">
          ${icon("file-text", 12)}
          <span class="mono ui-truncate ui-truncate-1" title=${fileLabel} data-allow-hash="true">${fileLabel}</span>
          ${hit.file.linkMode === "linked" && !isWeb ? badge({ label: m.linkedPill() }) : nothing}
          ${hit.file.sha256
            ? html`<span class="s-hash" title=${hit.file.sha256} data-allow-hash="true">sha256 ${shortHash(hit.file.sha256, 8)}</span>`
            : nothing}
          ${iconButton({
            iconName: "copy",
            size: "xs",
            ariaLabel: m.copyBtn(),
            onClick: async (e: MouseEvent) => {
              e.stopPropagation();
              const val = (isWeb ? hit.file!.sha256 : hit.file!.path || hit.file!.sha256) ?? hit.file!.attachmentId;
              await copyToClipboard(val);
              showToast(m.filerefCopied());
            },
          })}
        </div>`
      : nothing}
  </article>`;
}

export function renderPassageHitRow(
  hit: PassageHitView,
  hitKey: string,
  selected: boolean,
  checked: boolean,
): TemplateResult {
  const app = appStore.get();
  const lib = libraryStore.get();
  const { m } = useMessages();
  const isWeb = app.headless || !app.canExposePaths;
  const cleanTitle = sanitizePaperText(hit.title);
  const chunkKind = resolveChunkDisplayKind(hit.kind, hit.locator, hit.section);
  const isNoteHit = chunkKind === "note";
  const highlights = hit.highlights ?? computeFallbackQueryHighlights(hit.text, lib.query);
  const cleanSnippet = isNoteHit ? stripMarkdownSyntax(hit.text) : sanitizePaperText(hit.text);
  // One line only: start the visible text shortly before the first match so it is not clipped.
  const windowed = windowSnippetAroundHit(hit.text, highlights);
  const venueLabel =
    hit.citationKey ||
    (isNoteHit
      ? m.detailTabNotes()
      : chunkKind === "abstract"
        ? m.abstractHeading()
        : m.listPageLabel(String(hit.locator?.page ?? 1)));
  const fileLabel = hit.file
    ? isWeb
      ? m.controlledAttachment()
      : formatPlatformPath(hit.file.path || hit.file.attachmentId, app.platform, true)
    : "";

  return html`<article
    class="ui-list-item is-interactive s-row ${selected ? "is-selected" : ""} ${checked ? "is-checked" : ""}"
    role="option"
    aria-selected=${selected ? "true" : "false"}
    tabindex=${selected ? "0" : "-1"}
    data-paper-id=${hit.paperId}
    @click=${(e: MouseEvent) => handleRowSelectClick(e, hit.paperId, hitKey)}
    @dblclick=${() =>
      openReader(
        hit.paperId,
        hit.locator?.attachmentId || hit.file?.attachmentId,
        hit.locator?.page,
        hit.locator ?? null,
      )}
  >
    <div class="c-head">
      ${renderRowCheckButton(hit.paperId, cleanTitle, checked)}
      <span class="c-title ui-truncate ui-truncate-1" title=${cleanTitle}>${cleanTitle}</span>
      <span class="c-venue" title=${venueLabel}>${venueLabel}</span>
      ${renderMatchedTerms(hit.matchedTerms)}
    </div>
    <div class="s-snippet">
      ${isNoteHit
        ? badge({ label: m.detailTabNotes() })
        : chunkKind === "abstract"
          ? badge({ label: m.abstractHeading() })
          : html`<span class="s-where">
              ${hit.section || m.passageLabel()}
            </span>`}
      <span class="ui-truncate ui-truncate-1" data-paper-content title=${cleanSnippet}>
        ${highlights.length > 0 && (!isNoteHit || Boolean(hit.highlights?.length))
          ? buildHighlightSlices(windowed.text, windowed.highlights).map((sl) =>
              sl.mark ? html`<mark class="hit">${sl.text}</mark>` : html`${sl.text}`,
            )
          : cleanSnippet}
      </span>
    </div>
    ${!isNoteHit && hit.file
      ? html`<div class="s-file">
          ${icon("file-text", 12)}
          <span class="mono ui-truncate ui-truncate-1" title=${fileLabel} data-allow-hash="true">${fileLabel}</span>
          ${hit.file.sha256
            ? html`<span class="s-hash" title=${hit.file.sha256} data-allow-hash="true">sha256 ${shortHash(hit.file.sha256, 8)}</span>`
            : nothing}
        </div>`
      : nothing}
  </article>`;
}
