import { html, nothing, type TemplateResult } from "lit-html";
import {
  appStore,
  closeMobileSidebar,
  isNarrowSidebarViewport,
  navigate,
  openCmdk,
} from "./app";
import type { AppRoute } from "./router";
import { formatPaletteShortcut } from "./paletteShortcut";
import {
  compareCollections,
  compareSmartFilters,
  flattenVisibleTree,
  libraryStore,
  resolveTagColor,
  setSearchQuery,
  setSelection,
  toggleCollectionExpanded,
  toggleSmartFilterExpanded,
  type LibraryBucket,
  type SidebarSelection,
} from "../features/library/state";
import { subscriptionsStore } from "../features/subscriptions/state";
import { countBadge, keycap } from "../ui/badge";
import { iconButton, menuPopover, type MenuItem } from "../ui/controls";
import { drawer } from "../ui/drawer";
import { icon, type IconName } from "../ui/icons";
import type { ActionDef } from "../ui/keyboard";
import { navItem, navList } from "../ui/list";
import { useMessages } from "../i18n/i18n";
import {
  openFolderCreateDialog,
  openFolderMoveDialog,
  openFolderRenameDialog,
  openSmartFilterCreateDialog,
  openSmartFilterEditDialog,
  openSmartFilterMoveDialog,
  openTagCreateDialog,
  openTagEditDialog,
  requestDeleteFolderConfirm,
  requestDeleteSmartFilterConfirm,
  requestDeleteTagConfirm,
} from "../features/library";

let openSidebarMenuKey: string | null = null;
let menuDismissListenersBound = false;

export function closeSidebarMenu(): void {
  if (!openSidebarMenuKey) return;
  openSidebarMenuKey = null;
  libraryStore.update((s) => ({ ...s }));
}

function ensureMenuDismissListeners(): void {
  if (menuDismissListenersBound || typeof document === "undefined") return;
  menuDismissListenersBound = true;
  document.addEventListener("click", (e) => {
    if (!openSidebarMenuKey) return;
    const target = e.target as Element | null;
    if (target?.closest?.(".nav-more-anchor")) return;
    closeSidebarMenu();
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && openSidebarMenuKey) {
      closeSidebarMenu();
    }
  });
}

function setSidebarMenu(key: string | null): void {
  openSidebarMenuKey = openSidebarMenuKey === key ? null : key;
  libraryStore.update((s) => ({ ...s }));
}

function isBucketActive(sel: SidebarSelection, bucket: LibraryBucket): boolean {
  return sel.kind === "bucket" && sel.bucket === bucket;
}

/**
 * Clicking the Library workspace entry: from another workspace it returns to the library as left;
 * on the library itself it clears the folder/tag/filter scope and shows the whole library.
 */
export function openLibraryWorkspace(activeRoute: AppRoute): void {
  openSidebarMenuKey = null;
  if (activeRoute.name !== "library") {
    navigate({ name: "library" });
    return;
  }
  setSelection({ kind: "bucket", bucket: "all" });
}

