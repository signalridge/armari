import { html, nothing, type TemplateResult } from "lit-html";
import {
  commitEmptyTrash,
  commitPurgePapers,
  commitSoftDeletePapers,
  deleteCollectionFolder,
  deletePaperNote,
  deleteSmartFilterDef,
  deleteTagDef,
  previewDeleteCollectionFolder,
  previewDeleteSmartFilterDef,
  previewDeleteTagDef,
  previewEmptyTrash,
  previewPurgePapers,
  previewSoftDeletePapers,
} from "../state/library";
import { button } from "../../../ui/controls";
import { openDialogFocus } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  setLibraryOrgDialog,
  type LibraryOrgDialogContent,
  type LibraryOrgDialogState,
} from "./LibraryOrgDialogs";

export type PlanConfirmDialogState = Extract<LibraryOrgDialogState, { kind: "planConfirm" }>;

export async function requestDeleteFolderConfirm(id: string, name: string): Promise<void> {
  const preview = await previewDeleteCollectionFolder(id);
  if (!preview) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: { type: "deleteFolder", id, name, count: preview.count, planToken: preview.planToken },
    busy: false,
  });
  openDialogFocus();
}

export async function requestDeleteTagConfirm(id: string, name: string): Promise<void> {
  const preview = await previewDeleteTagDef(id);
  if (!preview) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: {
      type: "deleteTag",
      id,
      name,
      affectedPapers: preview.affectedPapers,
      planToken: preview.planToken,
    },
    busy: false,
  });
  openDialogFocus();
}

export async function requestDeleteSmartFilterConfirm(id: string, name: string): Promise<void> {
  const preview = await previewDeleteSmartFilterDef(id);
  if (!preview) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: { type: "deleteSmartFilter", id, name, planToken: preview.planToken },
    busy: false,
  });
  openDialogFocus();
}

export async function requestSoftDeletePapersConfirm(ids: string[]): Promise<void> {
  const preview = await previewSoftDeletePapers(ids);
  if (!preview) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: {
      type: "softDeletePapers",
      ids: preview.deletedIds,
      count: preview.deletedIds.length,
      planToken: preview.planToken,
    },
    busy: false,
  });
  openDialogFocus();
}

/** Asks for confirmation before deleting a single note (notes have no trash, so the delete is final). */
export function requestDeleteNoteConfirm(noteId: string, paperId: string): void {
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: { type: "deleteNote", noteId, paperId },
    busy: false,
  });
  openDialogFocus();
}

/**
 * Asks for confirmation before deleting a reader annotation. `run` performs the delete and
 * returns whether it succeeded (the dialog then closes); the reader owns what happens after.
 */
export function requestDeleteAnnotationConfirm(run: () => Promise<boolean>): void {
  setLibraryOrgDialog({ kind: "planConfirm", action: { type: "deleteAnnotation", run }, busy: false });
  openDialogFocus();
}

/**
 * Asks for confirmation before deleting an attachment. The body says whether a file on disk goes
 * with it (a managed copy does, a linked original does not); `run` performs the delete.
 */
export function requestDeleteAttachmentConfirm(linkMode: string, run: () => Promise<boolean>): void {
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: { type: "deleteAttachment", linkMode, run },
    busy: false,
  });
  openDialogFocus();
}

/** Same confirm as {@link requestDeleteNoteConfirm} for the reader's notes editor, which owns the delete (`run`). */
export function requestDeleteReaderNoteConfirm(run: () => Promise<boolean>): void {
  setLibraryOrgDialog({ kind: "planConfirm", action: { type: "deleteReaderNote", run }, busy: false });
  openDialogFocus();
}

export async function requestPurgePapersConfirm(ids: string[]): Promise<void> {
  const plans = await previewPurgePapers(ids);
  if (!plans || plans.length === 0) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: { type: "purgePapers", plans, count: plans.length },
    busy: false,
  });
  openDialogFocus();
}

export async function requestEmptyTrashConfirm(): Promise<void> {
  const preview = await previewEmptyTrash();
  if (!preview) return;
  setLibraryOrgDialog({
    kind: "planConfirm",
    action: {
      type: "emptyTrash",
      count: preview.purgedPaperIds.length,
      planToken: preview.planToken,
    },
    busy: false,
  });
  openDialogFocus();
}

