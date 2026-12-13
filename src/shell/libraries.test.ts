import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../api/client";
import type { LibraryItemView } from "../api/ops.gen";
import { getActiveMessages, setActiveCatalogLocale } from "../i18n/localeState";
import { handleMenuKeyDown } from "../ui/controls";
import { renderTemplateToString } from "./components.testkit";
import { appStore, isEventForShownLibrary } from "./app";
import { renderStatusBar } from "./StatusBar";
import { libraryStore, resetLibraryForSwitch } from "../features/library/state";
import {
  annotationsStore,
  flushAllPendingNoteSaves,
  resetAnnotationsForSwitch,
  scheduleNoteSave,
  setAnnotationOpsBackendForTests,
} from "../features/reader/view/annotationsState";
import { jobsStore, loadJobs } from "../features/jobs/state/jobs";
import { bumpLibraryScope } from "./libraryScope";
import {
  canSwitchLibraries,
  currentLibraryName,
  libraryNameById,
  librariesStore,
  loadLibraries,
  registerBeforeLibrarySwitch,
  registerLibraryScopeReloader,
  switchLibrary,
} from "./libraries";

const lib = (over: Partial<LibraryItemView> & Pick<LibraryItemView, "id" | "name">): LibraryItemView => ({
  current: false,
  available: true,
  paperCount: 0,
  ...over,
});

const LIBS: LibraryItemView[] = [
  lib({ id: "lib-a", name: "default", current: true, paperCount: 3, attachmentDir: "/data/a" }),
  lib({ id: "lib-b", name: "Reading list", paperCount: 1 }),
  lib({ id: "lib-c", name: "Old drive", available: false, paperCount: undefined, unavailableReason: "volume not mounted" }),
];

function desktop(): void {
  appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
}

function fakeClient(calls: string[], opts: { failSwitch?: boolean } = {}) {
  let current = "lib-a";
  return {
    library: {
      list: async () => ({
        libraries: LIBS.map((l) => ({ ...l, current: l.id === current })),
      }),
      switch: async ({ library }: { library: string }) => {
        calls.push(`switch:${library}`);
        if (opts.failSwitch) throw new Error(JSON.stringify({ code: "unavailable", message: "library is unavailable" }));
        current = library;
        return { libraryId: library };
      },
    },
  } as never;
}

