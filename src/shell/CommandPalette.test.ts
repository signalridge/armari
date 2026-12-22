import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../api/client";
import { appStore } from "./app";
import { renderTemplateToString } from "./components.testkit";
import { passageBadgeLabel, renderCommandPalette, resetCmdkState } from "./CommandPalette";

describe("passageBadgeLabel", () => {
  const page = (n: number) => `p. ${n}`;
  test("labels notes by kind instead of a page", () => {
    expect(passageBadgeLabel({ kind: "note" }, "Notes", page, "Annotations", "Abstract")).toBe("Notes");
  });
  test("labels abstracts by kind instead of a fake page", () => {
    expect(passageBadgeLabel({ kind: "abstract" }, "Notes", page, "Annotations", "Abstract")).toBe("Abstract");
  });
  test("keeps section and page for PDF passages", () => {
    expect(passageBadgeLabel({ kind: "text", locator: { page: 4 } }, "Notes", page, "Annotations")).toBe("§ · p. 4");
  });
  test("labels annotation hits as annotations with their page", () => {
    expect(passageBadgeLabel({ kind: "annotation", section: "Intro", locator: { page: 2 } }, "Notes", page, "Annotations")).toBe("Annotations · p. 2");
  });
});

function handlersOf(tpl: unknown, out: Array<(e?: unknown) => void> = []): Array<(e?: unknown) => void> {
  if (!tpl || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const t of tpl) handlersOf(t, out);
    return out;
  }
  for (const v of (tpl as { values?: unknown[] }).values ?? []) {
    if (typeof v === "function") out.push(v as (e?: unknown) => void);
    else handlersOf(v, out);
  }
  return out;
}

describe("palette match any word", () => {
  afterEach(() => {
    resetOpClient();
    resetCmdkState();
    appStore.update((s) => ({ ...s, cmdkOpen: false }));
  });

  test("an empty plain search offers it; choosing it reruns with matchAny and names the matched words", async () => {
    const calls: Array<boolean | undefined> = [];
    setOpClientForTests({
      paper: {
        search: async (req: { matchAny?: boolean }) => {
          calls.push(req.matchAny);
          return req.matchAny
            ? {
                data: [
                  {
                    paperId: "p1",
                    title: "BERT",
                    authors: [],
                    score: 1,
                    matchedTerms: ["BERT"],
                    snippets: [
                      {
                        hitId: "s1",
                        kind: "body",
                        section: "Method",
                        text: "BERT pretraining uses masked tokens.",
                        highlights: [[0, 4]],
                        locator: { attachmentId: "att-1", page: 3 },
                      },
                    ],
                  },
                ],
              }
            : { data: [], matchAnyTerms: ["BERT", "photosynthesis"] };
        },
      },
    } as never);
    appStore.update((s) => ({ ...s, cmdkOpen: true }));
    const refresh = () => {};
    const byBody = (needle: string) => handlersOf(renderCommandPalette([], refresh)).find((h) => h.toString().includes(needle))!;
    const input = byBody("state.query = ");
    input({ target: { value: "BERT photosynthesis" } });
    await new Promise((r) => setTimeout(r, 160));

    let text = renderTemplateToString(renderCommandPalette([], refresh));
    expect(text).toContain("Match any word");
    expect(text).toContain("BERT · photosynthesis");

    // The offer is the first (active) item: Enter runs it.
    const onKey = byBody("isComposing");
    onKey({ key: "Enter", isComposing: false, keyCode: 13, preventDefault() {}, stopPropagation() {} });
    await new Promise((r) => setTimeout(r, 160));
    expect(calls).toEqual([undefined, true]);
    text = renderTemplateToString(renderCommandPalette([], refresh));
    expect(text).toContain("Matched: BERT");
    expect(text).toContain("Method · p. 3");
    expect(text).not.toContain("Match any word");
  });

  test("resetCmdkState cancels pending search timer and ignores in-flight search replies", async () => {
    let searchCalls = 0;
    let releaseInFlight!: () => void;
    setOpClientForTests({
      paper: {
        search: async () => {
          searchCalls += 1;
          if (searchCalls === 1) {
            await new Promise<void>((resolve) => {
              releaseInFlight = resolve;
            });
          }
          return { data: [{ paperId: "p-stale", title: "Stale Paper", authors: [], score: 1 }] };
        },
      },
    } as never);
    appStore.update((s) => ({ ...s, cmdkOpen: true }));
    const byBody = (needle: string) =>
      handlersOf(renderCommandPalette([], () => {})).find((h) => h.toString().includes(needle))!;

    // Case 1: reset before 110ms debounce fires -> search RPC never runs.
    byBody("state.query = ")({ target: { value: "debounced" } });
    resetCmdkState();
    await new Promise((r) => setTimeout(r, 160));
    expect(searchCalls).toBe(0);

    // Case 2: reset while search RPC is in flight -> stale response is dropped.
    byBody("state.query = ")({ target: { value: "inflight" } });
    await new Promise((r) => setTimeout(r, 140));
    expect(searchCalls).toBe(1);
    resetCmdkState();
    releaseInFlight();
    await new Promise((r) => setTimeout(r, 20));
    const text = renderTemplateToString(renderCommandPalette([], () => {}));
    expect(text).not.toContain("Stale Paper");
  });

  test("typing triggers synchronous refresh so immediate Enter runs the filtered action, and palette exposes combobox/listbox a11y roles", () => {
    appStore.update((s) => ({ ...s, cmdkOpen: true }));
    let refreshed = 0;
    const ran: string[] = [];
    const actions = [
      { id: "first", title: () => "Quick Paste", category: "paper" as const, run: () => { ran.push("first"); } },
      { id: "theme", title: () => "Cycle Theme", category: "navigation" as const, run: () => { ran.push("theme"); } },
    ];
    const refresh = () => { refreshed += 1; };
    const html = renderTemplateToString(renderCommandPalette(actions, refresh));
    expect(html).toMatch(/role="?combobox"?/);
    expect(html).toMatch(/role="?listbox"?/);
    expect(html).toMatch(/role="?option"?/);
    expect(html).toMatch(/aria-activedescendant="?ui-list-item-cmdk-action-first"?/);

    const inputHandler = handlersOf(renderCommandPalette(actions, refresh)).find((h) =>
      h.toString().includes("state.query = "),
    )!;
    inputHandler({ target: { value: "theme" } });
    expect(refreshed).toBeGreaterThanOrEqual(1);
  });
});
