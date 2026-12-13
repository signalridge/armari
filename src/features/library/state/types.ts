export type LibraryBucket = "all" | "unread" | "needs_review" | "mcp_added" | "trash";

export type SidebarSelection =
  | { kind: "bucket"; bucket: LibraryBucket }
  | { kind: "collection"; collectionId: string }
  | { kind: "tag"; tagName: string }
  | { kind: "smartFilter"; filterId: string; name: string; query: string };

export type LibraryViewMode = "list" | "table";
export type SearchGrouping = "paper" | "passage";
export type DetailTab = "info" | "annotations" | "notes" | "card" | "refs";

export type LibrarySortKey =
  | "addedDesc"
  | "addedAsc"
  | "updatedDesc"
  | "yearDesc"
  | "yearAsc"
  | "titleAsc"
  | "titleDesc"
  | "ratingDesc";

export type CompactColumnKey =
  | "status"
  | "title"
  | "authors"
  | "venue"
  | "year"
  | "citationKey"
  | "addedAt"
  | "fileState"
  | "metadataStatus"
  | "cardTldr"
  | "cardType"
  | "cardMethod"
  | "cardBestResult";

export interface CompactColumnDef {
  key: CompactColumnKey;
  visible: boolean;
  sortable: boolean;
  sortAsc?: LibrarySortKey;
  sortDesc?: LibrarySortKey;
}

export interface SidebarTagSummary {
  id: string;
  name: string;
  color: string;
  count: number;
  revision: number;
}

export interface SidebarCollectionSummary {
  id: string;
  parentId?: string;
  name: string;
  position: number;
  count: number;
  revision: number;
  isPrivate?: boolean;
}

export interface SmartFilterDef {
  id: string;
  parentId?: string;
  name: string;
  query: string;
  revision: number;
}

export interface TreeNode<T> {
  item: T;
  depth: number;
  hasChildren: boolean;
  children: Array<TreeNode<T>>;
}

export interface FlatTreeRow<T> {
  item: T;
  depth: number;
  hasChildren: boolean;
  expanded: boolean;
}
