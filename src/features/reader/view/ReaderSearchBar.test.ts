import { afterEach, describe, expect, test } from "bun:test";
import { FakeKeyboardEvent, flattenTemplate } from "./dom.testkit";
import { clearSearch, readerStore, resetReaderStateForTests, setOpenPDFForTests, openDocument, runSearch } from "./readerState";
import { renderReaderSearchBar } from "./ReaderSearchBar";
import { createMockViewer } from "./readerState.testkit";

describe("ReaderSearchBar debounce cancellation", () => {
  afterEach(async () => {
    await resetReaderStateForTests();
  });

  test("clearSearch cancels pending debounced search so searchQuery is not re-applied", async () => {
    const searchedQueries: string[] = [];
    setOpenPDFForTests(async () =>
      createMockViewer({
        onSearchStart: (q) => {
          searchedQueries.push(q);
        },
      }),
    );

    await openDocument({
      paperId: "p-search",
      attachmentId: "att-search",
      title: "Search Doc",
      url: "/api/v1/attachments/att-search/pdf",
    });
    readerStore.update((s) => ({ ...s, searchOpen: true }));

    const tpl = renderReaderSearchBar({ focusSeq: 0 });
    const onInput = flattenTemplate(tpl).values.find(
      (v): v is (ev: Event) => void => typeof v === "function" && v.toString().includes("triggerDebouncedSearch"),
    );
    expect(onInput).toBeTruthy();

    // User types query, then presses Esc / clearSearch before the 180ms debounce fires.
    onInput!({ target: { value: "transformer" } } as unknown as Event);
    expect(readerStore.get().searchQuery).toBe("transformer");

    clearSearch(true);
    expect(readerStore.get().searchOpen).toBe(false);
    expect(readerStore.get().searchQuery).toBe("");

    await new Promise((r) => setTimeout(r, 240));
    expect(searchedQueries).toEqual([]);
    expect(readerStore.get().searchQuery).toBe("");
  });

  test("search failure does not throw an unhandled rejection and renders an inline error", async () => {
    setOpenPDFForTests(async () => ({
      ...createMockViewer(),
      async searchDocument() {
        throw new Error("worker crashed");
      },
    }));

    await openDocument({
      paperId: "p-search-err",
      attachmentId: "att-search-err",
      title: "Search Err Doc",
      url: "/api/v1/attachments/att-search-err/pdf",
    });
    readerStore.update((s) => ({ ...s, searchOpen: true }));

    await expect(runSearch("needle")).resolves.toBeUndefined();
    expect(readerStore.get().searchError).toContain("worker crashed");

    const flat = flattenTemplate(renderReaderSearchBar({ focusSeq: 0 }));
    expect(flat.markup).toContain("is-error");
    expect(flat.markup).toContain("worker crashed");
  });

  test("search input ignores Enter and Escape while IME is composing", async () => {
    const searchedQueries: string[] = [];
    setOpenPDFForTests(async () =>
      createMockViewer({
        onSearchStart: (q) => {
          searchedQueries.push(q);
        },
      }),
    );

    await openDocument({
      paperId: "p-ime",
      attachmentId: "att-ime",
      title: "IME Doc",
      url: "/api/v1/attachments/att-ime/pdf",
    });
    readerStore.update((s) => ({ ...s, searchOpen: true }));

    const tpl = renderReaderSearchBar({ focusSeq: 0 });
    const onKeyDown = flattenTemplate(tpl).values.find(
      (v): v is (ev: KeyboardEvent) => void => typeof v === "function" && v.toString().includes("cancelSearchDebounce"),
    );
    expect(onKeyDown).toBeTruthy();

    const enterComp = new FakeKeyboardEvent("keydown", { key: "Enter" }) as unknown as KeyboardEvent & {
      isComposing: boolean;
      target: EventTarget & { value: string };
    };
    enterComp.isComposing = true;
    enterComp.target = { value: "中文" } as unknown as EventTarget & { value: string };
    onKeyDown!(enterComp);
    expect(searchedQueries).toEqual([]);

    const escComp = new FakeKeyboardEvent("keydown", { key: "Escape" }) as unknown as KeyboardEvent & {
      keyCode: number;
    };
    escComp.keyCode = 229;
    onKeyDown!(escComp);
    expect(readerStore.get().searchOpen).toBe(true);
  });
});
