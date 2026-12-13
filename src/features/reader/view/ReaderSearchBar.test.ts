import { afterEach, describe, expect, test } from "bun:test";
import { flattenTemplate } from "./dom.testkit";
import { clearSearch, readerStore, resetReaderStateForTests, setOpenPDFForTests, openDocument } from "./readerState";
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
});
