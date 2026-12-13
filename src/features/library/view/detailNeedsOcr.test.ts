import { afterEach, describe, expect, test } from "bun:test";
import type { AttachmentView, PaperGetOut } from "../../../api/ops.gen";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { ocrParseStore } from "../state/ocrParse";
import { needsOcrNotice, renderNeedsOcr } from "./detailNeedsOcr";

const att = {
  id: "a1",
  role: "main",
  linkMode: "managed",
  state: "ok",
  contentType: "application/pdf",
  sha256: "a".repeat(64),
  size: 1,
} as unknown as AttachmentView;

const withMain = (over: Partial<AttachmentView>): PaperGetOut =>
  ({ id: "p1", attachments: [{ ...att, ...over }] }) as unknown as PaperGetOut;
const text = (t: unknown) => {
  const { markup, values } = flattenTemplate(t as never);
  return markup + " " + values.filter((v) => typeof v === "string").join(" ");
};

describe("needs-OCR notice", () => {
  afterEach(() => ocrParseStore.update(() => ({ offers: {}, queued: {} })));

  test("shows for a PDF without a text layer", () => {
    expect(text(needsOcrNotice(withMain({ hasTextLayer: false })))).toContain("needs-ocr-notice");
  });

  test("stays silent for a text layer, an unknown value and non-PDF files", () => {
    for (const p of [
      withMain({ hasTextLayer: true }),
      withMain({ hasTextLayer: null }),
      withMain({ hasTextLayer: false, contentType: "text/markdown" }),
      withMain({ hasTextLayer: false, state: "missing" }),
      { id: "p1", attachments: [] } as unknown as PaperGetOut,
    ]) {
      expect(text(needsOcrNotice(p))).not.toContain("needs-ocr-notice");
    }
  });

  test("without an offer it keeps the Settings hint", () => {
    const out = text(renderNeedsOcr(att, { status: "none" }, { kind: "idle" }));
    expect(out).toContain("Open parser settings");
    expect(out).not.toContain("Parse with");
  });

  test("with a layout service available it offers Parse with <service>", () => {
    const out = text(renderNeedsOcr(att, { status: "available", service: "mineru", remote: false }, { kind: "idle" }));
    expect(out).toContain("Parse with MinerU");
    expect(out).not.toContain("is sent to");
    expect(out).not.toContain("Open parser settings");
  });

  test("a remote service says the PDF is sent there", () => {
    const out = text(renderNeedsOcr(att, { status: "available", service: "paddleocr", remote: true }, { kind: "idle" }));
    expect(out).toContain("Parse with PaddleOCR");
    expect(out).toContain("is sent to PaddleOCR");
  });

  test("a denied service points to Settings instead of offering the parse", () => {
    const out = text(renderNeedsOcr(att, { status: "denied" }, { kind: "idle" }));
    expect(out).toContain("not approved");
    expect(out).toContain("Open parser settings");
    expect(out).not.toContain("Parse with");
  });

  test("a running job disables the button and a failed one shows the reason with a retry", () => {
    const offer = { status: "available", service: "docling", remote: false } as const;
    const running = text(renderNeedsOcr(att, offer, { kind: "running", service: "docling" }));
    expect(running).toContain("Parsing with Docling");
    expect(running).toContain("disabled");
    const failed = text(renderNeedsOcr(att, offer, { kind: "failed", service: "docling", reason: "approval missing" }));
    expect(failed).toContain("needs-ocr-failed");
    expect(failed).toContain("approval missing");
    expect(failed).toContain("Parse with Docling");
  });
});
