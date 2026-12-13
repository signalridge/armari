export {
  buildSortIndex,
  mergeLineRects,
  normalizeRect,
  pdfRectToViewport,
  viewportRectToPdf,
} from "./coords";
export {
  buildCandidatePageOrder,
  resolveLocator,
  searchQuoteInPageItems,
} from "./locator";
export { renderSafeMarkdown } from "./markdown";
export {
  ArmariRangeTransport,
  DEFAULT_RANGE_CHUNK_SIZE,
  openRangeTransport,
  parseContentRange,
  READER_RANGE_CHUNK_SIZE,
  type ContentRangeInfo,
  type RangeChunkEvent,
  type RangeTransportOptions,
} from "./transport";
export type {
  Annotation,
  AnnotationColor,
  AnnotationType,
  CreateAnnotationInput,
  ExportMarkdownOptions,
  FontEntry,
  FontManifest,
  FontStatus,
  LegacyAnnotationColor,
  LocatorResolution,
  LocatorResolutionStatus,
  NormalizedRect,
  Note,
  OutlineNode,
  PageTextContentData,
  PageTextItemBox,
  PaperSurfaceMode,
  ReaderSidebarTab,
  ReaderTab,
  ReaderTool,
  ReadingPosition,
  SearchMatch,
  SemanticAnnotationColor,
  UpdateAnnotationInput,
  ZoomPreset,
} from "./types";
export {
  fontProtocolURL,
  pdfAttachmentURL,
  resolveDevInitialURL,
  resolveFontProtocolURL,
  resolvePDFProtocolURL,
  resolveRuntimeFontManifestURL,
  resolveRuntimePDFURL,
} from "./url";
export {
  computeBoundedRasterDpr,
  MAX_PAGE_CANVAS_PIXELS,
  MAX_RASTER_DPR,
  openPDF,
  type OpenPDFOptions,
  type PageRenderOptions,
  type PageRenderResult,
  type PDFViewer,
} from "./viewer";
export {
  createEmbedPDFWorker,
  getEmbedPDFWasmUrl,
  resolveOwnOriginURL,
} from "./worker";
