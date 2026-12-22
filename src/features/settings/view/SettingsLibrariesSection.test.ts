import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { LibraryItemView } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import {
  deleteLibrary,
  librariesStore,
  registerBeforeLibrarySwitch,
  registerLibraryScopeReloader,
  renameLibrary,
} from "../../../shell/libraries";
import { renderTemplateToString } from "../../../shell/components.testkit";
import { renderLibrariesSection, resetLibraryManageDrafts } from "./SettingsLibrariesSection";

const LIB_A: LibraryItemView = {
  id: "lib-a",
  name: "default",
  attachmentDir: "/data/default/library",
  current: true,
  available: true,
  paperCount: 12,
};

const LIB_B: LibraryItemView = {
  id: "lib-b",
  name: "top-conferences",
  attachmentDir: "/data/top-conferences",
  current: false,
  available: true,
  paperCount: 500,
};

describe("SettingsLibrariesSection and library management", () => {
  afterEach(() => {
    resetOpClient();
    registerLibraryScopeReloader(async () => {});
    registerBeforeLibrarySwitch(async () => true);
    resetLibraryManageDrafts();
    appStore.reset();
    librariesStore.reset();
  });

  test("disables delete button when only one library exists and enables when multiple exist", () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, canExposePaths: true, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }] }));
    const oneHtml = renderTemplateToString(renderLibrariesSection() as never);
    expect(oneHtml).toContain("Default Library");
    expect(oneHtml).toContain("At least one library must remain on this device.");

    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    const twoHtml = renderTemplateToString(renderLibrariesSection() as never);
    expect(twoHtml).toContain("top-conferences");
    expect(twoHtml).not.toContain("At least one library must remain on this device.");
  });

  test("renameLibrary calls library.rename and updates librariesStore", async () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    const calls: unknown[] = [];
    setOpClientForTests({
      library: {
        list: async () => ({
          libraries: [{ ...LIB_A }, { ...LIB_B, name: "conferences" }],
        }),
        rename: async (input: unknown) => {
          calls.push(input);
          return { libraryId: "lib-b", previousName: "top-conferences", name: "conferences" };
        },
      },
    } as never);

    expect(await renameLibrary(LIB_B, "  conferences  ")).toBe(true);
    expect(calls).toEqual([{ library: "lib-b", name: "conferences" }]);
    expect(librariesStore.get().items.find((l) => l.id === "lib-b")?.name).toBe("conferences");
  });

  test("deleteLibrary on active library flushes beforeSwitch, adopts activeLibraryId and reloads scope", async () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    const events: string[] = [];
    registerBeforeLibrarySwitch(async () => {
      events.push("flush");
      return true;
    });
    registerLibraryScopeReloader(async () => {
      events.push(`reload:${appStore.get().libraryId}`);
    });
    setOpClientForTests({
      library: {
        list: async () => ({ libraries: [{ ...LIB_B, current: true }] }),
        delete: async (input: { library: string; purgeFiles?: boolean }) => {
          events.push(`delete:${input.library}:${String(input.purgeFiles)}`);
          return {
            deleted: true,
            libraryId: "lib-a",
            name: "default",
            activeLibraryId: "lib-b",
            purgedFiles: Boolean(input.purgeFiles),
          };
        },
      },
    } as never);

    expect(await deleteLibrary(LIB_A, true)).toBe(true);
    expect(events).toEqual(["flush", "delete:lib-a:true", "reload:lib-b"]);
    expect(appStore.get().libraryId).toBe("lib-b");
    expect(librariesStore.get().items.map((l) => l.id)).toEqual(["lib-b"]);
  });

  test("rename library dialog puts initial focus on the name input rather than the close button", () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    const firstHtml = renderTemplateToString(renderLibrariesSection() as never);
    expect(firstHtml).not.toContain("Rename Library");
    // Open the rename dialog by clicking the rename button handler in the template.
    const findRenameHandler = (node: unknown): (() => void) | null => {
      if (!node || typeof node !== "object") return null;
      if (Array.isArray(node)) {
        for (const n of node) {
          const f = findRenameHandler(n);
          if (f) return f;
        }
        return null;
      }
      const vals = (node as { values?: unknown[] }).values;
      if (Array.isArray(vals)) {
        for (const v of vals) {
          if (typeof v === "function" && v.toString().includes("renameTargetId = lib.id")) {
            return v as () => void;
          }
          const f = findRenameHandler(v);
          if (f) return f;
        }
      }
      return null;
    };
    const openRename = findRenameHandler(renderLibrariesSection());
    expect(openRename).not.toBeNull();
    openRename!();
    const dlgHtml = renderTemplateToString(renderLibrariesSection() as never);
    expect(dlgHtml).toContain("?data-dialog-focus=true");
  });

  test("deleteLibrary aborts when beforeLibrarySwitch vetoes deleting active library", async () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    let called = false;
    registerBeforeLibrarySwitch(async () => false);
    setOpClientForTests({
      library: {
        delete: async () => {
          called = true;
          return { deleted: true, libraryId: "lib-a", name: "default", purgedFiles: false };
        },
      },
    } as never);

    expect(await deleteLibrary(LIB_A, false)).toBe(false);
    expect(called).toBe(false);
  });

  test("deleteLibrary reconciles frontend active library when backend switched before throwing", async () => {
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    librariesStore.update((s) => ({ ...s, loaded: true, items: [{ ...LIB_A }, { ...LIB_B }] }));
    let reloadedFor = "";
    registerLibraryScopeReloader(async () => {
      reloadedFor = appStore.get().libraryId;
    });
    setOpClientForTests({
      library: {
        list: async () => ({ libraries: [{ ...LIB_B, current: true }] }),
        delete: async () => {
          throw new Error("purge failed after unbind");
        },
      },
    } as never);

    expect(await deleteLibrary(LIB_A, true)).toBe(false);
    expect(appStore.get().libraryId).toBe("lib-b");
    expect(reloadedFor).toBe("lib-b");
  });
});