export function renderSidebar(
  activeRoute: AppRoute,
  actions: ActionDef[] = [],
): TemplateResult | typeof nothing {
  ensureMenuDismissListeners();
  const app = appStore.get();
  const narrow = isNarrowSidebarViewport(app.viewportWidth);
  if (narrow ? !app.mobileSidebarOpen : app.sidebarCollapsed) {
    return nothing;
  }

  const lib = libraryStore.get();
  const subs = subscriptionsStore.get();
  const { m } = useMessages();
  const isWeb = app.headless || !app.canExposePaths;

  const buckets: Array<{
    key: LibraryBucket;
    label: string;
    iconName: IconName;
    count: number | null;
    unreadPill?: boolean;
    title?: string;
  }> = [
    { key: "all", label: m.navAll(), iconName: "inbox", count: lib.allTotal },
    {
      key: "unread",
      label: m.navUnread(),
      iconName: "bookmark",
      count: lib.unreadCount,
      unreadPill: lib.unreadCount !== null && lib.unreadCount > 0,
    },
    {
      key: "needs_review",
      label: m.navNeedsReview(),
      iconName: "circle-alert",
      count: lib.needsReviewCount,
    },
    {
      key: "mcp_added",
      label: m.navMcpAdded(),
      title: m.navMcpAddedTip(),
      iconName: "terminal",
      count: lib.mcpAddedCount,
    },
    { key: "trash", label: m.navTrash(), iconName: "trash-2", count: lib.trashCount },
  ];

  const visibleCollections = isWeb
    ? lib.collections.filter((c) => !c.isPrivate)
    : lib.collections;
  const folderRows = flattenVisibleTree(
    visibleCollections,
    lib.expandedCollectionIds,
    compareCollections,
  );
  const filterRows = flattenVisibleTree(
    lib.smartFilters,
    lib.expandedSmartFilterIds,
    compareSmartFilters,
  );

  const renderTreeMenu = (menuKey: string, items: MenuItem[]): TemplateResult => {
    const isOpen = openSidebarMenuKey === menuKey;
    return html`
      <div class="popover-anchor nav-more-anchor ${isOpen ? "is-open" : ""}">
        ${iconButton({
          iconName: "more-horizontal",
          size: "xs",
          ariaLabel: m.moreActionsAria(),
          ariaExpanded: isOpen,
          className: "nav-more-btn",
          onClick: (e: MouseEvent) => {
            e.stopPropagation();
            setSidebarMenu(menuKey);
          },
        })}
        ${menuPopover({
          open: isOpen,
          ariaLabel: m.moreActionsAria(),
          onClose: () => {
            openSidebarMenuKey = null;
            libraryStore.update((s) => ({ ...s }));
          },
          items,
        })}
      </div>
    `;
  };

  const selectRoute = (nextRoute: AppRoute) => {
    openSidebarMenuKey = null;
    navigate(nextRoute);
    if (narrow) closeMobileSidebar();
  };

  const hasQuery = activeRoute.name === "library" && lib.query.trim().length > 0;
  const paletteShortcutText = formatPaletteShortcut(actions, app.platform);

  const primaryNav = html`<div class="rail-primary-wrap">
    <div class="rail-search ${hasQuery ? "is-query" : ""}">
      <button
        type="button"
        class="cmd-trigger ${hasQuery ? "has-query" : ""}"
        aria-label=${m.toolbarSearchAria()}
        title=${hasQuery ? lib.query : m.cmdTriggerPlaceholder()}
        @click=${() => openCmdk()}
      >
        ${icon("search", 14)}
        <span class="q-text">${hasQuery ? lib.query : m.topbarSearchPlaceholder()}</span>
        ${!hasQuery && paletteShortcutText ? keycap({ keys: paletteShortcutText }) : nothing}
      </button>
      ${hasQuery
        ? iconButton({
            iconName: "x",
            ariaLabel: m.toolbarClearSearch(),
            size: "sm",
            onClick: () => setSearchQuery(""),
          })
        : nothing}
    </div>
    ${navList({
      ariaLabel: m.workspaceLibrary(),
      variant: "primary",
      items: [
        navItem({
          id: "ws-library",
          label: m.workspaceLibrary(),
          iconName: "library",
          active: activeRoute.name === "library",
          onClick: () => {
            openLibraryWorkspace(activeRoute);
            if (narrow) closeMobileSidebar();
          },
        }),
        navItem({
          id: "ws-subscriptions",
          label: m.workspaceSubscriptions(),
          iconName: "rss",
          active: activeRoute.name === "subscriptions",
          unreadDot: subs.unreadTotal > 0,
          unreadLabel: m.navUnread(),
          onClick: () => selectRoute({ name: "subscriptions" }),
        }),
        navItem({
          id: "ws-graph",
          label: m.workspaceGraph(),
          iconName: "git-fork",
          active: activeRoute.name === "graph",
          onClick: () =>
            selectRoute({
              name: "graph",
              paperId: lib.selectedPaperId ?? undefined,
            }),
        }),
        navItem({
          id: "ws-discover",
          label: m.workspaceDiscover(),
          iconName: "globe",
          active: activeRoute.name === "discover",
          onClick: () => selectRoute({ name: "discover" }),
        }),
      ],
    })}
  </div>`;

  const scrollBody = html`<div class="rail-scroll">
    ${navList({
      ariaLabel: m.toolbarLibraryView(),
      heading: m.toolbarLibraryView(),
      variant: "secondary",
      items: buckets.map((b) => {
        const active = activeRoute.name === "library" && isBucketActive(lib.selection, b.key);
        return navItem({
          id: `bucket-${b.key}`,
          label: b.label,
          title: b.title,
          iconName: b.iconName,
          active,
          count: b.count ?? undefined,
          countTone: b.unreadPill ? "unread" : active ? "accent" : "default",
          onClick: () => {
            openSidebarMenuKey = null;
            if (activeRoute.name !== "library") navigate({ name: "library" });
            setSelection({ kind: "bucket", bucket: b.key });
            if (narrow) closeMobileSidebar();
          },
        });
      }),
    })}

    <div class="rail-section" role="group" aria-label=${m.navFolders()}>
      <div class="ui-nav-heading">
        <span class="ui-nav-heading-text ui-truncate ui-truncate-1" title=${m.navFolders()}>
          ${m.navFolders()}
        </span>
        ${iconButton({
          iconName: "plus",
          size: "xs",
          ariaLabel: m.folderCreateTitle(),
          onClick: () => openFolderCreateDialog(),
        })}
      </div>
      ${folderRows.map((row) => {
        const col = row.item;
        const active =
          activeRoute.name === "library" &&
          lib.selection.kind === "collection" &&
          lib.selection.collectionId === col.id;
        const menuKey = `col:${col.id}`;
        return html`<div
          class="rail-tree-node ${active ? "is-active" : ""} ${openSidebarMenuKey === menuKey ? "is-menu-open" : ""}"
          style=${row.depth > 0 ? `--tree-depth:${row.depth}` : nothing}
        >
          ${row.hasChildren
            ? html`<button
                type="button"
                class="tree-caret"
                aria-label=${row.expanded ? m.navCollapseFolder() : m.navExpandFolder()}
                aria-expanded=${row.expanded ? "true" : "false"}
                title=${row.expanded ? m.navCollapseFolder() : m.navExpandFolder()}
                @click=${() => toggleCollectionExpanded(col.id)}
              >${icon(row.expanded ? "chevron-down" : "chevron-right", 12)}</button>`
            : html`<span class="tree-caret-spacer" aria-hidden="true"></span>`}
          <button
            type="button"
            class="ui-nav-item ${active ? "is-active" : ""}"
            aria-current=${active ? "page" : nothing}
            title=${col.name}
            @click=${() => {
              openSidebarMenuKey = null;
              if (activeRoute.name !== "library") navigate({ name: "library" });
              setSelection({ kind: "collection", collectionId: col.id });
              if (narrow) closeMobileSidebar();
            }}
          >
            <span class="ui-nav-ic" aria-hidden="true">${icon(col.isPrivate ? "lock" : "folder", 16, { active })}</span>
            <span class="ui-nav-label ui-truncate ui-truncate-1" title=${col.name}>${col.name}</span>
            ${countBadge({
              count: col.count,
              tone: active ? "accent" : "default",
              ariaLabel: col.count ? m.folderDirectCountLabel(col.count) : undefined,
              title: col.count ? m.folderDirectCountLabel(col.count) : undefined,
            })}
          </button>
          ${renderTreeMenu(menuKey, [
            {
              id: "sub",
              label: m.folderAddSubBtn(),
              onSelect: () => openFolderCreateDialog(col.id),
            },
            {
              id: "rename",
              label: m.folderRenameBtn(),
              onSelect: () => openFolderRenameDialog(col.id, col.revision, col.name),
            },
            {
              id: "move",
              label: m.folderMoveBtn(),
              onSelect: () => openFolderMoveDialog(col.id, col.name, col.revision, col.parentId),
            },
            {
              id: "delete",
              label: m.smartFilterDelete(),
              danger: true,
              onSelect: () => void requestDeleteFolderConfirm(col.id, col.name),
            },
          ])}
        </div>`;
      })}
    </div>

    <div class="rail-section" role="group" aria-label=${m.navTags()}>
      <div class="ui-nav-heading">
        <span class="ui-nav-heading-text ui-truncate ui-truncate-1" title=${m.navTags()}>
          ${m.navTags()}
        </span>
        ${iconButton({
          iconName: "plus",
          size: "xs",
          ariaLabel: m.tagCreateTitle(),
          onClick: () => openTagCreateDialog(),
        })}
      </div>
      ${lib.tags.map((t, idx) => {
        const active =
          activeRoute.name === "library" &&
          lib.selection.kind === "tag" &&
          lib.selection.tagName === t.name;
        const menuKey = `tag:${t.id || t.name}`;
        return html`<div class="rail-tree-node ${active ? "is-active" : ""} ${openSidebarMenuKey === menuKey ? "is-menu-open" : ""}">
          <button
            type="button"
            class="ui-nav-item ${active ? "is-active" : ""}"
            aria-current=${active ? "page" : nothing}
            title=${t.name}
            @click=${() => {
              openSidebarMenuKey = null;
              if (activeRoute.name !== "library") navigate({ name: "library" });
              setSelection({ kind: "tag", tagName: t.name });
              if (narrow) closeMobileSidebar();
            }}
          >
            <span
              class="rail-tag-dot"
              style="background:${resolveTagColor(t.color, idx)}"
              aria-hidden="true"
            ></span>
            <span class="ui-nav-label ui-truncate ui-truncate-1" title=${t.name}>${t.name}</span>
            ${countBadge({ count: t.count, tone: active ? "accent" : "default" })}
          </button>
          ${renderTreeMenu(menuKey, [
            {
              id: "edit",
              label: m.toolbarEdit(),
              onSelect: () => openTagEditDialog(t.id, t.name, t.revision, t.color),
            },
            {
              id: "delete",
              label: m.smartFilterDelete(),
              danger: true,
              onSelect: () => void requestDeleteTagConfirm(t.id, t.name),
            },
          ])}
        </div>`;
      })}
    </div>

    <div class="rail-section" role="group" aria-label=${m.navSmartFilters()}>
      <div class="ui-nav-heading">
        <span class="ui-nav-heading-text ui-truncate ui-truncate-1" title=${m.navSmartFilters()}>
          ${m.navSmartFilters()}
        </span>
        ${iconButton({
          iconName: "plus",
          size: "xs",
          ariaLabel: m.smartFilterCreateTitle(),
          onClick: () => openSmartFilterCreateDialog(),
        })}
      </div>
      ${filterRows.map((row) => {
        const sf = row.item;
        const active =
          activeRoute.name === "library" &&
          lib.selection.kind === "smartFilter" &&
          lib.selection.filterId === sf.id;
        const menuKey = `sf:${sf.id}`;
        return html`<div
          class="rail-tree-node ${active ? "is-active" : ""} ${openSidebarMenuKey === menuKey ? "is-menu-open" : ""}"
          style=${row.depth > 0 ? `--tree-depth:${row.depth}` : nothing}
        >
          ${row.hasChildren
            ? html`<button
                type="button"
                class="tree-caret"
                aria-label=${row.expanded ? m.navCollapseFolder() : m.navExpandFolder()}
                aria-expanded=${row.expanded ? "true" : "false"}
                title=${row.expanded ? m.navCollapseFolder() : m.navExpandFolder()}
                @click=${() => toggleSmartFilterExpanded(sf.id)}
              >${icon(row.expanded ? "chevron-down" : "chevron-right", 12)}</button>`
            : html`<span class="tree-caret-spacer" aria-hidden="true"></span>`}
          <button
            type="button"
            class="ui-nav-item ${active ? "is-active" : ""}"
            aria-current=${active ? "page" : nothing}
            title=${sf.name}
            @click=${() => {
              openSidebarMenuKey = null;
              if (activeRoute.name !== "library") navigate({ name: "library" });
              setSelection({ kind: "smartFilter", filterId: sf.id, name: sf.name, query: sf.query });
              if (narrow) closeMobileSidebar();
            }}
          >
            <span class="ui-nav-ic" aria-hidden="true">${icon("filter", 16, { active })}</span>
            <span class="ui-nav-label ui-truncate ui-truncate-1" title=${sf.name}>${sf.name}</span>
          </button>
          ${renderTreeMenu(menuKey, [
            {
              id: "sub",
              label: m.smartFilterCreateTitle(),
              onSelect: () => openSmartFilterCreateDialog("", sf.id),
            },
            {
              id: "edit",
              label: m.toolbarEdit(),
              onSelect: () =>
                openSmartFilterEditDialog({
                  id: sf.id,
                  expectedRevision: sf.revision,
                  name: sf.name,
                  query: sf.query,
                  parentId: sf.parentId,
                }),
            },
            {
              id: "move",
              label: m.folderMoveBtn(),
              onSelect: () =>
                openSmartFilterMoveDialog({
                  id: sf.id,
                  name: sf.name,
                  expectedRevision: sf.revision,
                  parentId: sf.parentId,
                }),
            },
            {
              id: "delete",
              label: m.smartFilterDelete(),
              danger: true,
              onSelect: () => void requestDeleteSmartFilterConfirm(sf.id, sf.name),
            },
          ])}
        </div>`;
      })}
    </div>
  </div>`;

  if (narrow) {
    return drawer({
      open: app.mobileSidebarOpen,
      side: "start",
      size: "sm",
      title: m.navAria(),
      closeLabel: m.dismissBtn(),
      className: "rail is-drawer",
      onClose: () => closeMobileSidebar(),
      content: html`${primaryNav}${scrollBody}`,
    });
  }

  return html`<nav class="rail" aria-label=${m.navAria()}>
    ${primaryNav}
    ${scrollBody}
  </nav>`;
}