export function renderConfirmDeleteDialog(dlg: PlanConfirmDialogState): LibraryOrgDialogContent {
  const { m } = useMessages();
  const act = dlg.action;
  let title = "";
  let desc = "";

  switch (act.type) {
    case "deleteFolder":
      title = m.folderDeleteTitle();
      desc = m.folderDeleteConfirm(act.name);
      break;
    case "deleteTag":
      title = m.tagDeleteTitle();
      desc = m.tagDeleteConfirm(act.name, act.affectedPapers);
      break;
    case "deleteSmartFilter":
      title = m.smartFilterDelete();
      desc = m.smartFilterDeleteConfirm(act.name);
      break;
    case "deleteNote":
    case "deleteReaderNote":
      title = m.noteDeleteConfirmTitle();
      desc = m.noteDeleteConfirmBody();
      break;
    case "deleteAnnotation":
      title = m.annotationDeleteConfirmTitle();
      desc = m.annotationDeleteConfirmBody();
      break;
    case "deleteAttachment":
      title = m.detailAttachmentDeleteTitle();
      desc =
        act.linkMode === "linked"
          ? m.detailAttachmentDeleteLinkedBody()
          : m.detailAttachmentDeleteManagedBody();
      break;
    case "softDeletePapers":
      title = m.trashConfirmDeleteTitle();
      desc = m.trashConfirmDeleteBody(act.count);
      break;
    case "purgePapers":
      title = m.trashConfirmPurgeTitle();
      desc = m.trashConfirmPurgeBody(act.count);
      break;
    case "emptyTrash":
      title = m.trashConfirmEmptyTitle();
      desc = m.trashConfirmPurgeBody(act.count);
      break;
  }

  const submit = async () => {
    if (dlg.busy) return;
    setLibraryOrgDialog({ ...dlg, error: undefined, busy: true });
    let ok = false;
    switch (act.type) {
      case "deleteFolder":
        ok = await deleteCollectionFolder(act.id, act.planToken);
        break;
      case "deleteTag":
        ok = await deleteTagDef(act.id, act.name, act.planToken);
        break;
      case "deleteSmartFilter":
        ok = await deleteSmartFilterDef(act.id, act.planToken);
        break;
      case "deleteNote":
        ok = await deletePaperNote(act.noteId, act.paperId);
        break;
      case "deleteAnnotation":
      case "deleteReaderNote":
      case "deleteAttachment":
        ok = await act.run();
        break;
      case "softDeletePapers":
        ok = await commitSoftDeletePapers(act.ids, act.planToken);
        break;
      case "purgePapers": {
        const purgeRes = await commitPurgePapers(act.plans);
        if (purgeRes.ok) {
          closeLibraryOrgDialog();
          return;
        }
        const cur = getLibraryOrgDialog();
        if (cur?.kind === "planConfirm" && cur.action.type === "purgePapers") {
          const nextPlans = purgeRes.remaining;
          setLibraryOrgDialog({
            kind: "planConfirm",
            action: { type: "purgePapers", plans: nextPlans, count: nextPlans.length },
            error: purgeRes.failures.map((f) => f.message).join("; ") || undefined,
            busy: false,
          });
        }
        return;
      }
      case "emptyTrash":
        ok = await commitEmptyTrash(act.planToken);
        break;
    }
    if (ok) {
      closeLibraryOrgDialog();
    } else {
      const cur = getLibraryOrgDialog();
      if (cur) setLibraryOrgDialog({ ...cur, busy: false });
    }
  };

  const body: TemplateResult = html`<div class="dlg-stack">
    <div class="dlg-note">${desc}</div>
    ${dlg.error ? html`<div class="dlg-error">${dlg.error}</div>` : nothing}
  </div>`;
  const footer: TemplateResult = html`
    <span class="grow"></span>
    ${button({
      label: m.settingsCancel(),
      disabled: dlg.busy,
      dialogFocus: true,
      onClick: () => closeLibraryOrgDialog(),
    })}
    ${button({
      label: m.planConfirmBtn(),
      variant: "danger",
      disabled: dlg.busy,
      onClick: () => void submit(),
    })}
  `;
  return { title, body, footer };
}
