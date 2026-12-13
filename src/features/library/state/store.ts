import type {
  DuplicateCandidateView,
  ExtractionViewOut,
  PaperGetOut,
  PaperSearchHitView,
  PaperSummaryView,
  PassageHitView,
  RelatedPaperView,
  Warning,
} from "../../../api/ops.gen";
import { ensureCardSummariesForPapers } from "../../card/state";
import { createStore } from "../../../ui/store";
import type { CompactColumnDef, DetailTab, LibrarySortKey, LibraryViewMode, SearchGrouping, SidebarCollectionSummary, SidebarSelection, SidebarTagSummary, SmartFilterDef } from "./types";

const DEFAULT_COLUMNS: CompactColumnDef[] = [
  { key: "status", visible: true, sortable: false },
  { key: "title", visible: true, sortable: true, sortAsc: "titleAsc", sortDesc: "titleDesc" },
  { key: "authors", visible: true, sortable: false },
  { key: "venue", visible: true, sortable: false },
  { key: "year", visible: true, sortable: true, sortAsc: "yearAsc", sortDesc: "yearDesc" },
  { key: "citationKey", visible: false, sortable: false },
  { key: "addedAt", visible: false, sortable: true, sortAsc: "addedAsc", sortDesc: "addedDesc" },
  { key: "fileState", visible: false, sortable: false },
  { key: "metadataStatus", visible: false, sortable: false },
  { key: "cardTldr", visible: false, sortable: false },
  { key: "cardType", visible: false, sortable: false },
  { key: "cardMethod", visible: false, sortable: false },
  { key: "cardBestResult", visible: false, sortable: false },
];

export function hasVisibleCardColumns(s: LibraryState = libraryStore.get()): boolean {
  return s.columns.some(
    (c) =>
      c.visible &&
      (c.key === "cardTldr" ||
        c.key === "cardType" ||
        c.key === "cardMethod" ||
        c.key === "cardBestResult"),
  );
}

export function maybeLoadVisibleCardSummaries(): void {
  const s = libraryStore.get();
  if (s.viewMode === "table" && !s.query.trim() && hasVisibleCardColumns(s) && s.items.length > 0) {
    void ensureCardSummariesForPapers(s.items.map((p) => p.id));
  }
}

export const COMFORTABLE_ROW_HEIGHT = 76;
export const TABLE_ROW_HEIGHT = 36;
export const TABLE_HEADER_HEIGHT = 33;
export const LIST_PAGE_LIMIT = 50;
export const MAX_PAGE_LIMIT = 200;

const TAG_PALETTE = [
  "var(--tag-1)",
  "var(--tag-2)",
  "var(--tag-3)",
  "var(--tag-4)",
  "var(--tag-5)",
  "var(--tag-6)",
];

