import type { LocatorView } from "../api/ops.gen";
import type { Locator } from "../api/locator";

/**
 * Converts either a 0-based `Locator` or a 1-based `LocatorView` into a unified
 * 0-based `Locator` for the PDF reader, preserving rects, quote, page_label,
 * and sha256 when present.
 */
export function normalizeReaderLocator(
  input?: Locator | LocatorView | null,
  fallbackAttachmentId?: string,
  fallbackPage?: number,
): Locator | undefined {
  if (input && "page_index" in input) {
    const attId = input.attachment_id || fallbackAttachmentId || "";
    const pageIdx =
      typeof input.page_index === "number" && input.page_index >= 0
        ? Math.trunc(input.page_index)
        : fallbackPage && fallbackPage >= 1
          ? Math.trunc(fallbackPage) - 1
          : 0;
    return {
      attachment_id: attId,
      sha256: input.sha256 ?? "",
      page_index: pageIdx,
      page_label: input.page_label || undefined,
      rects: input.rects && input.rects.length > 0 ? input.rects : undefined,
      quote: input.quote || undefined,
    };
  }
  if (input) {
    const attId = input.attachmentId || fallbackAttachmentId || "";
    const pageOne = input.page && input.page >= 1 ? input.page : fallbackPage;
    const pageIdx = pageOne && pageOne >= 1 ? Math.trunc(pageOne) - 1 : 0;
    return {
      attachment_id: attId,
      sha256: input.sha256 ?? "",
      page_index: pageIdx,
      page_label: input.pageLabel || undefined,
      rects: input.rects && input.rects.length > 0 ? input.rects : undefined,
      quote: input.quote || undefined,
    };
  }
  if (fallbackPage && fallbackPage >= 1) {
    return {
      attachment_id: fallbackAttachmentId || "",
      sha256: "",
      page_index: Math.trunc(fallbackPage) - 1,
    };
  }
  return undefined;
}
