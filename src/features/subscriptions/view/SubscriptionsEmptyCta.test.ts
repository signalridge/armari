import { afterEach, describe, expect, test } from "bun:test";
import { subscriptionsStore } from "../state/subscriptions";
import { discoverStore } from "../../discover/state/discover";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderSubscriptionsView } from "./SubscriptionsView";

function renderToString(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(renderToString).join("");
  const t = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(t.strings)) return "";
  let out = "";
  for (let i = 0; i < t.strings.length; i++) {
    out += t.strings[i] ?? "";
    if (t.values && i < t.values.length) out += renderToString(t.values[i]);
  }
  return out;
}

function collectHandlers(tpl: unknown, out: Array<() => void> = []): Array<() => void> {
  if (!tpl || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectHandlers(item, out);
    return out;
  }
  for (const v of (tpl as { values?: unknown[] }).values ?? []) {
    if (typeof v === "function") out.push(v as () => void);
    else collectHandlers(v, out);
  }
  return out;
}

const initialSubs = subscriptionsStore.get();
const initialDisc = discoverStore.get();

afterEach(() => {
  subscriptionsStore.set(initialSubs);
  discoverStore.set(initialDisc);
  setActiveCatalogLocale("en");
});

describe("Subscriptions empty-state call to action", () => {
  test("renders the CTA and it opens the create form (and then hides itself)", () => {
    subscriptionsStore.update((s) => ({ ...s, subscriptions: [], feedEntries: [] }));
    // Non-empty sources avoid the lazy network load when the form opens.
    discoverStore.update((s) => ({
      ...s,
      sources: [{ name: "arxiv", enabled: true }] as unknown as typeof s.sources,
    }));

    const first = renderSubscriptionsView(() => {});
    const text = renderToString(first);
    expect(text).toContain("Subscribe to a query or feed");
    expect(text).not.toContain("subs-form-name");

    // The CTA and the top-bar button share one toggle closure: the only handler that appears twice.
    const handlers = collectHandlers(first);
    const toggle = handlers.find((h, i) => handlers.indexOf(h) !== i);
    expect(toggle).toBeDefined();
    toggle!();

    const second = renderToString(renderSubscriptionsView(() => {}));
    expect(second).toContain("subs-form-name");
    expect(second).not.toContain("Subscribe to a query or feed");

    // Close again so module state does not leak into other tests.
    toggle!();
  });

  test("the create form never offers alphaXiv as a subscription source", () => {
    subscriptionsStore.update((s) => ({ ...s, subscriptions: [], feedEntries: [] }));
    discoverStore.update((s) => ({
      ...s,
      sources: [
        { name: "arxiv", enabled: true },
        { name: "alphaxiv", enabled: true, auth: "connected" },
      ] as unknown as typeof s.sources,
    }));
    const handlers = collectHandlers(renderSubscriptionsView(() => {}));
    const toggle = handlers.find((h, i) => handlers.indexOf(h) !== i);
    toggle!();
    const text = renderToString(renderSubscriptionsView(() => {}));
    expect(text).toContain("arXiv");
    expect(text).not.toContain("alphaXiv");
    toggle!();
  });
});