describe("library switcher", () => {
  beforeEach(() => {
    setActiveCatalogLocale("en");
    appStore.reset();
    librariesStore.reset();
    libraryStore.reset();
    registerBeforeLibrarySwitch(async () => {});
    registerLibraryScopeReloader(async () => {});
  });
  afterEach(() => {
    resetOpClient();
    appStore.reset();
    librariesStore.reset();
    libraryStore.reset();
  });

  test("only the desktop host can switch libraries", () => {
    expect(canSwitchLibraries()).toBe(false);
    appStore.update((s) => ({ ...s, inMyGo: true, headless: true }));
    expect(canSwitchLibraries()).toBe(false);
    desktop();
    expect(canSwitchLibraries()).toBe(true);
  });

  test("web hosts keep the plain button that opens settings", () => {
    const html = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(html).toContain('data-testid="statusbar-library"');
    expect(html).not.toContain("aria-haspopup=menu");
    expect(html).not.toContain("library-switcher-menu");
  });

  test("the closed desktop button advertises a menu and names the current library", async () => {
    desktop();
    setOpClientForTests(fakeClient([]));
    await loadLibraries();
    const html = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(html).toContain("aria-haspopup=menu");
    expect(html).toContain("aria-expanded=false");
    expect(html).toContain("Default Library");
    expect(html).not.toContain('role="menu"');
  });

  test("the open menu lists libraries with a check, disabled unavailable ones and library settings last", async () => {
    desktop();
    setOpClientForTests(fakeClient([]));
    await loadLibraries();
    librariesStore.update((s) => ({ ...s, menuOpen: true }));
    const html = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(html).toContain('role="menu"');
    expect(html).toContain("aria-expanded=true");
    // Current library: radio item, checked.
    expect(html).toMatch(/role=menuitemradio\s+aria-checked=true[\s\S]*Default Library/);
    expect(html).toContain("Reading list");
    expect(html).toContain("1 paper");
    // Unavailable library stays reachable (aria-disabled), shows a short localized label and keeps
    // the technical cause only in its tooltip.
    expect(html).toMatch(/aria-disabled=true[\s\S]*Old drive/);
    expect(html).not.toContain("?disabled=true");
    expect(html).toContain("title=Unavailable: volume not mounted");
    expect(html).not.toMatch(/ui-menu-desc[^>]*>[^<]*volume not mounted/);
    expect(html).toContain("aria-controls=library-switcher-menu");
    // "Library settings…" is the last entry.
    const settings = html.indexOf("Library settings…");
    expect(settings).toBeGreaterThan(html.indexOf("Old drive"));
    expect(html.indexOf("Library settings…", settings + 1)).toBe(-1);
  });

  test("switching calls library.switch, adopts the new id and reloads library-scoped state", async () => {
    desktop();
    const calls: string[] = [];
    setOpClientForTests(fakeClient(calls));
    await loadLibraries();
    let reloaded = 0;
    registerLibraryScopeReloader(async () => {
      reloaded++;
      // The new id is already in place so tagged events of the new library are accepted.
      expect(appStore.get().libraryId).toBe("lib-b");
    });
    const target = librariesStore.get().items.find((l) => l.id === "lib-b")!;
    expect(await switchLibrary(target)).toBe(true);
    expect(calls).toEqual(["switch:lib-b"]);
    expect(reloaded).toBe(1);
    expect(librariesStore.get().items.find((l) => l.id === "lib-b")?.current).toBe(true);
    expect(librariesStore.get().switchingTo).toBeNull();
  });

  test("beforeLibrarySwitch flushes pending work completely before library.switch RPC is sent", async () => {
    desktop();
    const calls: string[] = [];
    setOpClientForTests(fakeClient(calls));
    await loadLibraries();

    registerBeforeLibrarySwitch(async () => {
      await new Promise((r) => setTimeout(r, 10));
      calls.push("flush-notes");
    });
    registerLibraryScopeReloader(async () => {
      calls.push("reload");
    });

    const target = librariesStore.get().items.find((l) => l.id === "lib-b")!;
    expect(await switchLibrary(target)).toBe(true);
    expect(calls).toEqual(["flush-notes", "switch:lib-b", "reload"]);
  });

  test("the current and unavailable libraries are not switchable", async () => {
    desktop();
    const calls: string[] = [];
    setOpClientForTests(fakeClient(calls));
    await loadLibraries();
    for (const id of ["lib-a", "lib-c"]) {
      expect(await switchLibrary(librariesStore.get().items.find((l) => l.id === id)!)).toBe(false);
    }
    expect(calls).toEqual([]);
  });

  test("a failed switch keeps the current library and does not reload", async () => {
    desktop();
    setOpClientForTests(fakeClient([], { failSwitch: true }));
    await loadLibraries();
    let reloaded = 0;
    registerLibraryScopeReloader(async () => {
      reloaded++;
    });
    const target = librariesStore.get().items.find((l) => l.id === "lib-b")!;
    expect(await switchLibrary(target)).toBe(false);
    expect(reloaded).toBe(0);
    expect(appStore.get().libraryId).toBe("lib-a");
    expect(librariesStore.get().switchingTo).toBeNull();
  });

  test("a failed note save blocks library switch, keeps old library active, and preserves the draft until saved", async () => {
    desktop();
    const calls: string[] = [];
    setOpClientForTests(fakeClient(calls));
    await loadLibraries();

    let failUpdate = true;
    setAnnotationOpsBackendForTests({
      async listAnnotations() { return []; },
      async createAnnotation() { throw new Error("unused"); },
      async updateAnnotation() { throw new Error("unused"); },
      async deleteAnnotation() {},
      async exportMarkdown() { return ""; },
      async getExportTemplate() { return ""; },
      async setExportTemplate(t) { return t; },
      async listNotes() { return []; },
      async createNote() { throw new Error("unused"); },
      async updateNote(id, bodyMd, rev) {
        if (failUpdate) throw new Error("revision conflict");
        return { id, paperId: "p-1", bodyMd, revision: rev + 1, createdAt: 1, updatedAt: 2 };
      },
      async deleteNote() {},
    });
    resetAnnotationsForSwitch();
    annotationsStore.update((s) => ({
      ...s,
      notesByPaper: { "p-1": [{ id: "n-1", paperId: "p-1", bodyMd: "old", revision: 1, createdAt: 1, updatedAt: 1 }] },
    }));
    scheduleNoteSave("n-1", "important unsaved note");

    let reloaded = 0;
    registerBeforeLibrarySwitch(flushAllPendingNoteSaves);
    registerLibraryScopeReloader(async () => {
      reloaded++;
      resetAnnotationsForSwitch();
    });

    try {
      const target = librariesStore.get().items.find((l) => l.id === "lib-b")!;
      expect(await switchLibrary(target)).toBe(false);
      expect(calls).toEqual([]);
      expect(reloaded).toBe(0);
      expect(appStore.get().libraryId).toBe("lib-a");
      expect(librariesStore.get().items.find((l) => l.id === "lib-a")?.current).toBe(true);
      expect(librariesStore.get().switchingTo).toBeNull();
      expect(annotationsStore.get().noteSaveStatus["n-1"]).toBe("error");
      expect(annotationsStore.get().pendingNoteDrafts["n-1"]).toBe("important unsaved note");

      // Once saving succeeds, retry switch proceeds normally.
      failUpdate = false;
      const { flushNoteSave } = await import("../features/reader/view/annotationsState");
      await flushNoteSave("n-1");
      expect(await switchLibrary(target)).toBe(true);
      expect(calls).toEqual(["switch:lib-b"]);
      expect(reloaded).toBe(1);
      expect(appStore.get().libraryId).toBe("lib-b");
    } finally {
      setAnnotationOpsBackendForTests(null);
      resetAnnotationsForSwitch();
    }
  });

  test("resetLibraryForSwitch clears library data but keeps view preferences", () => {
    libraryStore.update((s) => ({
      ...s,
      viewMode: "table",
      sort: "titleAsc",
      items: [{ id: "old" } as never],
      selectedPaperId: "old",
      total: 9,
      tags: [{ id: "t" } as never],
      query: "attention",
      selection: { kind: "bucket", bucket: "trash" },
    }));
    resetLibraryForSwitch();
    const s = libraryStore.get();
    expect(s.viewMode).toBe("table");
    expect(s.sort).toBe("titleAsc");
    expect(s.items).toEqual([]);
    expect(s.selectedPaperId).toBeNull();
    expect(s.total).toBeNull();
    expect(s.tags).toEqual([]);
    expect(s.query).toBe("");
    expect(s.selection).toEqual({ kind: "bucket", bucket: "all" });
  });
});

