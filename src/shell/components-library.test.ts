import { describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import { setViewportWidth } from "./app";
import { libraryStore } from "../features/library/state/library";
import {
  cancelPaperMetadataEdit,
  getMetadataEditDraft,
  renderDetailPane,
  startPaperMetadataEdit,
} from "../features/library/view/DetailPane";
import {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  openBatchFoldersDialog,
  openBatchStatusDialog,
  openBatchTagsDialog,
  openFolderCreateDialog,
  openFolderMoveDialog,
  openSmartFilterCreateDialog,
  openSmartFilterMoveDialog,
  openTagCreateDialog,
  renderLibraryOrgDialog,
  requestDeleteFolderConfirm,
  requestEmptyTrashConfirm,
  requestDeleteAnnotationConfirm,
  requestDeleteReaderNoteConfirm,
  requestDeleteNoteConfirm,
  requestSoftDeletePapersConfirm,
} from "../features/library/view/LibraryOrgDialogs";
import { renderLibraryTopbar, renderLibraryView } from "../features/library/view/LibraryView";
import { openLibraryWorkspace, renderSidebar } from "./Sidebar";
import { installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

describe("Library UI CRUD, nested trees, batch actions, and metadata editor", () => {
  test("Sidebar renders MCP Added bucket, create headers, sibling tree carets outside button, and collapsible nested trees", () => {
    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "bucket", bucket: "mcp_added" },
      mcpAddedCount: 3,
      collections: [
        { id: "c-root", name: "Systems", position: 0, revision: 1, count: 4 },
        { id: "c-child", parentId: "c-root", name: "Databases", position: 0, revision: 1, count: 2 },
      ],
      smartFilters: [
        { id: "sf-root", name: "LLMs", query: "tag:llm", position: 0, revision: 1 },
        { id: "sf-child", parentId: "sf-root", name: "2025+", query: "year>=2025", position: 0, revision: 1 },
      ],
      expandedCollectionIds: [],
      expandedSmartFilterIds: ["sf-root"],
    }));

    const collapsedColHtml = renderTemplateToString(renderSidebar({ name: "library" }));
    expect(collapsedColHtml).toContain("Added via MCP");
    expect(collapsedColHtml).toContain("Systems");
    expect(collapsedColHtml).not.toContain("Databases");
    expect(collapsedColHtml).toContain("LLMs");
    expect(collapsedColHtml).toContain("2025+");
    // Sibling button semantics: <button class="tree-caret"> precedes <button class="nav-row">, never nested inside it.
    expect(collapsedColHtml).not.toMatch(/<button[^>]*class="nav-row[\s\S]*?role="?button"?[\s\S]*?<\/button>/);
    libraryStore.update((s) => ({ ...s, expandedCollectionIds: ["c-root"], selection: { kind: "collection", collectionId: "c-child" } }));
    const expandedColHtml = renderTemplateToString(renderSidebar({ name: "library" }));
    expect(expandedColHtml).toContain("Databases");
    expect(expandedColHtml).toContain("--tree-depth:1");
    expect(expandedColHtml).toContain("aria-current=page");
  });

  test("clicking Library while inside a folder shows the whole library", () => {
    setOpClientForTests({
      paper: { list: async () => ({ data: [], total: 0 }), counts: async () => ({}) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ filters: [] }) },
    } as never);
    libraryStore.update((s) => ({ ...s, selection: { kind: "collection", collectionId: "c-root" } }));
    openLibraryWorkspace({ name: "library" });
    expect(libraryStore.get().selection).toEqual({ kind: "bucket", bucket: "all" });
  });

  test("folder counts say what they count: the header includes subfolders, the badge only direct members", () => {
    libraryStore.update((s) => ({
      ...s,
      query: "",
      total: 4,
      selection: { kind: "collection", collectionId: "c-root" },
      collections: [
        { id: "c-root", name: "Systems", position: 0, revision: 1, count: 2 },
        { id: "c-child", parentId: "c-root", name: "Databases", position: 0, revision: 1, count: 2 },
      ],
      expandedCollectionIds: ["c-root"],
    }));
    const header = renderTemplateToString(renderLibraryTopbar());
    expect(header).toContain("4 papers incl. subfolders");
    const sidebar = renderTemplateToString(renderSidebar({ name: "library" }));
    expect(sidebar).toContain("2 papers directly in this folder");

    libraryStore.update((s) => ({ ...s, selection: { kind: "collection", collectionId: "c-child" }, total: 2 }));
    expect(renderTemplateToString(renderLibraryTopbar())).not.toContain("incl. subfolders");
  });

  test("LibraryView renders batch bar in normal & Trash views, search multi-select checkboxes, Save as Filter, and hides Passage toggle in Trash", () => {
    const samplePaper = {
      id: "p1",
      seq: 1,
      revision: 1,
      status: "ok",
      type: "article",
      title: "Tabular Pretraining",
      year: 2024,
      venue: "ICLR",
      venueShort: "ICLR",
      citationKey: "bahri2024tabular",
      rating: 4,
      flagged: true,
      private: false,
      readStatus: "reading",
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [{ family: "Bahri", given: "Dara", role: "author" }],
      tags: [{ id: "t1", name: "tabular", color: "var(--tag-1)" }],
      collections: ["c-root"],
      hasPdf: true,
    };

    // 1. Active library multi-select batch bar (browse view & search results both render .row-check)
    libraryStore.update((s) => ({
      ...s,
      items: [{ ...samplePaper }, { ...samplePaper, id: "p2", title: "Paper Two" }],
      selectedPaperId: "p1",
      selectedPaperIds: ["p1", "p2"],
      multiSelectMode: true,
      query: "",
      searchHits: [],
    }));
    const browseBatchHtml = renderTemplateToString(renderLibraryView(() => {}));
    expect(browseBatchHtml).toContain("batch-bar");
    expect(browseBatchHtml).toContain("2 selected");
    expect(browseBatchHtml).toContain("row-check");

    libraryStore.update((s) => ({
      ...s,
      query: "tag:tabular",
      searchHits: [{ paperId: "p1", title: "Tabular Pretraining", authors: ["Dara Bahri"], score: 0.9 }],
    }));
    const searchBatchHtml = renderTemplateToString(renderLibraryView(() => {}));
    expect(searchBatchHtml).toContain("batch-bar");
    expect(searchBatchHtml).toContain("Save as Filter");
    expect(searchBatchHtml).toContain("row-check");

    // 2. Smart filter subbar shows inherited effective query & edit trigger
    libraryStore.update((s) => ({
      ...s,
      query: "",
      searchHits: [],
      multiSelectMode: false,
      selectedPaperIds: [],
      smartFilters: [
        { id: "sf-1", name: "Parent", query: "tag:ml", position: 0, revision: 1 },
        { id: "sf-2", parentId: "sf-1", name: "Recent", query: "year>=2024", position: 0, revision: 1 },
      ],
      selection: { kind: "smartFilter", filterId: "sf-2", name: "Recent", query: "year>=2024" },
    }));
    const sfHtml = renderTemplateToString(renderLibraryView(() => {}));
    expect(sfHtml).toContain("Inherited: tag:ml");
    expect(sfHtml).toContain("year>=2024");

    // 3a. Trash browse view renders Empty Trash & Restore/Purge batch buttons
    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "bucket", bucket: "trash" },
      query: "",
      searchHits: [],
      selectedPaperIds: ["p1", "p2"],
      multiSelectMode: true,
    }));
    const trashBrowseHtml = renderTemplateToString(renderLibraryView(() => {}));
    expect(trashBrowseHtml).toContain("Empty Trash");
    expect(trashBrowseHtml).toContain("Restore");
    expect(trashBrowseHtml).toContain("Delete Permanently");

    // 3b. Trash search view hides Passage grouping toggle and supports multi-select checkboxes
    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "bucket", bucket: "trash" },
      query: "old",
      searchHits: [{ paperId: "p1", title: "Trashed Paper", authors: ["Dara Bahri"], score: 1 }],
      selectedPaperIds: ["p1", "p2"],
      multiSelectMode: true,
    }));
    const trashSearchHtml = renderTemplateToString(renderLibraryView(() => {}));
    expect(trashSearchHtml).not.toContain("By Passage");
    expect(trashSearchHtml).toContain("row-check");
    expect(trashSearchHtml).toContain("Restore");
    expect(trashSearchHtml).toContain("Delete Permanently");
  });

  test("DetailPane preserves baseline revision & ORCIDs, validates invalid year inline, avoids duplicate Regenerate Key, and restricts Trash to trash actions", async () => {
    setViewportWidth(1280);
    const updatedPayloads: Array<Record<string, unknown>> = [];
    setOpClientForTests({
      paper: {
        update: async (req: Record<string, unknown>) => {
          updatedPayloads.push(req);
          return { ...libraryStore.get().detailPaper!, revision: 99 };
        },
        list: async () => ({ data: [], total: 0 }),
        get: async () => libraryStore.get().detailPaper!,
        counts: async () => ({ all: 1, recent: 1, flagged: 0, unread: 1, needsReview: 0, mcpAdded: 0, trash: 0 }),
        duplicates: async () => ({ items: [] }),
        related: async () => ({ data: [] }),
      },
      extraction: { get: async () => ({ extracted: false, paperId: "p-detail", schemaId: "paper_card" }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);

    const rev1Paper = {
      id: "p-detail",
      seq: 1,
      revision: 1,
      status: "draft",
      type: "article",
      title: "Draft Title",
      abstract: "",
      venue: "",
      venueShort: "",
      citationKey: undefined,
      rating: 4,
      flagged: true,
      private: true,
      readStatus: "reading",
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [{ id: "c1", family: "Smith", given: "Alex", role: "author", orcid: "0000-0002-1825-0097" }],
      tags: [{ id: "t1", name: "llm", color: "var(--tag-1)" }],
      collections: ["c-child"],
      fieldSources: { title: "user", citation_key: "user" },
      attachments: [],
      notes: [],
      hasFulltext: false,
    };

    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p-detail",
      detailTab: "info",
      collections: [
        { id: "c-root", name: "Research", position: 0, revision: 1, count: 1 },
        { id: "c-child", parentId: "c-root", name: "Agents", position: 0, revision: 1, count: 1 },
      ],
      tags: [
        { id: "t1", name: "llm", color: "var(--tag-1)", revision: 1, count: 1 },
        { id: "t2", name: "eval", color: "var(--tag-2)", revision: 1, count: 2 },
      ],
      detailPaper: { ...rev1Paper, creators: [...rev1Paper.creators], tags: [...rev1Paper.tags], collections: [...rev1Paper.collections], fieldSources: { ...rev1Paper.fieldSources }, attachments: [], notes: [] },
    }));

    const infoHtml = renderTemplateToString(renderDetailPane());
    expect(infoHtml).toContain("org-controls-strip");
    expect(infoHtml).toContain("rating-stars");
    expect(infoHtml).toContain("Research / Agents");
    expect(infoHtml).toContain("Edit Metadata");

    // 1. Enter editor at rev 1, validate invalid year inline, preserve ORCID, and prevent concurrent clobbering
    startPaperMetadataEdit(libraryStore.get().detailPaper!);
    const draft = getMetadataEditDraft()!;
    expect(draft.revision).toBe(1);
    expect(draft.creators[0]?.orcid).toBe("0000-0002-1825-0097");

    // Only one Regenerate Key button while editing (duplicate in .insp-quiet-actions hidden)
    const editHtml = renderTemplateToString(renderDetailPane());
    expect(editHtml).toContain("meta-editor");
    expect(editHtml).toContain("Locked by user edit");
    expect(editHtml.match(/Regenerate Key/g)?.length).toBe(1);

    // Concurrent external revision 2 update while editing -> shows reload banner & blocks save
    libraryStore.update((s) => ({
      ...s,
      detailPaper: s.detailPaper
        ? { ...s.detailPaper, revision: 2, status: "ok", venue: "NeurIPS", doi: "10.1000/abc", citationKey: "smith2025" }
        : null,
    }));
    const staleHtml = renderTemplateToString(renderDetailPane());
    expect(staleHtml).toContain("This paper was modified externally since you started editing.");
    expect(staleHtml).toContain("Reload Latest");

    // Start fresh at rev 2 and verify invalid year triggers inline validation error without calling paper.update
    startPaperMetadataEdit(libraryStore.get().detailPaper!);
    getMetadataEditDraft()!.year = "not-a-year";
    const findSaveBtn = (tpl: unknown): (() => Promise<void>) | undefined => {
      if (!tpl || typeof tpl !== "object") return undefined;
      if (Array.isArray(tpl)) {
        for (const item of tpl) {
          const found = findSaveBtn(item);
          if (found) return found;
        }
        return undefined;
      }
      const m = tpl as { strings?: readonly string[]; values?: unknown[] };
      if (Array.isArray(m.strings) && Array.isArray(m.values)) {
        if (renderTemplateToString(tpl).includes("Save Changes") && m.strings.join("").includes("@click=")) {
          const idx = m.strings.findIndex((s) => s.includes("@click="));
          if (idx >= 0 && typeof m.values[idx] === "function") return m.values[idx] as () => Promise<void>;
        }
        for (const v of m.values) {
          const found = findSaveBtn(v);
          if (found) return found;
        }
      }
      return undefined;
    };

    const invalidSaveFn = findSaveBtn(renderDetailPane())!;
    await invalidSaveFn();
    expect(updatedPayloads).toHaveLength(0);
    expect(getMetadataEditDraft()?.error).toContain("1–4 digit");

    // Fix year, add 2nd author, save: must send expectedRevision=2, minimal patch, and keep ORCID on 1st author
    getMetadataEditDraft()!.year = "2025";
    getMetadataEditDraft()!.creators.push({ role: "author", given: "Ada", family: "Lovelace", literal: "" });
    const validSaveFn = findSaveBtn(renderDetailPane())!;
    await validSaveFn();
    expect(updatedPayloads).toHaveLength(1);
    expect(updatedPayloads[0]?.expectedRevision).toBe(2);
    expect(updatedPayloads[0]?.year).toBe(2025);
    expect(updatedPayloads[0]?.venue).toBeUndefined();
    expect((updatedPayloads[0]?.creators as Array<{ orcid?: string }>)[0]?.orcid).toBe("0000-0002-1825-0097");

    cancelPaperMetadataEdit();
    expect(getMetadataEditDraft()).toBeNull();

    // 2. Trash detail pane hides all active org/edit/candidate/merge controls and keeps only trash actions
    libraryStore.update((s) => ({
      ...s,
      detailPaper: s.detailPaper ? { ...s.detailPaper, deletedAt: 1700000100000, status: "needs_review" } : null,
    }));
    const trashDetailHtml = renderTemplateToString(renderDetailPane());
    expect(trashDetailHtml).toContain("warn-box");
    expect(trashDetailHtml).toContain("Moved to Trash");
    expect(trashDetailHtml).toContain("Delete Permanently");
    expect(trashDetailHtml).toContain("Restore");
    expect(trashDetailHtml).not.toContain("org-controls-strip");
    expect(trashDetailHtml).not.toContain("Edit Metadata");
    expect(trashDetailHtml).not.toContain("Regenerate Key");
    expect(trashDetailHtml).not.toContain("Lookup Candidates");
    expect(trashDetailHtml).not.toContain("Merge");
    expect(trashDetailHtml).not.toContain("detail-add-tag");
  });

  test("LibraryOrgDialogs sets data-dialog-focus, handles Escape on dialog-panel, renders SmartFilterMoveOut counts, and keeps failed purge plans on partial error", async () => {
    setOpClientForTests({
      paper: {
        list: async () => ({ data: [], total: 12 }),
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 }),
        delete: async () => ({ deletedIds: ["p1", "p2"], dryRun: true, planToken: "tok-del-1" }),
        purge: async () => ({ purgedPaperIds: ["p1", "p2"], attachmentPaths: [], dryRun: true, planToken: "tok-empty-1" }),
      },
      collection: {
        list: async () => ({ collections: [] }),
        delete: async () => ({ deleted: true, dryRun: true, planToken: "tok-col-1" }),
      },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: {
        list: async () => ({ items: [] }),
        move: async () => ({
          smartFilter: { id: "sf-root", name: "ML", query: "tag:ml", revision: 2 },
          dryRun: true,
          planToken: "tok-move-1",
          beforeCount: 15,
          afterCount: 8,
        }),
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      collections: [
        { id: "c-root", name: "Root", position: 0, revision: 1, count: 4 },
        { id: "c-sub", parentId: "c-root", name: "Sub", position: 0, revision: 1, count: 1 },
        { id: "c-other", name: "Other", position: 1, revision: 1, count: 2 },
      ],
      tags: [{ id: "t1", name: "ml", color: "var(--tag-1)", revision: 1, count: 3 }],
      smartFilters: [
        { id: "sf-root", name: "ML", query: "tag:ml", position: 0, revision: 1 },
        { id: "sf-child", parentId: "sf-root", name: "Sub", query: "year>=2024", position: 0, revision: 1 },
        { id: "sf-other", name: "Other", query: "is:unread", position: 1, revision: 1 },
      ],
    }));

    openFolderCreateDialog();
    const folderCreateTpl = renderLibraryOrgDialog() as TemplateResult;
    const folderCreateHtml = renderTemplateToString(folderCreateTpl);
    expect(folderCreateHtml).toContain("New Folder");
    expect(folderCreateHtml).toContain("data-dialog-focus");

    // Escape handler sits on <section class="dialog-panel"> itself inside dialogScrim
    const panelKeyIdx = folderCreateTpl.strings.findIndex((s) => s.includes("@keydown="));
    expect(panelKeyIdx).toBeGreaterThanOrEqual(0);
    (folderCreateTpl.values[panelKeyIdx] as (e: KeyboardEvent) => void)({
      key: "Escape",
      preventDefault() {},
      stopPropagation() {},
    } as unknown as KeyboardEvent);
    expect(getLibraryOrgDialog()).toBeNull();

    openFolderMoveDialog("c-root", "Root", 1);
    const moveColHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(moveColHtml).toContain("Move Folder");
    expect(moveColHtml).toContain("Other");
    expect(moveColHtml).not.toContain(">Sub<");

    openTagCreateDialog();
    const tagHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(tagHtml).toContain("New Tag");
    expect(tagHtml).toContain("Tag color 1");
    expect(tagHtml).toContain("data-dialog-focus");

    openSmartFilterCreateDialog("tag:ml");
    const sfCreateHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(sfCreateHtml).toContain("New Smart Filter");
    expect(sfCreateHtml).toContain("data-dialog-focus");

    openSmartFilterMoveDialog({ id: "sf-root", name: "ML", expectedRevision: 1 });
    await new Promise((r) => setTimeout(r, 10));
    const moveSfHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(moveSfHtml).toContain("Move Smart Filter");
    expect(moveSfHtml).toContain("Matches: 15 before → 8 after move");

    openBatchTagsDialog(["p1", "p2"]);
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Tags… (2 selected)");

    openBatchFoldersDialog(["p1", "p2"]);
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Folders… (2 selected)");

    openBatchStatusDialog(["p1", "p2"]);
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Status & Flags… (2 selected)");

    await requestDeleteFolderConfirm("c-root", "Root");
    expect(getLibraryOrgDialog()?.kind).toBe("planConfirm");
    const delFolderHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(delFolderHtml).toContain("Delete Folder");
    expect(delFolderHtml).toContain("data-dialog-focus");

    await requestSoftDeletePapersConfirm(["p1", "p2"]);
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Move 2 papers to Trash?");

    requestDeleteNoteConfirm("n1", "p1");
    expect(getLibraryOrgDialog()?.kind).toBe("planConfirm");
    const delNoteHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(delNoteHtml).toContain("Delete Note");
    expect(delNoteHtml).toContain("This cannot be undone");

    let annotationDeleted = false;
    requestDeleteAnnotationConfirm(async () => {
      annotationDeleted = true;
      return true;
    });
    expect(getLibraryOrgDialog()?.kind).toBe("planConfirm");
    const delAnnHtml = renderTemplateToString(renderLibraryOrgDialog());
    expect(delAnnHtml).toContain("Delete Annotation");
    expect(delAnnHtml).toContain("This cannot be undone");
    expect(annotationDeleted).toBe(false);

    let readerNoteDeleted = false;
    requestDeleteReaderNoteConfirm(async () => {
      readerNoteDeleted = true;
      return true;
    });
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Delete Note");
    expect(readerNoteDeleted).toBe(false);

    await requestEmptyTrashConfirm();
    expect(renderTemplateToString(renderLibraryOrgDialog())).toContain("Empty Trash");
    closeLibraryOrgDialog();
    expect(getLibraryOrgDialog()).toBeNull();
  });

  test("sidebar-batch.css uses logical properties for newly added RTL-safe library editing rules", async () => {
    const css = await Bun.file(new URL("../styles/sidebar-batch.css", import.meta.url)).text();
    const startIdx = css.indexOf(".nav-row-wrap");
    expect(startIdx).toBeGreaterThan(0);
    const addedCss = css.slice(startIdx);
    expect(addedCss).toContain("margin-inline-end");
    expect(addedCss).not.toMatch(/\b(margin-left|margin-right|padding-left|padding-right)\b/);
  });

  test("unsaved metadata edits are preserved per paper across selection changes", () => {
    const p1 = {
      id: "p-meta-1",
      revision: 1,
      title: "Paper 1",
      type: "article",
      status: "ok",
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [],
      attachments: [],
      notes: [],
      hasFulltext: false,
    } as never;
    const p2 = {
      id: "p-meta-2",
      revision: 1,
      title: "Paper 2",
      type: "article",
      status: "ok",
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [],
      attachments: [],
      notes: [],
      hasFulltext: false,
    } as never;

    libraryStore.update((s) => ({ ...s, selectedPaperId: "p-meta-1", detailPaper: p1 }));
    startPaperMetadataEdit(p1);
    getMetadataEditDraft("p-meta-1")!.title = "Unsaved Title 1";

    // Switch to paper 2 and render DetailPane.
    libraryStore.update((s) => ({ ...s, selectedPaperId: "p-meta-2", detailPaper: p2 }));
    renderTemplateToString(renderDetailPane());

    // Switch back to paper 1: unsaved draft must still be there.
    libraryStore.update((s) => ({ ...s, selectedPaperId: "p-meta-1", detailPaper: p1 }));
    const backHtml = renderTemplateToString(renderDetailPane());
    expect(getMetadataEditDraft("p-meta-1")?.title).toBe("Unsaved Title 1");
    expect(backHtml).toContain("Unsaved Title 1");
  });

  test("batch bar labels loaded subset count when paginated list has more total rows", () => {
    const p1 = {
      id: "p1",
      title: "Paper 1",
      status: "ok",
      type: "article",
      year: 2024,
      addedAt: 1,
      updatedAt: 1,
      creators: [],
      tags: [],
      collections: [],
      hasPdf: false,
    } as never;
    const p2 = { ...p1 as object, id: "p2", title: "Paper 2" } as never;
    libraryStore.update((s) => ({
      ...s,
      items: [p1, p2],
      total: 120,
      multiSelectMode: true,
      selectedPaperIds: ["p1", "p2"],
    }));
    const html = renderTemplateToString(renderLibraryView());
    expect(html).toContain("Select loaded (2 of 120)");
    expect(html).toContain("2 selected (of 120)");
  });
});