const CSS_COLOR_RE = /^(?:#[0-9a-fA-F]{3,8}|var\(--[a-zA-Z0-9_-]+\)|(?:rgb|hsl)a?\([^)]+\))$/;

export function resolveTagColor(raw: string | undefined, idx: number): string {
  const trimmed = raw?.trim() ?? "";
  if (trimmed && CSS_COLOR_RE.test(trimmed)) {
    return trimmed;
  }
  return TAG_PALETTE[idx % TAG_PALETTE.length]!;
}

export interface LibraryState {
  selection: SidebarSelection;
  viewMode: LibraryViewMode;
  searchGrouping: SearchGrouping;
  query: string;
  sort: LibrarySortKey;
  columns: CompactColumnDef[];
  columnsMenuOpen: boolean;

  items: PaperSummaryView[];
  nextCursor?: string;
  hasMore: boolean;
  total: number | null;
  allTotal: number | null;
  unreadCount: number | null;
  needsReviewCount: number | null;
  mcpAddedCount: number | null;
  trashCount: number | null;
  tags: SidebarTagSummary[];
  collections: SidebarCollectionSummary[];
  smartFilters: SmartFilterDef[];
  expandedCollectionIds: string[];
  expandedSmartFilterIds: string[];

  loading: boolean;
  loadingMore: boolean;
  error: string | null;

  searchHits: PaperSearchHitView[];
  passageHits: PassageHitView[];
  searchNextCursor?: string;
  searchHasMore: boolean;
  searchTotal: number;
  searchLatencyMs: number;
  /** Warnings from the last search page (semanticUnavailable, indexBuilding, ...). */
  searchWarnings: Warning[];
  /** The user chose "match any word" for the current query. */
  searchMatchAny: boolean;
  /** Words a match-any rerun would use; set when a plain multi-word query found nothing. */
  searchMatchAnyTerms: string[];

  /** Incremented when a user action (sort, filter, query, view toggle) resets list scroll to top. */
  scrollResetToken: number;
  selectedPaperId: string | null;
  selectedPaperIds: string[];
  selectionAnchorId: string | null;
  multiSelectMode: boolean;
  detailTab: DetailTab;
  detailPaper: PaperGetOut | null;
  detailLoading: boolean;
  detailError: string | null;
  detailExtraction: ExtractionViewOut | null;
  detailRelated: RelatedPaperView[];
  detailDuplicates: DuplicateCandidateView[];
  detailBibtex: string | null;
}

const VIEW_MODE_STORAGE_KEY = "armari.library.viewMode.v1";

/** Reads the persisted list/table view mode (device-local UI preference); defaults to the list. */
export function loadStoredViewMode(): LibraryViewMode {
  if (typeof localStorage === "undefined") return "list";
  try {
    return localStorage.getItem(VIEW_MODE_STORAGE_KEY) === "table" ? "table" : "list";
  } catch {
    return "list";
  }
}

/** Persists the view mode so it survives a relaunch. */
export function persistViewMode(mode: LibraryViewMode): void {
  if (typeof localStorage === "undefined") return;
  try {
    localStorage.setItem(VIEW_MODE_STORAGE_KEY, mode);
  } catch {
    // Ignore storage quota errors in restricted WebViews.
  }
}

const SORT_STORAGE_KEY = "armari.library.sort.v1";
const SORT_KEYS: readonly LibrarySortKey[] = [
  "addedDesc",
  "addedAsc",
  "updatedDesc",
  "yearDesc",
  "yearAsc",
  "titleAsc",
  "titleDesc",
  "ratingDesc",
];

/** Reads the persisted sort order (device-local UI preference); defaults to recently added. */
export function loadStoredSort(): LibrarySortKey {
  if (typeof localStorage === "undefined") return "addedDesc";
  try {
    const raw = localStorage.getItem(SORT_STORAGE_KEY);
    return SORT_KEYS.find((k) => k === raw) ?? "addedDesc";
  } catch {
    return "addedDesc";
  }
}

/** Persists the sort order so it survives a relaunch. */
export function persistSort(sort: LibrarySortKey): void {
  if (typeof localStorage === "undefined") return;
  try {
    localStorage.setItem(SORT_STORAGE_KEY, sort);
  } catch {
    // Ignore storage quota errors in restricted WebViews.
  }
}

export const libraryStore = createStore<LibraryState>({
  selection: { kind: "bucket", bucket: "all" },
  viewMode: loadStoredViewMode(),
  searchGrouping: "paper",
  query: "",
  sort: loadStoredSort(),
  columns: DEFAULT_COLUMNS.map((c) => ({ ...c })),
  columnsMenuOpen: false,

  items: [],
  nextCursor: undefined,
  hasMore: false,
  total: null,
  allTotal: null,
  unreadCount: null,
  needsReviewCount: null,
  mcpAddedCount: null,
  trashCount: null,
  tags: [],
  collections: [],
  smartFilters: [],
  expandedCollectionIds: [],
  expandedSmartFilterIds: [],

  loading: false,
  loadingMore: false,
  error: null,

  searchHits: [],
  passageHits: [],
  searchNextCursor: undefined,
  searchHasMore: false,
  searchTotal: 0,
  searchLatencyMs: 0,
  searchWarnings: [],
  searchMatchAny: false,
  searchMatchAnyTerms: [],

  scrollResetToken: 0,
  selectedPaperId: null,
  selectedPaperIds: [],
  selectionAnchorId: null,
  multiSelectMode: false,
  detailTab: "info",
  detailPaper: null,
  detailLoading: false,
  detailError: null,
  detailExtraction: null,
  detailRelated: [],
  detailDuplicates: [],
  detailBibtex: null,
});
