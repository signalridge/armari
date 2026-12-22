import { html, nothing, type TemplateResult } from "lit-html";
import "./inspector.css";
import "./detail.css";
import {
  appStore,
  closeDetailDrawer,
  isCompactDetailViewport,
  navigate,
  openReader,
  showToast,
} from "../../../shell/app";
import type { PaperGetOut } from "../../../api/ops.gen";
import { openExportDialog } from "../../cite/state";
import {
  buildAgentContextMarkdown,
  copyBibtexForPaper,
  libraryStore,
  loadPaperDetail,
  setDetailTab,
  type DetailTab,
} from "../state/library";
import { button, emptyState, iconButton } from "../../../ui/controls";
import { drawer } from "../../../ui/drawer";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { card } from "../../../ui/section";
import { tabs } from "../../../ui/tabs";
import { toolbar, type ToolbarActionItem } from "../../../ui/toolbar";
import { truncate } from "../../../ui/truncate";
import { formatCreatorName } from "../../../ui/creators";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard } from "../../../ui/platform";
import { renderCardTab } from "../../card";
import {
  cancelPaperMetadataEdit,
  getMetadataEditDraft,
  startPaperMetadataEdit,
} from "./DetailMetadataForm";
import { renderNotesTab } from "./detailNotes";
import { renderOverviewTab } from "./detailOverview";
import { renderAnnotationsTab, renderRefsTab } from "./detailRefs";
import { refreshDetailView, sideCache, syncSideTabsCache } from "./detailShared";


export {
  cancelPaperMetadataEdit,
  getMetadataEditDraft,
  startPaperMetadataEdit,
};

let expandedAuthorsPaperId: string | null = null;

/** The matched passage of the running search, if this paper has one. */
function matchedSnippetOf(paperId: string) {
  const lib = libraryStore.get();
  return lib.query.trim() ? lib.searchHits.find((h) => h.paperId === paperId)?.snippets?.[0] : undefined;
}

/** Actions of the detail pane, shared by the docked header and the compact drawer header. */
function detailActions(paper: PaperGetOut): { topActions: ToolbarActionItem[]; read: TemplateResult } {
  const app = appStore.get();
  const lib = libraryStore.get();
  const { m } = useMessages();
  const mainAtt = paper.attachments?.find((a) => a.role === "main");
  const matchedSnippet = matchedSnippetOf(paper.id);
  const matchedLocator = matchedSnippet?.locator ?? null;
  const jumpAttId = matchedLocator?.attachmentId || mainAtt?.id;
  const jumpPage = matchedLocator?.page;

  const topActions: ToolbarActionItem[] = [
    {
      id: "agent-copy",
      label: m.copyForAgent(),
      iconName: "copy",
      variant: "ghost",
      disabled: paper.private,
      priority: 6,
      onSelect: async () => {
        const text = buildAgentContextMarkdown({
          paper,
          extraction: lib.detailExtraction,
          canExposePaths: app.canExposePaths,
          passageSnippet: matchedSnippet
            ? {
                section: matchedSnippet.section,
                page: matchedSnippet.locator?.page,
                text: matchedSnippet.text,
              }
            : null,
        });
        if (!text) {
          showToast(m.privateAgentBlocked(), "warn");
          return;
        }
        const copied = await copyToClipboard(text);
        showToast(copied ? m.filerefCopied() : m.quickPasteCopyFailed(), copied ? "ok" : "danger");
      },
    },
    {
      id: "cite-export",
      label: m.detailCiteExportBtn(),
      iconName: "download",
      variant: "ghost",
      priority: 5,
      onSelect: () => openExportDialog({ tab: "formatted", paperId: paper.id, scopeKind: "selected" }),
    },
    {
      id: "copy-bibtex",
      label: m.copyBibtex(),
      iconName: "quote",
      variant: "ghost",
      disabled: lib.detailBibtex === null,
      priority: 4,
      onSelect: () => void copyBibtexForPaper(paper, copyToClipboard, m.filerefCopied()),
    },
    {
      id: "open-graph",
      label: m.workspaceGraph(),
      iconName: "git-fork",
      variant: "ghost",
      priority: 3,
      onSelect: () => {
        closeDetailDrawer();
        navigate({ name: "graph", paperId: paper.id });
      },
    },
  ];

  const read = button({
    label: jumpPage ? m.openReaderJump(jumpPage) : m.detailRead(),
    variant: "primary",
    size: "sm",
    iconName: "book-open",
    disabled: !mainAtt,
    onClick: () => openReader(paper.id, jumpAttId, jumpPage, matchedLocator),
  });

  return { topActions, read };
}

/** Header of the docked detail column; it sits in the window title bar, above the pane it belongs to. */
export function renderDetailBar(): TemplateResult | typeof nothing {
  const paper = libraryStore.get().detailPaper;
  if (!paper) return nothing;
  const { m } = useMessages();
  const { topActions, read } = detailActions(paper);
  return toolbar({
    ariaLabel: m.detailAria(),
    overflowLabel: m.toolbarMoreActions(),
    className: "insp-bar",
    leading: read,
    items: topActions,
  });
}

