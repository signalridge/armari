import { describe, expect, test } from "bun:test";
import { loadStoredSort, loadStoredViewMode } from "./store";
import { installLibraryTestReset,  } from "./library.testkit";
import {
  libraryStore,
  setSort,
  setViewMode,
  toggleColumnVisibility,
} from "./library";

installLibraryTestReset();

describe("library view state", () => {
  test("persists the list/table view mode across a relaunch", () => {
    const store = new Map<string, string>();
    const g = globalThis as { localStorage?: unknown };
    const prev = g.localStorage;
    g.localStorage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
    };
    try {
      expect(loadStoredViewMode()).toBe("list");
      setViewMode("table");
      expect(libraryStore.get().viewMode).toBe("table");
      // A relaunch re-reads the stored preference when the store is created.
      expect(loadStoredViewMode()).toBe("table");
      setViewMode("list");
      expect(loadStoredViewMode()).toBe("list");
    } finally {
      g.localStorage = prev;
    }
  });

  test("persists the sort order across a relaunch and ignores unknown stored values", () => {
    const store = new Map<string, string>();
    const g = globalThis as { localStorage?: unknown };
    const prev = g.localStorage;
    g.localStorage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
    };
    try {
      expect(loadStoredSort()).toBe("addedDesc");
      setSort("titleAsc");
      expect(libraryStore.get().sort).toBe("titleAsc");
      expect(loadStoredSort()).toBe("titleAsc");
      store.set("armari.library.sort.v1", "bogus");
      expect(loadStoredSort()).toBe("addedDesc");
    } finally {
      g.localStorage = prev;
    }
  });

  test("toggles optional table columns while keeping title pinned", () => {
    const before = libraryStore.get().columns.find((c) => c.key === "citationKey")!.visible;
    toggleColumnVisibility("citationKey");
    expect(libraryStore.get().columns.find((c) => c.key === "citationKey")!.visible).toBe(!before);

    toggleColumnVisibility("title");
    expect(libraryStore.get().columns.find((c) => c.key === "title")!.visible).toBe(true);
  });
});
