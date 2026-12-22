import type { Locator } from "../../../api/locator";

/** §5.6 PDF-point rectangle [x1, y1, x2, y2] with CropBox top-left origin. */
export type NormalizedRect = [number, number, number, number];

export type AnnotationType = "highlight" | "underline" | "note" | "image";

/** UI v2 four semantic highlight keys (key/method/question/def) plus legacy color names. */
export type SemanticAnnotationColor = "key" | "method" | "question" | "def";
export type LegacyAnnotationColor = "yellow" | "blue" | "green" | "pink" | "purple";
export type AnnotationColor = SemanticAnnotationColor | LegacyAnnotationColor;

export type ReaderTool = "select" | AnnotationType;

export type ReaderSidebarTab = "outline" | "thumbnails" | "annotations";

export type ZoomPreset = "fit-width" | "fit-page" | "custom";

export type PaperSurfaceMode = "white" | "dim";

/** Normalized UI representation of an annotation (from annotation.* ops). */
export interface Annotation {
  id: string;
  attachmentId: string;
  type: AnnotationType;
  text: string;
  comment: string;
  color: AnnotationColor;
  pageIndex: number;
  pageLabel: string | null;
  rects: NormalizedRect[];
  sortIndex: string;
  createdAt: number;
  updatedAt: number;
  revision?: number;
}

/** Normalized UI representation of a Markdown note (from note.* ops). */
export interface Note {
  id: string;
  paperId: string;
  bodyMd: string;
  createdAt: number;
  updatedAt: number;
  revision?: number;
}

export interface CreateAnnotationInput {
  attachmentId: string;
  type: AnnotationType;
  text?: string;
  comment?: string;
  color?: AnnotationColor;
  pageIndex: number;
  pageLabel?: string | null;
  rects: NormalizedRect[];
}

export interface UpdateAnnotationInput {
  text?: string;
  comment?: string;
  color?: AnnotationColor;
  rects?: NormalizedRect[];
  expectedRevision?: number;
}

export interface ExportMarkdownOptions {
  title?: string;
  citationKey?: string | null;
  template?: string;
  includeImages?: boolean;
  viewer?: unknown;
}

export interface OutlineNode {
  id: string;
  title: string;
  pageIndex: number | null; // 0-based
  items: OutlineNode[];
}

export type PageLink =
  | {
      id: string;
      kind: "internal";
      rect: NormalizedRect; // §5.6 PDF-point coordinates
      destPageIndex: number; // 0-based
      /** Vertical offset inside destination page in §5.6 PDF points, if specified. */
      destYPoints?: number | null;
    }
  | {
      id: string;
      kind: "external";
      rect: NormalizedRect; // §5.6 PDF-point coordinates
      url: string;
    };

export interface PageTextItemBox {
  str: string;
  rect: NormalizedRect; // §5.6 PDF-point coordinates
}

export interface PageTextContentData {
  pageIndex: number;
  fullText: string;
  items: PageTextItemBox[];
}

export interface SearchMatch {
  id: string;
  pageIndex: number; // 0-based
  rects: NormalizedRect[];
  excerpt: string;
}

export type LocatorResolutionStatus = "exact" | "relocated" | "fallback";

export interface LocatorResolution {
  locator: Locator;
  pageIndex: number; // 0-based target page
  rects: NormalizedRect[];
  status: LocatorResolutionStatus;
  warningKey: string | null;
}

export interface ReaderTab {
  id: string;
  paperId: string;
  attachmentId: string;
  title: string;
  citationKey: string | null;
  url: string;
  sha256: string;
}

export interface ReadingPosition {
  page: number; // 1-based
  scale: number;
  zoomPreset: ZoomPreset;
  updatedAt: number;
}

export interface FontEntry {
  id: string;
  family: string;
  charset: number;
  charsetName: string;
  format: string;
  size: number;
  url: string;
}

export interface FontManifest {
  available: boolean;
  fonts: FontEntry[];
  missingCharsets: string[];
}

export interface FontStatus {
  available: boolean;
  missingCharsets: string[];
  loadedFamilies: string[];
}
