/**
 * Moves keyboard focus onto the clicked library row, like Finder and Mail do, so Space (Quick Look),
 * the arrow keys and Enter act on the list right after a click. The row is the roving-tabindex stop
 * (the selected row has tabindex 0), so a later Tab leaves the list from where the selection is.
 * A click on a text field or a control inside the row keeps its own focus.
 */
export function focusClickedRow(e: Pick<MouseEvent, "target" | "currentTarget">): void {
  const row = e.currentTarget as HTMLElement | null;
  const target = e.target as HTMLElement | null;
  if (!row || typeof row.focus !== "function") return;
  if (target && typeof target.closest === "function" && target.closest("input, textarea, select, button, a, [contenteditable]")) {
    return;
  }
  row.focus({ preventScroll: true });
}
