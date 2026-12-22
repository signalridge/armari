import { getOpClient } from "../../../api/client";
import { getActiveMessages } from "../../../i18n/localeState";
import { showOpError, showToast } from "../../../shell/app";
import { copyToClipboard } from "../../../ui/platform";
import { formatQuote, readStoredKeyFormat } from "../../cite/state";
import { getActiveTab, getPageLabel } from "./readerState";

/**
 * Copies text from a page of the open paper together with its citation key and page number, in the
 * key format chosen in quick paste (Pandoc unless LaTeX is selected).
 */
export async function copyQuote(text: string, pageIndex: number): Promise<boolean> {
  const tab = getActiveTab();
  if (!tab || !text.trim()) return false;
  const m = getActiveMessages();
  try {
    const paper = await getOpClient().paper.get({ selector: { id: tab.paperId } });
    const key = paper.citationKey?.trim();
    if (!key) {
      showToast(m.quickPasteNoKey(), "warn");
      return false;
    }
    const page = getPageLabel(pageIndex) ?? String(pageIndex + 1);
    const copied = await copyToClipboard(formatQuote(text, key, page, readStoredKeyFormat()));
    showToast(copied ? m.readerQuoteCopiedToast() : m.quickPasteCopyFailed(), copied ? "ok" : "danger");
    return copied;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}
