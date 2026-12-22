import { getOpClient } from "../../../api/client";
import { openAttachmentExternalHost } from "../../../api/host";
import type { AttachmentDetailView, AttachmentView } from "../../../api/ops.gen";
import { formatFileStateLabel } from "../../../i18n/i18n";
import { getActiveMessages } from "../../../i18n/localeState";
import { showOpError, showToast } from "../../../shell/app";
import { loadLibrary, reloadDetailIfSelected } from "./loading";

/** Last path segment of a platform path (either separator), used to show the resulting file name. */
export function pathBaseName(p: string | undefined): string {
  if (!p) return "";
  return p.replace(/\\/g, "/").split("/").pop() ?? "";
}

async function refreshAfterWrite(paperId: string): Promise<void> {
  await reloadDetailIfSelected(paperId);
  void loadLibrary(true);
}

/** Opens the attachment with the system default application (desktop only; the host call is a no-op elsewhere). */
export async function openAttachmentWithDefaultApp(att: Pick<AttachmentView, "id">): Promise<boolean> {
  try {
    await openAttachmentExternalHost(att.id);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/**
 * Renames a managed attachment file by the library filename template (spec §5.4, an explicit user
 * action) and tells the user the resulting name.
 */
export async function renameAttachmentByTemplate(att: AttachmentView, paperId: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().attachment.rename({ id: att.id });
    const next = pathBaseName(res.path);
    const unchanged = pathBaseName(att.path) === next && next !== "";
    showToast(unchanged ? m.detailAttachmentRenameUnchanged() : m.detailAttachmentRenamed(next), "ok");
    await refreshAfterWrite(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/** Converts a linked attachment into managed library storage (copies the file into the library). */
export async function convertAttachmentToManaged(att: AttachmentView, paperId: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    await getOpClient().attachment.convert({ id: att.id });
    showToast(m.detailAttachmentConverted(), "ok");
    await refreshAfterWrite(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/** Re-verifies one attachment file on disk and reports the resulting state. */
export async function checkAttachmentFile(att: AttachmentView, paperId: string): Promise<AttachmentDetailView | null> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().attachment.check({ id: att.id });
    const item = res.results[0]?.attachment ?? null;
    showToast(
      m.detailAttachmentChecked(formatFileStateLabel(item?.state ?? att.state, m)),
      item?.state === "ok" ? "ok" : "warn",
    );
    await refreshAfterWrite(paperId);
    return item;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

/**
 * For a `changed` linked file (spec §5.4): the user accepts the file now on disk. Relinking to the
 * same path re-hashes it, resets the state to ok and queues parsing of the new content.
 */
export async function useNewAttachmentFile(att: AttachmentView, paperId: string): Promise<boolean> {
  const m = getActiveMessages();
  if (!att.path) return false;
  try {
    await getOpClient().attachment.relink({ id: att.id, path: att.path });
    showToast(m.detailAttachmentUseNewDone(), "ok");
    await refreshAfterWrite(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/**
 * Deletes an attachment (the confirm dialog already ran). Managed copies are removed from the
 * library; a linked file on disk is never touched.
 */
export async function deleteAttachmentById(att: AttachmentView, paperId: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    await getOpClient().attachment.delete({ id: att.id });
    showToast(m.detailAttachmentDeleted(), "ok");
    await refreshAfterWrite(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}
