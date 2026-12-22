/** Public surface of the library feature. Other features and the shell import only from here. */
export {
  renderDetailBar,
  renderDetailPane,
  startPaperMetadataEdit,
} from "./view/DetailPane";
export {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  openFolderCreateDialog,
  openFolderMoveDialog,
  openFolderRenameDialog,
  openSmartFilterCreateDialog,
  openSmartFilterEditDialog,
  openSmartFilterMoveDialog,
  openTagCreateDialog,
  openTagEditDialog,
  renderLibraryOrgDialog,
  requestDeleteAnnotationConfirm,
  requestDeleteReaderNoteConfirm,
  requestDeleteFolderConfirm,
  requestDeleteSmartFilterConfirm,
  requestDeleteTagConfirm,
  requestSoftDeletePapersConfirm,
} from "./view/LibraryOrgDialogs";
export {
  renderLibraryTopbar,
  renderLibraryView,
} from "./view/LibraryView";
export {
  closeMergeDialog,
  getMergeDialogTarget,
  mergeDialogStore,
  openMergeDialog,
  renderMergeDialog,
} from "./view/MergeDialog";
export { handleQuickLookFallbackKeydown, handleQuickLookKeydown } from "./state/quickLook";
