// Reader icon facade backed by centralized Phosphor SVG definitions in src/ui/icons.ts.
import type { TemplateResult } from "lit-html";
import { renderPhosphorIcon, type IconOptions, type IconSize } from "../../../ui/icons";

export type ReaderIconName =
  | "chevron-left"
  | "chevron-right"
  | "chevron-up"
  | "chevron-down"
  | "minus"
  | "plus"
  | "maximize-2"
  | "mouse-pointer"
  | "highlighter"
  | "underline"
  | "message-square"
  | "message-square-plus"
  | "square-dashed"
  | "download"
  | "panel-left"
  | "panel-right"
  | "sun"
  | "moon"
  | "search"
  | "trash-2"
  | "x"
  | "circle-x"
  | "check"
  | "copy"
  | "book-open"
  | "triangle-alert"
  | "info"
  | "arrow-left";

export function readerIcon(
  name: ReaderIconName,
  size: IconSize = 16,
  opts: IconOptions = {},
): TemplateResult {
  return renderPhosphorIcon(name, size, opts);
}
