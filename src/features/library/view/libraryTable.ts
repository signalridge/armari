import { html, nothing, type TemplateResult } from "lit-html";
import { handleQuickLookKeydown } from "../state/quickLook";
import type { PaperSummaryView } from "../../../api/ops.gen";
import { appStore, openReader } from "../../../shell/app";
import { downloadRemoteAttachment, syncStore } from "../../settings/state";
import { extractionStore } from "../../card/state";
import {
  formatPaperCreators,
  getLibraryScrollTop,
  libraryStore,
  loadLibrary,
  TABLE_ROW_HEIGHT,
  toggleSortByColumn,
  type CompactColumnDef,
} from "../state/library";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { computeVirtualWindow, shouldLoadMore } from "../../../ui/virtualList";
import { formatDate } from "../../../ui/format";
import { formatFileStateLabel, formatPaperStatusLabel, useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";
import { retractionBadge } from "./retractionNotice";
import { isPickingPapers } from "./libraryLists";
import { columnLabel, columnWidthStyle, handleRowSelectClick, renderRowCheckButton } from "./libraryRows";

/** Table cell that shows a muted en dash (announced as "not set") instead of a blank gap. */
function renderTableValueCell(
  value: string,
  title: string,
  cls: string,
  notSetLabel: string,
): TemplateResult {
  return value
    ? html`<td class=${cls} title=${title}>${value}</td>`
    : html`<td class="${cls} tbl-empty" aria-label=${notSetLabel}><span aria-hidden="true">–</span></td>`;
}

function renderTableCell(
  p: PaperSummaryView,
  col: CompactColumnDef,
  checked: boolean,
): TemplateResult {
  const { m, locale } = useMessages();
  const cleanTitle = sanitizePaperText(p.title);
  switch (col.key) {
    case "status":
      return html`<td class="td-status" title=${p.readStatus === "unread" ? m.listUnreadDotAria() : cleanTitle}>
        <span class="lib-gutter">
          ${renderRowCheckButton(p.id, cleanTitle, checked)}
          ${p.readStatus === "unread"
            ? html`<span class="unread-dot" aria-label=${m.listUnreadDotAria()}></span>`
            : html`<span class="read-ring" aria-hidden="true"></span>`}
        </span>
      </td>`;
    case "title":
      return html`<td class="t-col" title=${cleanTitle}>${retractionBadge(p.retraction, m)}${cleanTitle}</td>`;
    case "authors": {
      const authors = formatPaperCreators(p.creators);
      return renderTableValueCell(authors, authors, "sec-ink", m.detailNoAuthors());
    }
    case "venue": {
      const venue = formatVenueBadge(p.venue, p.venueShort, undefined);
      const label = venue.text || m.settingsValueNotSet();
      return renderTableValueCell(venue.text, venue.tooltip || label, "muted", m.settingsValueNotSet());
    }
    case "year": {
      const y = p.year ? String(p.year) : "";
      return renderTableValueCell(y, y, "mono muted", m.settingsValueNotSet());
    }
    case "citationKey": {
      const ck = p.citationKey || "";
      return renderTableValueCell(ck, ck, "mono muted", m.settingsValueNotSet());
    }
    case "addedAt": {
      const dt = formatDate(p.addedAt, locale);
      return html`<td class="mono muted" title=${dt}>${dt}</td>`;
    }
    case "fileState": {
      const app = appStore.get();
      const sync = syncStore.get();
      const isRemoteSyncAtt = Boolean(
        app.capabilities.remoteSync && p.mainFile && p.mainFile.state === "remote",
      );
      const downloading = Boolean(p.mainFile && sync.downloadingAttachmentIds[p.mainFile.id]);
      return html`<td title=${p.mainFile ? formatFileStateLabel(p.mainFile.state, m) : ""}>
        ${p.mainFile
          ? isRemoteSyncAtt
            ? html`<button
                type="button"
                class="lib-cloud-btn"
                data-testid="remote-attachment-download"
                ?disabled=${downloading}
                aria-label=${downloading ? m.syncRemotePdfDownloadingAria() : m.syncRemotePdfDownloadAria()}
                title=${downloading ? m.syncRemotePdfDownloadingAria() : m.syncRemotePdfDownloadAria()}
                @click=${(e: MouseEvent) => {
                  e.stopPropagation();
                  void downloadRemoteAttachment(p.mainFile!.id, p.id);
                }}
              >
                ${icon("cloud", 12)}
                <span>${formatFileStateLabel(p.mainFile.state, m)}</span>
              </button>`
            : badge({
                label: formatFileStateLabel(p.mainFile.state, m),
                tone:
                  p.mainFile.state === "ok"
                    ? "ok"
                    : p.mainFile.state === "missing" || p.mainFile.state === "error"
                      ? "danger"
                      : "warn",
              })
          : nothing}
      </td>`;
    }
    case "metadataStatus":
      return html`<td title=${formatPaperStatusLabel(p.status, m)}>
        ${badge({
          label: formatPaperStatusLabel(p.status, m),
          tone:
            p.status === "ok"
              ? "ok"
              : p.status === "error" || p.status === "failed"
                ? "danger"
                : "warn",
        })}
      </td>`;
    case "cardTldr": {
      const sum = extractionStore.get().summariesByPaperId[p.id];
      const txt = sum?.extracted && sum.tldr ? sanitizePaperText(sum.tldr) : "";
      return html`<td class="sec-ink" title=${txt}>${txt}</td>`;
    }
    case "cardType": {
      const sum = extractionStore.get().summariesByPaperId[p.id];
      const pt = sum?.extracted && sum.paperType ? sanitizePaperText(sum.paperType) : "";
      return html`<td title=${pt}>${pt ? badge({ label: pt }) : nothing}</td>`;
    }
    case "cardMethod": {
      const sum = extractionStore.get().summariesByPaperId[p.id];
      const txt = sum?.extracted && sum.method ? sanitizePaperText(sum.method) : "";
      return html`<td class="sec-ink" title=${txt}>${txt}</td>`;
    }
    case "cardBestResult": {
      const sum = extractionStore.get().summariesByPaperId[p.id];
      const txt = sum?.extracted && sum.bestResult ? sanitizePaperText(sum.bestResult) : "";
      return html`<td class="mono muted" title=${txt}>${txt}</td>`;
    }
  }
}

let lastTableWindow = { start: -1, end: -1 };

export function renderCompactTable(onRefresh?: () => void): TemplateResult {
  const lib = libraryStore.get();
  const { m } = useMessages();
  const visibleCols = lib.columns.filter((c) => c.visible);
  const items = lib.items;

  const viewportH = typeof window !== "undefined" ? Math.max(400, window.innerHeight - 160) : 640;
  const win = computeVirtualWindow({
    totalCount: items.length,
    itemHeight: TABLE_ROW_HEIGHT,
    scrollTop: getLibraryScrollTop(),
    viewportHeight: viewportH,
    overscan: 12,
  });
  lastTableWindow = { start: win.startIndex, end: win.endIndex };
  const topPad = win.offsetTop;
  const bottomPad = Math.max(0, win.totalHeight - win.endIndex * TABLE_ROW_HEIGHT);
  const slice = items.slice(win.startIndex, win.endIndex);
  const selectedSet = new Set(lib.selectedPaperIds);

  return html`<div
    class="table-wrap"
    data-multi=${isPickingPapers() ? "true" : "false"}
    data-library-scroll
    tabindex="0"
    @scroll=${(e: Event) => {
      const el = e.currentTarget as HTMLElement;
      const nextWin = computeVirtualWindow({
        totalCount: items.length,
        itemHeight: TABLE_ROW_HEIGHT,
        scrollTop: el.scrollTop,
        viewportHeight: el.clientHeight || viewportH,
        overscan: 12,
      });
      if (shouldLoadMore(nextWin.endIndex, items.length, lib.hasMore)) {
        void loadLibrary(false);
      }
      if (nextWin.startIndex !== lastTableWindow.start || nextWin.endIndex !== lastTableWindow.end) {
        onRefresh?.();
      }
    }}
  >
    <table class="compact-tbl" role="grid" aria-label=${m.listAria()} @keydown=${handleQuickLookKeydown}>
      <thead>
        <tr role="row">
          ${visibleCols.map((col) => {
            const isAsc = col.sortAsc === lib.sort;
            const isDesc = col.sortDesc === lib.sort;
            const sorted = isAsc || isDesc;
            const ariaSort = col.sortable
              ? isAsc
                ? "ascending"
                : isDesc
                  ? "descending"
                  : "none"
              : nothing;
            const lbl = columnLabel(col.key);
            return html`<th
              style=${columnWidthStyle(col.key)}
              class=${sorted ? "sorted" : ""}
              aria-sort=${ariaSort}
              title=${lbl}
            >
              ${col.sortable
                ? html`<button
                    type="button"
                    class="th-sort"
                    title=${lbl}
                    @click=${() => toggleSortByColumn(col)}
                  >
                    <span class="ui-truncate ui-truncate-1">${lbl}</span>
                    ${sorted ? icon(isAsc ? "arrow-up" : "arrow-down", 12) : nothing}
                  </button>`
                : html`<span class="ui-truncate ui-truncate-1">${lbl}</span>`}
            </th>`;
          })}
        </tr>
      </thead>
      <tbody>
        ${topPad > 0 ? html`<tr><td colspan=${visibleCols.length} style="height:${topPad}px;padding:0;border:0"></td></tr>` : nothing}
        ${slice.map((p) => {
          const checked = selectedSet.has(p.id);
          const selected = lib.selectedPaperId === p.id || checked;
          return html`<tr
            role="row"
            aria-selected=${selected ? "true" : "false"}
            tabindex=${lib.selectedPaperId === p.id ? "0" : "-1"}
            class=${selected ? "selected" : ""}
            data-paper-id=${p.id}
            @click=${(e: MouseEvent) => handleRowSelectClick(e, p.id)}
            @dblclick=${() => openReader(p.id, p.mainFile?.id)}
          >${visibleCols.map((col) => renderTableCell(p, col, checked))}</tr>`;
        })}
        ${bottomPad > 0 ? html`<tr><td colspan=${visibleCols.length} style="height:${bottomPad}px;padding:0;border:0"></td></tr>` : nothing}
      </tbody>
    </table>
  </div>`;
}
