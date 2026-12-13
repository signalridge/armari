import { beforeEach, describe, expect, test } from "bun:test";
import { getActiveMessages } from "../../../i18n/localeState";
import { annotationsStore, resetAnnotationsStateForTests } from "./annotationsState";
import { flattenTemplate, flushMicrotasks } from "./dom.testkit";
import { renderNotesEditor } from "./NotesEditor";
import { readerStore, resetReaderStateForTests } from "./readerState";

type Handler = (ev?: unknown) => unknown;

function render() {
  const { markup, values } = flattenTemplate(renderNotesEditor({ onChanged: () => {} }));
  const fns = values.filter((v): v is Handler => typeof v === "function");
  return {
    markup,
    values,
    // First handler is the New button; the textarea's @input and @blur are the last two.
    clickNew: fns[0]!,
    input: fns[fns.length - 2]!,
  };
}

describe("reader New Note", () => {
  beforeEach(async () => {
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    // Rendering with no active paper clears the editor's module-level state between tests.
    readerStore.update((s) => ({ ...s, notesPanelOpen: true }));
    render();
    readerStore.update((s) => ({
      ...s,
      tabs: [{ id: "t1", paperId: "p1" } as never],
      activeTabId: "t1",
      notesPanelOpen: true,
    }));
    annotationsStore.update((s) => ({
      ...s,
      notesByPaper: { p1: [{ id: "n1", paperId: "p1", bodyMd: "first note body", updatedAt: 1 } as never] },
    }));
  });

  test("New starts a blank note and typing does not touch the existing one", async () => {
    let r = render();
    expect(r.values).toContain("first note body");

    r.clickNew();
    await flushMicrotasks();
    r = render();
    expect(r.values).not.toContain("first note body");

    r.input({ target: { value: "typed" } });
    expect(annotationsStore.get().pendingNewNoteDrafts["p1"]).toBe("typed");
    expect(annotationsStore.get().noteSaveStatus["n1"]).toBeUndefined();
    r = render();
    expect(r.values).not.toContain("first note body");
  });

  test("the saved label follows the note's save status", () => {
    const saved = getActiveMessages().readerNotesSaved();
    expect(render().markup).toContain(saved);
    annotationsStore.update((s) => ({ ...s, noteSaveStatus: { n1: "dirty" } }));
    expect(render().markup).not.toContain(saved);
  });
});
