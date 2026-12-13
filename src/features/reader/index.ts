/** Public surface of the reader feature. Other features and the shell import only from here. */
export {
  renderReaderMountView,
} from "./view/ReaderMountView";
export { refreshReaderOnPaperEvent, resetReaderForSwitch } from "./view/readerState";
export { flushAllPendingNoteSaves, resetAnnotationsForSwitch } from "./view/annotationsState";
export { resetReaderUiForSwitch } from "./view/ReaderView";