export function renderDetailPane(): TemplateResult | typeof nothing {
  const app = appStore.get();
  const compact = isCompactDetailViewport(app.viewportWidth);
  if (compact && !app.detailDrawerOpen) return nothing;

  const lib = libraryStore.get();
  const { m } = useMessages();
  const paper = lib.detailPaper;

  if (!paper) {
    const emptyInner =
      lib.detailError && lib.selectedPaperId
        ? html`<div class="insp-body">
            <div class="daemon-strip">
              ${icon("server-off", 14)}
              <span class="grow ui-truncate ui-truncate-1" title=${lib.detailError}>${lib.detailError}</span>
              ${button({
                label: m.retryBtn(),
                size: "sm",
                variant: "secondary",
                onClick: () => void loadPaperDetail(lib.selectedPaperId!),
              })}
            </div>
          </div>`
        : emptyState({
            iconName: "file-text",
            title: lib.detailLoading ? m.backendLoading() : m.detailEmpty(),
            description: "",
            compact: true,
          });

    if (compact) {
      return drawer({
        open: app.detailDrawerOpen,
        side: "end",
        size: "md",
        title: m.detailAria(),
        closeLabel: m.dismissBtn(),
        className: "inspector is-drawer",
        onClose: () => closeDetailDrawer(),
        content: emptyInner,
      });
    }
    return html`<aside class="inspector" aria-label=${m.detailAria()}>
      ${emptyInner}
    </aside>`;
  }

  syncSideTabsCache(paper);
  const creators = (paper.creators ?? []).map(formatCreatorName).filter(Boolean);
  const authorsExpanded = expandedAuthorsPaperId === paper.id;
  const shownCreators = authorsExpanded ? creators : creators.slice(0, 5);
  const hiddenAuthorCount = Math.max(0, creators.length - 5);

  const tabItems: Array<{ id: DetailTab; label: string; count?: number }> = [
    { id: "info", label: m.detailTabInfo() },
    {
      id: "annotations",
      label: m.detailTabAnnotations(),
      count: sideCache.annotationsLoaded ? sideCache.annotations.length : undefined,
    },
    { id: "notes", label: m.detailTabNotes(), count: paper.notes?.length ?? 0 },
    { id: "card", label: m.detailTabCard() },
    {
      id: "refs",
      label: m.detailTabRefs(),
      count:
        lib.detailRelated.length +
        (sideCache.referencesLoaded ? sideCache.references.length : 0),
    },
  ];

  const paneContent = html`
    <div class="insp-head">
      <h1 class="insp-title">${sanitizePaperText(paper.title)}</h1>
      <p class="insp-authors">
        ${creators.length === 0
          ? html`<span class="muted">${m.detailNoAuthors()}</span>`
          : html`
              ${shownCreators.join(", ")}
              ${hiddenAuthorCount > 0
                ? button({
                    label: authorsExpanded
                      ? m.authorsShowLess()
                      : m.authorsShowMore(hiddenAuthorCount),
                    size: "xs",
                    variant: "ghost",
                    onClick: () => {
                      expandedAuthorsPaperId = authorsExpanded ? null : paper.id;
                      refreshDetailView();
                    },
                  })
                : nothing}
            `}
      </p>
    </div>

    ${tabs({
      items: tabItems,
      activeId: lib.detailTab,
      ariaLabel: m.detailTabsAria(),
      className: "insp-tabs",
      onChange: (next) => setDetailTab(next),
    })}

    <div class="insp-body">
      ${lib.detailTab === "info"
        ? renderOverviewTab(paper)
        : lib.detailTab === "notes"
          ? renderNotesTab(paper)
          : lib.detailTab === "card"
            ? renderCardTab(paper)
            : lib.detailTab === "refs"
              ? renderRefsTab(paper)
              : renderAnnotationsTab(paper)}
    </div>
  `;

  const citeKeyLabel = paper.citationKey || m.detailAria();

  if (compact) {
    const { topActions, read } = detailActions(paper);
    return drawer({
      open: app.detailDrawerOpen,
      side: "end",
      size: "md",
      title: citeKeyLabel,
      ariaLabel: m.detailAria(),
      closeLabel: m.dismissBtn(),
      className: "inspector is-drawer",
      headerActions: html`
        ${topActions.map((act) =>
          iconButton({
            iconName: act.iconName!,
            size: "sm",
            ariaLabel: act.label,
            title: act.label,
            disabled: act.disabled,
            onClick: () => act.onSelect(),
          }),
        )}
        ${read}
      `,
      onClose: () => closeDetailDrawer(),
      content: paneContent,
    });
  }

  return html`<aside class="inspector" aria-label=${m.detailAria()}>${paneContent}</aside>`;
}