describe("library-tagged events", () => {
  test("events of another library are dropped, untagged ones and unknown views are not", () => {
    expect(isEventForShownLibrary("lib-a", "lib-a")).toBe(true);
    expect(isEventForShownLibrary("lib-b", "lib-a")).toBe(false);
    expect(isEventForShownLibrary(undefined, "lib-a")).toBe(true);
    expect(isEventForShownLibrary("", "lib-a")).toBe(true);
    expect(isEventForShownLibrary("lib-b", "")).toBe(true);
  });

  test("config events (including model download state) survive a library switch", () => {
    expect(isEventForShownLibrary("lib-a", "lib-b", "config")).toBe(true);
    expect(isEventForShownLibrary("lib-a", "lib-b", "job")).toBe(false);
    expect(isEventForShownLibrary("lib-a", "lib-b", "paper")).toBe(false);
  });

  test("a late job.list response from before a switch is discarded", async () => {
    let release: (v: unknown) => void = () => {};
    const gate = new Promise((r) => {
      release = r;
    });
    setOpClientForTests({
      job: { list: async () => (await gate, { items: [{ id: "old-job" }], stats: undefined }) },
    } as never);
    jobsStore.update((s) => ({ ...s, items: [], loading: false }));
    const pending = loadJobs(true);
    bumpLibraryScope();
    release(undefined);
    await pending;
    expect(jobsStore.get().items).toEqual([]);
  });
});

describe("menu keyboard navigation", () => {
  function fakeMenu(count: number, disabledIdx = -1) {
    const items = Array.from({ length: count }, (_, i) => ({
      disabled: i === disabledIdx,
      getAttribute: () => null,
      focus() {
        (globalThis as { document: { activeElement: unknown } }).document.activeElement = this;
      },
    }));
    const menu = { querySelectorAll: () => items } as never;
    return { items, menu };
  }
  const key = (k: string) => {
    const e = { key: k, isComposing: false, keyCode: 0, preventDefault() {}, stopPropagation() {} };
    return e as unknown as KeyboardEvent;
  };

  test("arrows wrap, Home/End jump, disabled items are skipped", () => {
    const g = globalThis as { document?: { activeElement: unknown } };
    const prev = g.document;
    g.document = { activeElement: null };
    try {
      const { items, menu } = fakeMenu(4, 1);
      const enabled = items.filter((i) => !i.disabled);
      expect(handleMenuKeyDown(key("ArrowDown"), menu)).toBe(true);
      expect(g.document!.activeElement).toBe(enabled[0]);
      handleMenuKeyDown(key("ArrowDown"), menu);
      expect(g.document!.activeElement).toBe(enabled[1]);
      handleMenuKeyDown(key("End"), menu);
      expect(g.document!.activeElement).toBe(enabled[2]);
      handleMenuKeyDown(key("ArrowDown"), menu);
      expect(g.document!.activeElement).toBe(enabled[0]);
      handleMenuKeyDown(key("ArrowUp"), menu);
      expect(g.document!.activeElement).toBe(enabled[2]);
      handleMenuKeyDown(key("Home"), menu);
      expect(g.document!.activeElement).toBe(enabled[0]);
      expect(handleMenuKeyDown(key("x"), menu)).toBe(false);
    } finally {
      if (prev) g.document = prev;
      else delete g.document;
    }
  });
});

describe("library display names", () => {
  test("one name per library everywhere, localized for the default binding", () => {
    const m = getActiveMessages();
    librariesStore.update((s) => ({ ...s, items: LIBS.map((l) => ({ ...l })) }));
    appStore.update((s) => ({ ...s, libraryId: "lib-a" }));
    expect(currentLibraryName(m)).toBe(m.defaultLibraryName());
    expect(libraryNameById("lib-b", m)).toBe("Reading list");
    // After a switch the current name follows the new library instead of staying "Default Library".
    librariesStore.update((s) => ({ ...s, items: s.items.map((l) => ({ ...l, current: l.id === "lib-b" })) }));
    appStore.update((s) => ({ ...s, libraryId: "lib-b" }));
    expect(currentLibraryName(m)).toBe("Reading list");
  });
});
