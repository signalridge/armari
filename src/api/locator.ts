/**
 * Reader locator (spec §5.6): the snake_case, 0-based-page wire shape the PDF reader
 * consumes. `LocatorInput` / `LocatorView` in `ops.gen.ts` are the op-level shapes; this
 * is the unified in-app form (see `shell/readerTarget.ts` for the conversion).
 */

export type Rect = number[];

export interface Locator {
  attachment_id: string;
  sha256: string;
  page_index: number;
  page_label?: string;
  rects?: Rect[];
  quote?: string;
}
