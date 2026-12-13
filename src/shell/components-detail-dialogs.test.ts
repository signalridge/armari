import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../api/client";
import type {
  MetadataApplyIn,
  MetadataCandidatesIn,
  OpClient,
  PaperGetIn,
  PaperMergeIn,
} from "../api/ops.gen";
import { appStore, setViewportWidth } from "./app";
import { libraryStore } from "../features/library/state/library";
import { settingsStore } from "../features/settings/state/settings";
import { renderDetailPane } from "../features/library/view/DetailPane";
import {
  applySelectedMetadataCandidate,
  getCandidatesDialogState,
  loadMetadataCandidates,
  openCandidatesDialog,
  rejectAllMetadataCandidates,
  renderMetadataCandidatesDialog,
} from "../features/import/view/MetadataCandidatesDialog";
import {
  confirmMergeTransaction,
  getMergeDialogState,
  loadMergePreview,
  openMergeDialog,
  renderMergeDialog,
  resetMergeDialogState,
  resolveMergeEditConflict,
  swapMergePapers,
} from "../features/library/view/MergeDialog";
import { installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

describe("lit-html view templates", () => {
  test("DetailPane renders OA evidence, disabled Download PDF on no_open_access, markdown Convert to Note, and review/duplicate banners", () => {
    setViewportWidth(1280);
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p-ux",
      detailTab: "info",
      detailDuplicates: [{ paperId: "p-dup", title: "Possible Dup", doi: "10.1/dup", reason: "title" }],
      detailPaper: {
        id: "p-ux",
        seq: 10,
        revision: 4,
        status: "needs_review",
        type: "article",
        title: "Attention Is All You Need",
        abstract: "Abstract",
        year: 2017,
        venue: "NeurIPS",
        venueShort: "NeurIPS",
        citationKey: "vaswani2017",
        rating: 0,
        flagged: false,
        private: false,
        readStatus: "unread",
        addedAt: 1700000000000,
        updatedAt: 1700000000000,
        creators: [{ family: "Vaswani", given: "Ashish", role: "author" }],
        tags: [],
        collections: [],
        attachments: [
          {
            id: "att-md",
            role: "supplement",
            linkMode: "managed",
            path: "/tmp/reading-notes.md",
            contentType: "text/markdown",
            sha256: "deadbeef12345678",
            size: 512,
            state: "ok",
            addedAt: 1700000000000,
          },
        ],
        notes: [
          {
            id: "note-from-md",
            bodyMd: "# Notes",
            revision: 1,
            createdAt: 1700000001000,
            updatedAt: 1700000001000,
          },
        ],
        hasFulltext: false,
        openAccessEvidence: {
          source: "arxiv",
          criterion: "eprint_open_access",
          url: "https://arxiv.org/pdf/1706.03762",
        },
        extra: {
          needs_review_reason: "low_confidence_match",
          note_sources: {
            deadbeef12345678: "note-from-md",
          },
        },
      },
    }));

    const oaHtml = renderTemplateToString(renderDetailPane());
    expect(oaHtml).toContain("Metadata Needs Review");
    expect(oaHtml).toContain("Title similarity is below automatic confirmation threshold.");
    expect(oaHtml).toContain("Possible Dup");
    expect(oaHtml).toContain("Similar title & year");
    expect(oaHtml).toContain("Merge");
    expect(oaHtml).toContain("arxiv · eprint_open_access");
    expect(oaHtml).toContain("https://arxiv.org/pdf/1706.03762");
    expect(oaHtml).toContain("Download Open-Access PDF");
    expect(oaHtml).toContain("Convert to Note");
    expect(oaHtml).toContain("Converted to note");

    // In offline privacy mode, Download Open-Access PDF must be disabled cleanly.
    const prevPriv = settingsStore.get().privacy;
    settingsStore.update((s) => ({
      ...s,
      privacy: {
        defaultNetworkMode: "offline",
        effectiveMode: "offline",
        features: {
          scrapeIdentifier: false,
          scrapeTitle: false,
          downloadPdf: false,
          layoutParse: false,
          embedding: false,
          extract: false,
          updateCheck: false,
        },
        configRevision: "1",
        policyRevision: 1,
      },
    }));
    const offlineHtml = renderTemplateToString(renderDetailPane());
    expect(offlineHtml).toContain("Blocked by privacy or network mode");
    expect(offlineHtml).toContain("?disabled=true");
    settingsStore.update((s) => ({ ...s, privacy: prevPriv }));

    // Without OA evidence and with fetch_pdf_reason=no_open_access, reason is rendered cleanly.
    libraryStore.update((s) => ({
      ...s,
      detailDuplicates: [],
      detailPaper: s.detailPaper
        ? {
            ...s.detailPaper,
            status: "ok",
            arxivId: undefined,
            openAccessEvidence: undefined,
            extra: { fetch_pdf_reason: "no_open_access" },
          }
        : null,
    }));
    const noOaHtml = renderTemplateToString(renderDetailPane());
    expect(noOaHtml).toContain("No open-access PDF source");
  });

  test("MetadataCandidatesDialog binds paperId + revision, blocks stale apply, and forwards manual overrides", async () => {
    const applyCalls: Array<Record<string, unknown>> = [];
    const rejectCalls: Array<Record<string, unknown>> = [];
    const candCalls: Array<Record<string, unknown>> = [];
    setOpClientForTests({
      metadata: {
        candidates: async (req: MetadataCandidatesIn) => {
          candCalls.push(req as unknown as Record<string, unknown>);
          return {
            paperId: "p-cand",
            paperRevision: 2,
            sourcesAttempted: ["crossref", "arxiv"],
            titleSearchSkipped: false,
            candidates: [
              {
                source: "crossref",
                queryKind: "doi",
                title: "Verified Candidate Title",
                doi: "10.1000/test",
                year: 2024,
                similarity: 0.96,
                creators: [{ family: "Lovelace", given: "Ada", role: "author" }],
                candidateToken: "tok-123",
                openAccessEvidence: {
                  source: "unpaywall",
                  criterion: "oa_location",
                  url: "https://example.org/oa.pdf",
                },
              },
            ],
          };
        },
        apply: async (req: MetadataApplyIn) => {
          applyCalls.push(req as unknown as Record<string, unknown>);
          return {
            paper: {
              id: "p-cand",
              seq: 1,
              revision: 3,
              status: "ok",
              type: "article",
              title: "Verified Candidate Title",
              abstract: "",
              year: 2024,
              venue: "",
              venueShort: "",
              citationKey: "",
              rating: 0,
              flagged: false,
              private: false,
              readStatus: "unread",
              addedAt: 1,
              updatedAt: 1,
              creators: [],
              tags: [],
              collections: [],
              attachments: [],
              notes: [],
              hasFulltext: false,
            },
          };
        },
      },
      paper: {
        get: async () => ({
          id: "p-cand",
          seq: 1,
          revision: 2,
          status: "needs_review",
          type: "article",
          title: "Draft",
          abstract: "",
          year: 2024,
          venue: "",
          venueShort: "",
          citationKey: "",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 1,
          updatedAt: 1,
          creators: [],
          tags: [],
          collections: [],
          attachments: [],
          notes: [],
          hasFulltext: false,
          extra: {
            needs_review_candidates: [{ source: "crossref", title: "Verified Candidate Title" }],
            needs_review_reason: "ambiguous",
          },
        }),
        update: async (req: Record<string, unknown>) => {
          rejectCalls.push(req);
          return {
            id: "p-cand",
            seq: 1,
            revision: 3,
            status: "needs_review",
            type: "article",
            title: "Draft",
            abstract: "",
            year: 2024,
            venue: "",
            venueShort: "",
            citationKey: "",
            rating: 0,
            flagged: false,
            private: false,
            readStatus: "unread",
            addedAt: 1,
            updatedAt: 1,
            creators: [],
            tags: [],
            collections: [],
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, trash: 0 }),
        list: async () => ({ data: [], total: 0 }),
        search: async () => ({ data: [], total: 0 }),
        related: async () => ({ data: [] }),
        duplicates: async () => ({ items: [] }),
      },
      extraction: { get: async () => ({ extracted: false, paperId: "p-cand", schemaId: "paper_card" }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ filters: [] }) },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      detailPaper: {
        id: "p-cand",
        seq: 1,
        revision: 2,
        status: "needs_review",
        type: "article",
        title: "Draft",
        abstract: "",
        year: 2024,
        venue: "",
        venueShort: "",
        citationKey: "",
        rating: 0,
        flagged: false,
        private: false,
        readStatus: "unread",
        addedAt: 1,
        updatedAt: 1,
        creators: [],
        tags: [],
        collections: [],
        attachments: [],
        notes: [],
        hasFulltext: false,
        extra: {
          needs_review_candidates: [{ source: "crossref", title: "Verified Candidate Title" }],
          needs_review_reason: "ambiguous",
        },
      },
    }));
    openCandidatesDialog("p-cand");

    await loadMetadataCandidates("p-cand", { doi: "10.1000/test", arxivId: "2401.00001" });
    expect(candCalls[0]).toMatchObject({
      selector: { id: "p-cand" },
      doi: "10.1000/test",
      arxivId: "2401.00001",
    });
    expect(getCandidatesDialogState().fetchedRevision).toBe(2);

    const renderedFresh = renderTemplateToString(renderMetadataCandidatesDialog(() => {}));
    expect(renderedFresh).toContain("Verified Candidate Title");
    expect(renderedFresh).toContain("rev 2");
    expect(renderedFresh).toContain("Unpaywall · oa_location");

    // Simulate concurrent edit advancing paper revision to 5 -> Apply must be blocked.
    libraryStore.update((s) => ({
      ...s,
      detailPaper: s.detailPaper ? { ...s.detailPaper, revision: 5 } : null,
    }));
    expect(await applySelectedMetadataCandidate()).toBe(false);
    expect(applyCalls).toHaveLength(0);
    const staleHtml = renderTemplateToString(renderMetadataCandidatesDialog(() => {}));
    expect(staleHtml).toContain("v2");
    expect(staleHtml).toContain("v5");

    // Restore matching revision -> apply succeeds with expectedRevision=2 and candidateToken.
    libraryStore.update((s) => ({
      ...s,
      detailPaper: s.detailPaper ? { ...s.detailPaper, revision: 2 } : null,
    }));
    expect(await applySelectedMetadataCandidate()).toBe(true);
    expect(applyCalls[0]).toMatchObject({
      selector: { id: "p-cand" },
      candidateToken: "tok-123",
      expectedRevision: 2,
    });

    // Reject all flow persists clearance via paper.update when needs_review metadata exists.
    openCandidatesDialog("p-cand");
    await loadMetadataCandidates("p-cand");
    expect(await rejectAllMetadataCandidates()).toBe(true);
    expect(rejectCalls[0]).toMatchObject({
      selector: { id: "p-cand" },
      expectedRevision: 2,
      extra: { needs_review_candidates: null, needs_review_reason: null },
    });
  });

  test("MergeDialog handles swap, card edit conflicts, cancel safety, and single-tx commit", async () => {
    const mergeRequests: Array<Record<string, unknown>> = [];
    const mkPaper = (id: string, title: string, rev: number, citeKey: string) => ({
      id,
      seq: 1,
      revision: rev,
      status: "ok",
      type: "article",
      title,
      abstract: "",
      year: 2024,
      venue: "ICML",
      venueShort: "ICML",
      citationKey: citeKey,
      rating: 0,
      flagged: false,
      private: false,
      readStatus: "unread",
      addedAt: 1,
      updatedAt: 1,
      creators: [{ family: "Turing", given: "Alan", role: "author" }],
      tags: [],
      collections: [],
      attachments: [],
      notes: [],
      hasFulltext: false,
    });

    const pKeep = mkPaper("p-keep", "Kept Paper Title", 3, "turing2024kept");
    const pSrc = mkPaper("p-src", "Source Paper Title", 4, "turing2024src");

    setOpClientForTests({
      paper: {
        get: async ({ selector }: PaperGetIn) => ("id" in selector && selector.id === "p-src" ? pSrc : pKeep),
        merge: async (req: PaperMergeIn) => {
          mergeRequests.push(req as unknown as Record<string, unknown>);
          return {
            keepId: req.keepId,
            sourceId: req.sourceId,
            dryRun: Boolean(req.dryRun),
            planToken: "plan-tok-xyz",
            conflicts: [
              {
                schemaId: "paper_card",
                path: "/summary",
                keep: {
                  op: "set",
                  value: "Kept card summary edit",
                  schemaVersion: 1,
                  updatedAt: 1700000000000,
                },
                source: {
                  op: "set",
                  value: "Source card summary edit",
                  schemaVersion: 1,
                  updatedAt: 1700000001000,
                },
              },
            ],
            reassignedNotes: 1,
            reassignedAnnotations: 2,
            reassignedAttachments: 1,
            reassignedExtractions: 0,
            removedSource: !req.dryRun,
          };
        },
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, trash: 0 }),
        list: async () => ({ data: [], total: 0 }),
        search: async () => ({ data: [], total: 0 }),
        related: async () => ({ data: [] }),
        duplicates: async () => ({ items: [] }),
      },
      extraction: { get: async () => ({ extracted: false, paperId: "p-keep", schemaId: "paper_card" }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ filters: [] }) },
    } as unknown as OpClient);

    openMergeDialog("p-keep", "p-src");
    await loadMergePreview("p-keep", "p-src");
    expect(mergeRequests[0]?.dryRun).toBe(true);
    expect(getMergeDialogState().conflicts).toHaveLength(1);

    // Unresolved card edit conflict disables confirm button & blocks confirmMergeTransaction.
    const unresolvedHtml = renderTemplateToString(renderMergeDialog(() => {}));
    expect(unresolvedHtml).toContain("turing2024kept");
    expect(unresolvedHtml).toContain("Card Edit Conflicts (1)");
    expect(await confirmMergeTransaction()).toBe(false);
    expect(mergeRequests.filter((r) => r.dryRun === false)).toHaveLength(0);

    // Canceling writes nothing (no dryRun=false calls).
    resetMergeDialogState();
    expect(mergeRequests.filter((r) => r.dryRun === false)).toHaveLength(0);

    // Re-open, swap, pick field + conflict resolution, and commit cleanly.
    openMergeDialog("p-keep", "p-src");
    await loadMergePreview("p-keep", "p-src");
    await swapMergePapers();
    expect(getMergeDialogState().keepId).toBe("p-src");
    expect(getMergeDialogState().sourceId).toBe("p-keep");

    getMergeDialogState().takeFromSource.add("title");
    resolveMergeEditConflict("paper_card", "/summary", "source");

    expect(await confirmMergeTransaction()).toBe(true);
    const commits = mergeRequests.filter((r) => r.dryRun === false);
    expect(commits).toHaveLength(1);
    expect(commits[0]).toMatchObject({
      dryRun: false,
      planToken: "plan-tok-xyz",
      keepId: "p-src",
      sourceId: "p-keep",
      takeFromSource: ["title"],
      extractionEditResolutions: [{ schemaId: "paper_card", path: "/summary", choice: "source" }],
    });
  });
});
