import { afterEach, describe, expect, test } from "bun:test";
import type { Annotation } from "../engine/types";
import { renderAnnotationPopover, resetAnnotationDraft } from "./AnnotationPopover";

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

/** Collects the event callbacks in a template tree; the textarea input handler is among them. */
function collectInputHandlers(tpl: unknown, out: Array<(e: unknown) => void> = []): Array<(e: unknown) => void> {
  if (!tpl || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectInputHandlers(item, out);
    return out;
  }
  for (const v of (tpl as { values?: unknown[] }).values ?? []) {
    if (typeof v === "function") {
      if (v.length === 1) out.push(v as (e: unknown) => void);
    } else {
      collectInputHandlers(v, out);
    }
  }
  return out;
}

const annotation = { id: "a1", pageIndex: 0, type: "highlight", color: "key", comment: "saved", text: "x" } as unknown as Annotation;
const props = (ann: Annotation | null) => ({ annotation: ann, onClose: () => {}, onChanged: () => {} });

afterEach(() => resetAnnotationDraft());

describe("annotation edit dialog draft", () => {
  test("an abandoned edit does not carry over to the next open", () => {
    const first = renderAnnotationPopover(props(annotation));
    for (const h of collectInputHandlers(first)) h({ target: { value: "abandoned draft" } });
    expect(renderToString(renderAnnotationPopover(props(annotation)))).toContain("abandoned draft");

    // The parent clears the annotation when the dialog closes (Cancel, Escape, X, save, delete).
    renderAnnotationPopover(props(null));
    const reopened = renderToString(renderAnnotationPopover(props(annotation)));
    expect(reopened).toContain("saved");
    expect(reopened).not.toContain("abandoned draft");
  });
});
