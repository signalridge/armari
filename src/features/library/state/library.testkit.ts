import { afterEach } from "bun:test";
import { resetOpClient } from "../../../api/client";
import type { OpClient, PaperSummaryView } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { libraryStore, registerLibraryScrollContainer } from "./library";

export function makePaperSummary(id: string, overrides: Partial<PaperSummaryView> = {}): PaperSummaryView {
  return {
    id,
    seq: 1,
    revision: 1,
    status: "ok",
    type: "article",
    title: `Paper ${id}`,
    year: 2024,
    venue: "ICLR",
    venueShort: "ICLR",
    citationKey: `key_${id}`,
    rating: 0,
    flagged: false,
    private: false,
    readStatus: "unread",
    addedAt: 1700000000000,
    updatedAt: 1700000000000,
    creators: [{ family: "Bahri", given: "Dara", role: "author" }],
    tags: [{ id: "t1", name: "tabular", color: "var(--tag-1)" }],
    collections: ["col-1"],
    hasPdf: true,
    ...overrides,
  };
}

export function makeFakeOpClient(overrides: Partial<{
  paperList: OpClient["paper"]["list"];
  paperGet: OpClient["paper"]["get"];
  paperCounts: OpClient["paper"]["counts"];
  paperSearch: OpClient["paper"]["search"];
  paperDuplicates: OpClient["paper"]["duplicates"];
  paperDownloadPdf: OpClient["paper"]["downloadPdf"];
  paperConfirm: OpClient["paper"]["confirm"];
  paperUpdate: OpClient["paper"]["update"];
  paperDelete: OpClient["paper"]["delete"];
  paperRestore: OpClient["paper"]["restore"];
  paperPurge: OpClient["paper"]["purge"];
  paperRefresh: OpClient["paper"]["refresh"];
  noteFromAttachment: OpClient["note"]["fromAttachment"];
  passageSearch: OpClient["passage"]["search"];
  collectionList: OpClient["collection"]["list"];
  collectionCreate: OpClient["collection"]["create"];
  collectionUpdate: OpClient["collection"]["update"];
  collectionMove: OpClient["collection"]["move"];
  collectionDelete: OpClient["collection"]["delete"];
  collectionAdd: OpClient["collection"]["add"];
  collectionRemove: OpClient["collection"]["remove"];
  tagList: OpClient["tag"]["list"];
  tagCreate: OpClient["tag"]["create"];
  tagUpdate: OpClient["tag"]["update"];
  tagDelete: OpClient["tag"]["delete"];
  tagApply: OpClient["tag"]["apply"];
  smartFilterList: OpClient["smartFilter"]["list"];
  smartFilterCreate: OpClient["smartFilter"]["create"];
  smartFilterUpdate: OpClient["smartFilter"]["update"];
  smartFilterMove: OpClient["smartFilter"]["move"];
  smartFilterDelete: OpClient["smartFilter"]["delete"];
}>): OpClient {
  const emptyProxy = new Proxy(
    {},
    {
      get() {
        return async () => ({});
      },
    },
  );
  return new Proxy(
    {
      invoke: (async () => ({})) as unknown as OpClient["invoke"],
      subscribeEvents: () => () => {},
      citation: {
        export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }),
      },
      collection: {
        list: overrides.collectionList ?? (async () => ({ collections: [] })),
        create: overrides.collectionCreate ?? (async () => ({ id: "c-new", name: "New", position: 0, revision: 1, count: 0 })),
        update: overrides.collectionUpdate ?? (async () => ({ id: "c1", name: "Updated", position: 0, revision: 2, count: 0 })),
        move: overrides.collectionMove ?? (async () => ({ id: "c1", name: "Moved", position: 0, revision: 2, count: 0 })),
        delete: overrides.collectionDelete ?? (async () => ({ deleted: true, dryRun: false })),
        add: overrides.collectionAdd ?? (async () => ({ affectedPapers: 0 })),
        remove: overrides.collectionRemove ?? (async () => ({ affectedPapers: 0 })),
      },
      extraction: {
        get: async () => ({ extracted: false, paperId: "", schemaId: "paper_card" }),
      },
      metadata: {
        apply: async () => ({
          paper: {
            ...makePaperSummary("p1"),
            abstract: "",
            attachments: [],
            notes: [],
            hasFulltext: false,
          },
        }),
        candidates: async () => ({
          paperId: "p1",
          paperRevision: 1,
          candidates: [],
          sourcesAttempted: [],
          titleSearchSkipped: false,
        }),
      },
      note: {
        fromAttachment: overrides.noteFromAttachment ?? (async () => ({
          note: { id: "n1", paperId: "p1", bodyMd: "", revision: 1, createdAt: 1, updatedAt: 1 },
          alreadyImported: false,
          attachmentPreserved: true,
        })),
      },
      paper: {
        confirm: overrides.paperConfirm ?? (async () => ({
          ...makePaperSummary("p1"),
          abstract: "",
          attachments: [],
          notes: [],
          hasFulltext: false,
        })),
        counts: overrides.paperCounts ?? (async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 })),
        downloadPdf: overrides.paperDownloadPdf ?? (async () => ({ queued: false, reason: "no_open_access" })),
        duplicates: overrides.paperDuplicates ?? (async () => ({ items: [] })),
        get: overrides.paperGet ?? (async ({ selector }) => ({
          ...makePaperSummary("id" in selector ? selector.id : "p1"),
          abstract: "Abstract text",
          attachments: [],
          notes: [],
          hasFulltext: false,
        })),
        list: overrides.paperList ?? (async () => ({ data: [], total: 0 })),
        related: async () => ({ data: [] }),
        search: overrides.paperSearch ?? (async () => ({ data: [], total: 0 })),
        update: overrides.paperUpdate ?? (async () => ({
          ...makePaperSummary("p1"),
          abstract: "",
          attachments: [],
          notes: [],
          hasFulltext: false,
        })),
        delete: overrides.paperDelete ?? (async () => ({ deletedIds: [], dryRun: false })),
        restore: overrides.paperRestore ?? (async () => ({ restored: [], dryRun: false })),
        purge: overrides.paperPurge ?? (async () => ({ purgedPaperIds: [], attachmentPaths: [], dryRun: false })),
        refresh: overrides.paperRefresh ?? (async () => ({ queuedCount: 0, jobs: [] })),
      },
      passage: {
        search: overrides.passageSearch ?? (async () => ({ data: [], totalCandidates: 0, totalTokens: 0 })),
      },
      smartFilter: {
        list: overrides.smartFilterList ?? (async () => ({ items: [] })),
        create: overrides.smartFilterCreate ?? (async () => ({ id: "sf-new", name: "New", query: "tag:x", position: 0, revision: 1 })),
        update: overrides.smartFilterUpdate ?? (async () => ({ id: "sf-1", name: "Upd", query: "tag:x", position: 0, revision: 2 })),
        move: overrides.smartFilterMove ?? (async () => ({ id: "sf-1", name: "Moved", query: "tag:x", position: 0, revision: 2 })),
        delete: overrides.smartFilterDelete ?? (async () => ({ deleted: true, dryRun: false })),
      },
      tag: {
        list: overrides.tagList ?? (async () => ({ tags: [] })),
        create: overrides.tagCreate ?? (async () => ({ id: "t-new", name: "new", revision: 1, count: 0 })),
        update: overrides.tagUpdate ?? (async () => ({ id: "t1", name: "upd", revision: 2, count: 0 })),
        delete: overrides.tagDelete ?? (async () => ({ deleted: true, affectedPapers: 0, dryRun: false })),
        apply: overrides.tagApply ?? (async () => ({ affectedPapers: 0 })),
      },
    } as unknown as OpClient,
    {
      get(target, prop) {
        if (prop in target) {
          return Reflect.get(target, prop);
        }
        return emptyProxy;
      },
    },
  );
}

/** Registers the shared per-test reset (op client, scroll container, stores). Call once at the top of each test file. */
export function installLibraryTestReset(): void {
  afterEach(() => {
    resetOpClient();
    registerLibraryScrollContainer(null);
    libraryStore.reset();
    appStore.reset();
  });
}
