import { nothing, type TemplateResult } from "lit-html";
import { libraryStore, type PurgePaperPlan } from "../state/library";
import { dialog } from "../../../ui/dialog";
import { registerModalOverlay } from "../../../ui/overlay";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { useMessages } from "../../../i18n/i18n";
import { renderFolderDialog } from "./OrgFolderDialogs";
import { renderTagDialog } from "./OrgTagDialogs";
import { renderSmartFilterDialog } from "./OrgSmartFilterDialogs";
import { renderBatchActionDialog } from "./BatchActionDialogs";
import { renderConfirmDeleteDialog } from "./ConfirmDeleteDialogs";

export {
  openFolderCreateDialog,
  openFolderMoveDialog,
  openFolderRenameDialog,
} from "./OrgFolderDialogs";
export {
  openTagCreateDialog,
  openTagEditDialog,
} from "./OrgTagDialogs";
export {
  openSmartFilterCreateDialog,
  openSmartFilterEditDialog,
  openSmartFilterMoveDialog,
} from "./OrgSmartFilterDialogs";
export {
  openBatchFoldersDialog,
  openBatchStatusDialog,
  openBatchTagsDialog,
} from "./BatchActionDialogs";
export {
  requestDeleteAnnotationConfirm,
  requestDeleteAttachmentConfirm,
  requestDeleteFolderConfirm,
  requestDeleteNoteConfirm,
  requestDeleteReaderNoteConfirm,
  requestDeleteSmartFilterConfirm,
  requestDeleteTagConfirm,
  requestEmptyTrashConfirm,
  requestPurgePapersConfirm,
  requestSoftDeletePapersConfirm,
} from "./ConfirmDeleteDialogs";

export interface LibraryOrgDialogContent {
  title: string;
  body: TemplateResult;
  footer: TemplateResult;
}

export type LibraryOrgDialogState =
  | { kind: "folderCreate"; name: string; parentId: string; busy: boolean }
  | { kind: "folderRename"; id: string; expectedRevision: number; name: string; busy: boolean }
  | { kind: "folderMove"; id: string; name: string; expectedRevision: number; parentId: string; busy: boolean }
  | { kind: "tagCreate"; name: string; color: string; busy: boolean }
  | { kind: "tagEdit"; id: string; oldName: string; expectedRevision: number; name: string; color: string; busy: boolean }
  | { kind: "smartFilterCreate"; name: string; query: string; parentId: string; busy: boolean }
  | { kind: "smartFilterEdit"; id: string; expectedRevision: number; name: string; query: string; parentId: string; busy: boolean }
  | {
      kind: "smartFilterMove";
      id: string;
      name: string;
      expectedRevision: number;
      parentId: string;
      effectiveQuery: string;
      beforeCount: number | null;
      afterCount: number | null;
      planToken?: string;
      previewError?: string;
      loadingPreview: boolean;
      busy: boolean;
    }
  | { kind: "batchTags"; paperIds: string[]; addText: string; removeText: string; busy: boolean }
  | { kind: "batchFolders"; paperIds: string[]; collectionId: string; action: "add" | "remove"; busy: boolean }
  | {
      kind: "batchStatus";
      paperIds: string[];
      readStatus: "" | "unread" | "reading" | "read";
      flagged: "" | "true" | "false";
      privateVal: "" | "true" | "false";
      rating: "" | "0" | "1" | "2" | "3" | "4" | "5";
      busy: boolean;
    }
  | {
      kind: "planConfirm";
      action:
        | { type: "deleteFolder"; id: string; name: string; count: number; planToken?: string }
        | { type: "deleteTag"; id: string; name: string; affectedPapers: number; planToken?: string }
        | { type: "deleteSmartFilter"; id: string; name: string; planToken?: string }
        | { type: "deleteNote"; noteId: string; paperId: string }
        | { type: "deleteReaderNote"; run: () => Promise<boolean> }
        | { type: "deleteAnnotation"; run: () => Promise<boolean> }
        | { type: "deleteAttachment"; linkMode: string; run: () => Promise<boolean> }
        | { type: "softDeletePapers"; ids: string[]; count: number; planToken?: string }
        | { type: "purgePapers"; plans: PurgePaperPlan[]; count: number }
        | { type: "emptyTrash"; count: number; planToken?: string };
      error?: string;
      busy: boolean;
    };

let orgDialog: LibraryOrgDialogState | null = null;

function notifyOrgDialog(): void {
  libraryStore.update((s) => ({ ...s }));
}

export function getLibraryOrgDialog(): LibraryOrgDialogState | null {
  return orgDialog;
}

export function setLibraryOrgDialog(next: LibraryOrgDialogState | null): void {
  orgDialog = next;
  notifyOrgDialog();
}

export function closeLibraryOrgDialog(): void {
  if (!orgDialog) return;
  orgDialog = null;
  notifyOrgDialog();
}

export function resetLibraryOrgDialog(): void {
  orgDialog = null;
}

registerLibraryScopedReset(resetLibraryOrgDialog);
registerModalOverlay("library.orgDialog", () => Boolean(orgDialog));

export function renderLibraryOrgDialog(): TemplateResult | typeof nothing {
  if (!orgDialog) return nothing;
  const dlg = orgDialog;
  const { m } = useMessages();

  let content: LibraryOrgDialogContent;
  switch (dlg.kind) {
    case "folderCreate":
    case "folderRename":
    case "folderMove":
      content = renderFolderDialog(dlg);
      break;
    case "tagCreate":
    case "tagEdit":
      content = renderTagDialog(dlg);
      break;
    case "smartFilterCreate":
    case "smartFilterEdit":
    case "smartFilterMove":
      content = renderSmartFilterDialog(dlg);
      break;
    case "batchTags":
    case "batchFolders":
    case "batchStatus":
      content = renderBatchActionDialog(dlg);
      break;
    case "planConfirm":
      content = renderConfirmDeleteDialog(dlg);
      break;
  }

  return dialog({
    open: true,
    title: content.title,
    ariaLabel: content.title,
    closeLabel: m.dismissBtn(),
    size: dlg.kind === "planConfirm" ? "sm" : "md",
    onClose: dlg.busy ? undefined : () => closeLibraryOrgDialog(),
    content: content.body,
    footer: content.footer,
  });
}
