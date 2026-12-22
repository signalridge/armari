import { afterEach, describe, expect, test } from "bun:test";
import { ACTION_TABLE } from "../api/actions.gen";
import { resetOpClient, setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import { libraryStore } from "../features/library/state";
import { closeLibraryOrgDialog, getLibraryOrgDialog } from "../features/library";
import { cancelPaperMetadataEdit, getMetadataEditDraft } from "../features/library/view/DetailPane";
import { navigate, router } from "../shell/app";
import { createActionRegistry } from "../ui/keyboard";
import { createActionHandlers, handleAppWindowKeyDown } from "./actions";

describe("overlay.escape coordination", () => {
  afterEach(() => {
    cancelPaperMetadataEdit();
    closeLibraryOrgDialog();
    libraryStore.reset();
    resetOpClient();
    navigate({ name: "library" });
  });

  test("overlay.escape does not navigate away from reader route (ReaderView owns layered Escape)", async () => {
    navigate({ name: "reader", paperId: "p-esc", attachmentId: "att-esc" });
    expect(router.current().name).toBe("reader");

    const handlers = createActionHandlers(() => {});
    await handlers["overlay.escape"]!.run();

    expect(router.current().name).toBe("reader");
  });

  test("Escape inside an editable input blurs the field instead of leaving Settings", () => {
    navigate({ name: "settings", section: "general" });
    let blurred = false;
    let actionCalled = false;
    const fakeInput = {
      tagName: "INPUT",
      isContentEditable: false,
      blur: () => {
        blurred = true;
      },
    };
    const fakeEvent = {
      key: "Escape",
      isComposing: false,
      keyCode: 27,
      defaultPrevented: false,
      target: fakeInput,
    } as unknown as KeyboardEvent;

    handleAppWindowKeyDown(
      fakeEvent,
      {
        handleKeyDown: () => {
          actionCalled = true;
          return true;
        },
      },
      () => {},
    );

    expect(blurred).toBe(true);
    expect(actionCalled).toBe(false);
    expect(router.current().name).toBe("settings");
  });

  test("library batch shortcuts extend selection, select all, flag, edit metadata, and move to trash (without hijacking Cmd+A in inputs)", async () => {
    const flaggedPatches: Array<{ id: string; flagged?: boolean }> = [];
    setOpClientForTests({
      paper: {
        get: async ({ selector }: { selector: { id: string } }) => ({
          id: selector.id,
          revision: 1,
          title: `Paper ${selector.id}`,
          type: "article",
          status: "ok",
          flagged: false,
          addedAt: 1,
          updatedAt: 1,
          creators: [],
          attachments: [],
          notes: [],
          hasFulltext: false,
        }),
        update: async (req: { selector: { id: string }; flagged?: boolean }) => {
          flaggedPatches.push({ id: req.selector.id, flagged: req.flagged });
          return { id: req.selector.id, revision: 2, flagged: req.flagged };
        },
        list: async () => ({ data: [], total: 0 }),
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 }),
        related: async () => ({ data: [] }),
        duplicates: async () => ({ items: [] }),
        delete: async () => ({ deletedIds: ["p1", "p2", "p3"], dryRun: true, planToken: "plan-1" }),
      },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      extraction: { get: async () => ({ extracted: false, paperId: "", schemaId: "paper_card" }) },
      metadata: { candidates: async () => ({ paperId: "p1", paperRevision: 1, candidates: [], sourcesAttempted: [], titleSearchSkipped: false }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);

    const p1 = {
      id: "p1",
      revision: 1,
      title: "Paper 1",
      type: "article",
      status: "ok",
      flagged: false,
      addedAt: 1,
      updatedAt: 1,
      creators: [],
      tags: [],
      collections: [],
      hasPdf: false,
    } as never;
    const p2 = { ...p1 as object, id: "p2", title: "Paper 2" } as never;
    const p3 = { ...p1 as object, id: "p3", title: "Paper 3" } as never;
    libraryStore.update((s) => ({
      ...s,
      items: [p1, p2, p3],
      selectedPaperId: "p1",
      selectedPaperIds: ["p1"],
      selectionAnchorId: "p1",
      detailPaper: { ...(p1 as object), abstract: "", attachments: [], notes: [], hasFulltext: false } as never,
    }));

    const handlers = createActionHandlers(() => {});
    const registry = createActionRegistry();
    for (const entry of ACTION_TABLE) {
      const h = handlers[entry.id];
      if (!h) continue;
      registry.register({
        id: entry.id,
        title: () => entry.titleKey,
        category: entry.category,
        when: h.when,
        run: h.run,
      });
    }
    registry.applyKeymap(ACTION_TABLE, undefined, "mac");

    // Shift+J extends selection to p1, p2.
    await handlers["library.extendNext"]!.run();
    expect(libraryStore.get().selectedPaperIds).toEqual(["p1", "p2"]);

    // Cmd+A inside an <input> must NOT invoke library.selectAll.
    let prevented = false;
    const inputHandled = registry.handleKeyDown(
      {
        key: "a",
        code: "KeyA",
        metaKey: true,
        ctrlKey: false,
        shiftKey: false,
        altKey: false,
        isComposing: false,
        keyCode: 65,
        target: { tagName: "INPUT", isContentEditable: false },
        preventDefault: () => {
          prevented = true;
        },
      } as unknown as KeyboardEvent,
      "mac",
      false,
    );
    expect(inputHandled).toBe(false);
    expect(prevented).toBe(false);

    // Cmd+A outside editable target selects all loaded rows.
    const listHandled = registry.handleKeyDown(
      {
        key: "a",
        code: "KeyA",
        metaKey: true,
        ctrlKey: false,
        shiftKey: false,
        altKey: false,
        isComposing: false,
        keyCode: 65,
        target: { tagName: "DIV", isContentEditable: false },
        preventDefault: () => {
          prevented = true;
        },
      } as unknown as KeyboardEvent,
      "mac",
      false,
    );
    expect(listHandled).toBe(true);
    expect(prevented).toBe(true);
    await new Promise((r) => setTimeout(r, 0));
    expect(libraryStore.get().selectedPaperIds).toEqual(["p1", "p2", "p3"]);

    // Toggling flag updates all selected papers.
    await handlers["library.toggleFlag"]!.run();
    expect(flaggedPatches).toEqual([
      { id: "p1", flagged: true },
      { id: "p2", flagged: true },
      { id: "p3", flagged: true },
    ]);

    // Edit metadata enters edit mode for primary selected paper.
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p1",
      detailPaper: { ...(p1 as object), abstract: "", attachments: [], notes: [], hasFulltext: false } as never,
    }));
    await handlers["library.editMetadata"]!.run();
    expect(getMetadataEditDraft("p1")?.title).toBe("Paper 1");

    // Move to trash opens soft delete confirmation dialog.
    await handlers["library.moveToTrash"]!.run();
    await new Promise((r) => setTimeout(r, 0));
    const dlg = getLibraryOrgDialog();
    expect(dlg?.kind).toBe("planConfirm");
    if (dlg?.kind === "planConfirm") {
      expect(dlg.action.type).toBe("softDeletePapers");
    }
  });
});
