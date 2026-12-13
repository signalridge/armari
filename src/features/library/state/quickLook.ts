import { previewAttachmentHost } from "../../../api/host";
import { appStore, showOpError } from "../../../shell/app";
import { isInteractiveTarget } from "../../../ui/keyboard";
import { libraryStore } from "./store";

/**
 * Previews the selected paper's primary attachment in Quick Look (spec §12.4, macOS desktop only).
 * Returns whether a preview was requested.
 */
export async function quickLookSelectedPaper(): Promise<boolean> {
  const app = appStore.get();
  if (!app.inMyGo || app.platform !== "mac") return false;
  const lib = libraryStore.get();
  const id = lib.selectedPaperId;
  if (!id) return false;
  const paper = lib.items.find((p) => p.id === id);
  const main = paper?.mainFile ?? lib.detailPaper?.attachments?.find((a) => a.role === "main");
  if (!main || main.state === "missing" || main.state === "remote") return false;
  try {
    await previewAttachmentHost(main.id);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/** Keydown handler for the library list and table: the space bar opens Quick Look for the selection. */
export function handleQuickLookKeydown(e: KeyboardEvent): void {
  if (e.key !== " " || e.repeat || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
  if (e.defaultPrevented || isInteractiveTarget(e.target)) return;
  const app = appStore.get();
  if (!app.inMyGo || app.platform !== "mac" || !libraryStore.get().selectedPaperId) return;
  e.preventDefault();
  void quickLookSelectedPaper();
}

/** Whether focus is on the bare page (body) or inside the library list or table, where Space means "preview". */
function isQuickLookFallbackTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  if (!el) return true;
  if (el.tagName === "BODY" || el.tagName === "HTML") return true;
  return typeof el.closest === "function" && Boolean(el.closest("[data-library-scroll], .compact-tbl"));
}

/**
 * Window-level Space fallback for a click that left focus outside the list. It never fires from a
 * scrollable pane, dialog, reader or input, where Space must keep scrolling or typing.
 */
export function handleQuickLookFallbackKeydown(e: KeyboardEvent): void {
  if (!isQuickLookFallbackTarget(e.target)) return;
  handleQuickLookKeydown(e);
}
