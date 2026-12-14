import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../api/client";
import { OpClientError, type OpClient, type PaperGetIn, type PaperMergeIn } from "../api/ops.gen";
import {
  setViewportWidth,
} from "./app";
import { closeCandidatesDialog, openCandidatesDialog } from "../features/import";
import { closeMergeDialog, openMergeDialog } from "../features/library";
import {
  addDiscoverResultToLibrary,
  discoverStore,
  loadDiscoverSources,
  saveDiscoverQueryAsSubscription,
  searchDiscover,
  setDiscoverFilters,
  setDiscoverInput,
  toggleDiscoverSource,
} from "../features/discover/state/discover";
import { libraryStore } from "../features/library/state/library";
import { settingsStore } from "../features/settings/state/settings";
import {
  loadSubscriptions,
  markAllFeedRead,
  subscriptionsStore,
  toggleFeedEntryRead,
  updateSubscription,
} from "../features/subscriptions/state/subscriptions";
import { renderDetailPane } from "../features/library/view/DetailPane";
import { renderDiscoverView } from "../features/discover/view/DiscoverView";
import {
  getCandidatesDialogState,
  loadMetadataCandidates,
  rejectAllMetadataCandidates,
  renderMetadataCandidatesDialog,
  resetCandidatesDialogState,
} from "../features/import/view/MetadataCandidatesDialog";
import {
  confirmMergeTransaction,
  getMergeDialogState,
  loadMergePreview,
  renderMergeDialog,
  resetMergeDialogState,
  swapMergePapers,
} from "../features/library/view/MergeDialog";
import { renderSubscriptionsTopbar, renderSubscriptionsView } from "../features/subscriptions/view/SubscriptionsView";
import { installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

describe("lit-html view templates", () => {
  test("regression: atomic merge token prevents silent drift, Escape resets dialog state, Reject All honors fetchedRevision, and Notes tab is editable", async () => {
    // 1. Confirming merge sends single atomic write with preview's planToken and surfaces planChanged drift.
    resetMergeDialogState();
    const dryCalls: number[] = [];
    setOpClientForTests({
      paper: {
        get: async ({ selector }: PaperGetIn) => ({
          id: "id" in selector ? selector.id : "p1",
          seq: 1,
          revision: 3,
          status: "ok",
          type: "article",
          title: "Title",
          abstract: "",
          year: 2024,
          venue: "NeurIPS",
          venueShort: "NeurIPS",
          citationKey: "cite_p",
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
        }),
        merge: async (req: PaperMergeIn) => {
          if (req.dryRun) {
            dryCalls.push(1);
            return {
              dryRun: true,
              planToken: "preview-tok-1",
              conflicts: [],
            };
          }
          expect(req.planToken).toBe("preview-tok-1");
          throw new OpClientError({
            code: "planChanged",
            message: "paper or conflicts changed",
            retryable: false,
          });
        },
        update: async (req: { expectedRevision?: number }) => {
          throw new Error(`unexpected update in part 1: ${String(req.expectedRevision)}`);
        },
        list: async () => ({ data: [], total: 0 }),
        duplicates: async () => ({ items: [] }),
        related: async () => ({ data: [] }),
      },
      extraction: { get: async () => ({ extracted: false, paperId: "p-keep", schemaId: "paper_card" }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ filters: [] }) },
    } as unknown as OpClient);

    await loadMergePreview("p-keep", "p-src");
    expect(dryCalls).toHaveLength(1);
    expect(await confirmMergeTransaction()).toBe(false);
    expect(dryCalls).toHaveLength(1); // Must NOT run a second dryRun to overwrite state.planToken.
    expect(getMergeDialogState().revisionStale).toBe(true);

    // 2. Escape (closeMergeDialog / closeCandidatesDialog) resets dialog state cleanly.
    resetMergeDialogState();
    resetCandidatesDialogState();
    let candFetchCount = 0;
    const updateRevs: Array<number | undefined> = [];
    let failNextUpdate = false;
    setOpClientForTests({
      paper: {
        get: async ({ selector }: PaperGetIn) => ({
          id: "id" in selector ? selector.id : "p1",
          seq: 1,
          revision: 2,
          status: "needs_review",
          type: "article",
          title: "Title",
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
        }),
        merge: async () => ({ dryRun: true, planToken: "tok-1", conflicts: [] }),
        list: async () => ({ data: [], total: 0 }),
        duplicates: async () => ({ items: [] }),
        related: async () => ({ data: [] }),
        update: async (req: { expectedRevision?: number }) => {
          updateRevs.push(req.expectedRevision);
          if (failNextUpdate) {
            throw new OpClientError({ code: "revisionConflict", message: "conflict", retryable: false });
          }
          return {} as never;
        },
      },
      metadata: {
        candidates: async () => {
          candFetchCount++;
          return {
            paperId: "p-cand",
            paperRevision: 2,
            sourcesAttempted: ["openalex"],
            candidates: [{ source: "openalex", title: "Cand 1", similarity: 0.8, candidateToken: "t1" }],
          };
        },
      },
      extraction: { get: async () => ({ extracted: false, paperId: "p-cand", schemaId: "paper_card" }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ filters: [] }) },
    } as unknown as OpClient);

    openMergeDialog("p-keep", "p-src");
    await loadMergePreview("p-keep", "p-src");
    await swapMergePapers();
    getMergeDialogState().takeFromSource.add("title");
    closeMergeDialog();
    openMergeDialog("p-keep", "p-src");
    renderMergeDialog(() => {});
    expect(getMergeDialogState().keepId).toBe("p-keep");
    expect(getMergeDialogState().takeFromSource.size).toBe(0);

    openCandidatesDialog("p-cand");
    await loadMetadataCandidates("p-cand");
    expect(candFetchCount).toBe(1);
    closeCandidatesDialog();
    openCandidatesDialog("p-cand");
    renderMetadataCandidatesDialog(() => {});
    await new Promise((r) => setTimeout(r, 10));
    expect(candFetchCount).toBe(2);

    // 3. Reject All refuses stale fetchedRevision & retains candidates when RPC fails.
    libraryStore.update((s) => ({
      ...s,
      detailPaper: {
        ...(s.detailPaper ?? ({
          seq: 1,
          status: "needs_review",
          type: "article",
          title: "Title",
          abstract: "",
          venue: "",
          venueShort: "",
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
        } as const)),
        id: "p-cand",
        revision: 5,
        extra: { needs_review_candidates: [{ title: "Rev 5 cand" }] },
      },
    }));
    expect(await rejectAllMetadataCandidates()).toBe(false);
    expect(updateRevs).toEqual([]);

    libraryStore.update((s) => ({
      ...s,
      detailPaper: s.detailPaper ? { ...s.detailPaper, revision: 2 } : null,
    }));
    failNextUpdate = true;
    expect(await rejectAllMetadataCandidates()).toBe(false);
    expect(getCandidatesDialogState().candidates).toHaveLength(1);

    // 4. DetailPane Notes tab exposes inline textarea & edit actions even without main PDF.
    setViewportWidth(1280);
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p-cand",
      detailTab: "notes",
      detailPaper: s.detailPaper
        ? {
            ...s.detailPaper,
            notes: [{ id: "n-1", bodyMd: "# Converted Note", revision: 1, createdAt: 1, updatedAt: 1 }],
            attachments: [
              {
                id: "att-md",
                role: "supplement",
                linkMode: "managed",
                path: "/tmp/notes.md",
                contentType: "text/markdown",
                sha256: "abcd1234",
                size: 15,
                state: "ok",
                addedAt: 1,
              },
            ],
            extra: { note_sources: { abcd1234: "n-1" } },
          }
        : null,
    }));
    const notesHtml = renderTemplateToString(renderDetailPane());
    expect(notesHtml).toContain("textarea");
    expect(notesHtml).toContain("From attachment:");
  });

  test("discover respects defaultEnabled, user toggles, filters, and adds results to library", async () => {
    discoverStore.update((s) => ({
      ...s,
      sources: [],
      selectedSources: [],
      keywords: "",
      author: "",
      yearFrom: "",
      yearTo: "",
      items: [],
      runs: [],
      error: null,
    }));
    let sourcePrefs: Record<string, boolean> = { arxiv: true, openalex: true, dblp: false };
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      discover: {
        list: async () => ({
          items: [
            { name: "arxiv", enabled: sourcePrefs.arxiv, defaultEnabled: true, endpointOrigin: "https://export.arxiv.org" },
            { name: "openalex", enabled: sourcePrefs.openalex, defaultEnabled: true, endpointOrigin: "https://api.openalex.org" },
            { name: "dblp", enabled: sourcePrefs.dblp, defaultEnabled: false, disabledReason: "disabled by default", endpointOrigin: "https://dblp.org" },
          ],
        }),
        search: async (input: unknown) => {
          calls.push({ op: "discover.search", input });
          return {
            data: [
              {
                type: "article",
                title: "Attention Is All You Need",
                year: 2017,
                venue: "NeurIPS",
                doi: "10.5555/3295222.3295349",
                openAccessPdfUrl: "https://arxiv.org/pdf/1706.03762",
                canDownloadPdf: true,
                creators: [{ family: "Vaswani", given: "Ashish", role: "author" }],
                sources: ["arxiv", "openalex"],
                inLibrary: false,
              },
              {
                type: "article",
                title: "Existing Title Match",
                sources: ["openalex"],
                inLibrary: false,
                libraryPaperId: "p-dup",
                matchReason: "title",
              },
            ],
            providers: [{ source: "arxiv", status: "ok", count: 2, durationMs: 42 }],
            total: 2,
          };
        },
      },
      approval: {
        list: async () => ({ items: [] }),
        grant: async (input: unknown) => {
          calls.push({ op: "approval.grant", input });
          return { policyRevision: 2 };
        },
      },
      setting: {
        get: async () => ({
          revision: "rev-disc-1",
          generation: 1,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: {},
        }),
        apply: async (input: { changes: Record<string, boolean> }) => {
          calls.push({ op: "setting.apply", input });
          for (const [k, v] of Object.entries(input.changes)) {
            const name = k.replace("discover.sources.", "");
            sourcePrefs[name] = v;
          }
          return {
            revision: "rev-disc-2",
            previousRevision: "rev-disc-1",
            generation: 2,
            results: {},
            warnings: [],
            restartRequired: false,
          };
        },
      },
      privacy: { get: async () => ({ defaultNetworkMode: "standard", effectiveMode: "standard", features: {} }) },
      service: { list: async () => ({ items: [] }) },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: { list: async () => ({ items: [] }) },
      paper: {
        create: async (input: unknown) => {
          calls.push({ op: "paper.create", input });
          return { id: "p-created-1", title: "Attention Is All You Need" };
        },
      },
    } as unknown as OpClient);

    settingsStore.update((s) => ({ ...s, configRevision: "rev-disc-1", unavailable: false, approvals: [] }));
    await loadDiscoverSources();
    expect(discoverStore.get().selectedSources).toEqual(["arxiv", "openalex"]);
    // Opt-in dblp CAN be toggled on and persisted; openalex can be turned off cleanly.
    await toggleDiscoverSource("dblp");
    await toggleDiscoverSource("openalex");
    expect(discoverStore.get().selectedSources).toEqual(["arxiv", "dblp"]);
    expect(
      calls.some(
        (c) =>
          c.op === "setting.apply" &&
          (c.input as { changes: Record<string, boolean> }).changes["discover.sources.dblp"] === true,
      ),
    ).toBe(true);

    // Unchecking all sources prevents search from running and sets a clear error message.
    await toggleDiscoverSource("arxiv");
    await toggleDiscoverSource("dblp");
    expect(discoverStore.get().selectedSources).toEqual([]);
    setDiscoverInput("attention");
    await searchDiscover(true);
    expect(calls.some((c) => c.op === "discover.search")).toBe(false);
    expect(discoverStore.get().error).toContain("Select at least one");

    // Re-enable arxiv only and search.
    await toggleDiscoverSource("arxiv");
    setDiscoverFilters({ author: "Vaswani", yearFrom: "2017", yearTo: "2020" });
    await searchDiscover(true);
    const searchCall = calls.find((c) => c.op === "discover.search");
    expect(searchCall?.input).toEqual({
      keywords: "attention",
      author: "Vaswani",
      yearFrom: 2017,
      yearTo: 2020,
      sources: ["arxiv"],
      page: { limit: 25, cursor: undefined },
    });

    const discHtml = renderTemplateToString(renderDiscoverView());
    expect(discHtml).toContain("Add to Library");
    expect(discHtml).toContain("Possible title match");
    expect(discHtml).toContain("Approve");
    expect(discHtml).toContain("https://export.arxiv.org");
    expect(discHtml).toContain("arXiv: 2");

    const addedId = await addDiscoverResultToLibrary(discoverStore.get().items[0]!);
    expect(addedId).toBe("p-created-1");
    expect(discoverStore.get().items[0]?.inLibrary).toBe(true);
    expect(discoverStore.get().items[0]?.libraryPaperId).toBe("p-created-1");
  });

  test("discover add-to-library imports by identifier when authors are missing and refreshes author-less creates", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      import: {
        identifier: async (input: unknown) => {
          calls.push({ op: "import.identifier", input });
          return { paper: { id: "p-imported-1" }, duplicate: false };
        },
      },
      paper: {
        create: async (input: unknown) => {
          calls.push({ op: "paper.create", input });
          return { id: "p-created-2" };
        },
        refresh: async (input: unknown) => {
          calls.push({ op: "paper.refresh", input });
          return { queuedCount: 1, jobs: [] };
        },
      },
    } as unknown as OpClient);

    const base = { type: "conference", title: "T", canDownloadPdf: false, sources: ["lacuna"], inLibrary: false };
    // arXiv ID, no authors: normal identifier pipeline, no create/refresh.
    discoverStore.update((s) => ({ ...s, items: [{ ...base, arxivId: "2302.01318" }], addingKeys: [] }));
    expect(await addDiscoverResultToLibrary(discoverStore.get().items[0]!)).toBe("p-imported-1");
    expect(calls.map((c) => c.op)).toEqual(["import.identifier"]);
    expect(calls[0]!.input).toEqual({ identifier: "2302.01318" });
    expect(discoverStore.get().items[0]?.libraryPaperId).toBe("p-imported-1");

    // DOI only (no arXiv ID) works the same.
    calls.length = 0;
    discoverStore.update((s) => ({ ...s, items: [{ ...base, title: "T2", doi: "10.18653/v1/2024.naacl-long.88" }], addingKeys: [] }));
    await addDiscoverResultToLibrary(discoverStore.get().items[0]!);
    expect(calls.map((c) => c.op)).toEqual(["import.identifier"]);
    expect(calls[0]!.input).toEqual({ identifier: "10.18653/v1/2024.naacl-long.88" });

    // import.identifier failing falls back to paper.create with the result's metadata.
    calls.length = 0;
    const failingClient = {
      import: { identifier: async () => { throw new Error("denied"); } },
      paper: {
        create: async (input: unknown) => { calls.push({ op: "paper.create", input }); return { id: "p-created-fb" }; },
        refresh: async (input: unknown) => { calls.push({ op: "paper.refresh", input }); return { queuedCount: 1, jobs: [] }; },
      },
    };
    setOpClientForTests(failingClient as unknown as OpClient);
    discoverStore.update((s) => ({ ...s, items: [{ ...base, title: "T-fb", arxivId: "2302.01318" }], addingKeys: [] }));
    expect(await addDiscoverResultToLibrary(discoverStore.get().items[0]!)).toBe("p-created-fb");
    expect((calls[0]!.input as { title: string }).title).toBe("T-fb");
    setOpClientForTests({
      import: { identifier: async (input: unknown) => { calls.push({ op: "import.identifier", input }); return { paper: { id: "p-imported-1" }, duplicate: false }; } },
      paper: {
        create: async (input: unknown) => { calls.push({ op: "paper.create", input }); return { id: "p-created-2" }; },
        refresh: async (input: unknown) => { calls.push({ op: "paper.refresh", input }); return { queuedCount: 1, jobs: [] }; },
      },
    } as unknown as OpClient);

    // OpenReview-only link: created from the result, then one metadata refresh queued.
    calls.length = 0;
    discoverStore.update((s) => ({
      ...s,
      items: [{ ...base, title: "T3", url: "https://openreview.net/forum?id=C9NEblP8vS" }],
      addingKeys: [],
    }));
    expect(await addDiscoverResultToLibrary(discoverStore.get().items[0]!)).toBe("p-created-2");
    expect(calls.map((c) => c.op)).toEqual(["paper.create", "paper.refresh"]);
    expect(calls[1]!.input).toEqual({ scope: { ids: ["p-created-2"] } });

    // Result with authors and an identifier keeps today's behaviour: plain paper.create.
    calls.length = 0;
    discoverStore.update((s) => ({
      ...s,
      items: [{ ...base, title: "T4", doi: "10.1/x", creators: [{ family: "Doe", given: "J", role: "author" }] }],
      addingKeys: [],
    }));
    await addDiscoverResultToLibrary(discoverStore.get().items[0]!);
    expect(calls.map((c) => c.op)).toEqual(["paper.create"]);
  });

  test("discover source list shows Lacuna Research as an unselected optional source", async () => {
    setOpClientForTests({
      discover: {
        list: async () => ({
          items: [
            { name: "arxiv", enabled: true, defaultEnabled: true, endpointOrigin: "https://export.arxiv.org" },
            { name: "lacuna", enabled: false, defaultEnabled: false, description: "Lacuna Research ML/AI papers", endpointOrigin: "https://lacuna.tiptreesystems.com/api/mcp" },
          ],
        }),
      },
      approval: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    await loadDiscoverSources();
    expect(discoverStore.get().selectedSources).toEqual(["arxiv"]);
    const html = renderTemplateToString(renderDiscoverView());
    expect(html).toContain("Lacuna Research");
  });

  test("alphaXiv source chip is disabled until the account is connected", async () => {
    const list = (auth: string, enabled: boolean) =>
      ({
        items: [
          { name: "arxiv", enabled: true, defaultEnabled: true, endpointOrigin: "https://export.arxiv.org" },
          { name: "alphaxiv", enabled, defaultEnabled: false, auth, canConnect: true, endpointOrigin: "https://api.alphaxiv.org" },
        ],
      }) as never;
    setOpClientForTests({
      discover: { list: async () => list("not_connected", false) },
      approval: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    await loadDiscoverSources();
    const chip = (html: string) => html.slice(html.lastIndexOf("<button", html.indexOf("<span>alphaXiv</span>")), html.indexOf("<span>alphaXiv</span>"));
    const off = renderTemplateToString(renderDiscoverView());
    expect(chip(off)).toContain("?disabled=true");
    expect(off).not.toContain("Coming soon");

    setOpClientForTests({
      discover: { list: async () => list("connected", true) },
      approval: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    await loadDiscoverSources();
    expect(discoverStore.get().selectedSources).toContain("alphaxiv");
    expect(chip(renderTemplateToString(renderDiscoverView()))).toContain("?disabled=false");
  });

  test("saving a discover query as a subscription leaves alphaXiv out", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      subscription: {
        create: async (input: unknown) => {
          calls.push({ op: "subscription.create", input });
          return {};
        },
        list: async () => ({ items: [] }),
      },
    } as unknown as OpClient);
    discoverStore.update((s) => ({ ...s, keywords: "speculative decoding", author: "", selectedSources: ["arxiv", "alphaxiv"] }));
    expect(await saveDiscoverQueryAsSubscription()).toBe(true);
    expect((calls[0]?.input as { sources: string[] }).sources).toEqual(["arxiv"]);

    calls.length = 0;
    discoverStore.update((s) => ({ ...s, selectedSources: ["alphaxiv"] }));
    expect(await saveDiscoverQueryAsSubscription()).toBe(false);
    expect(calls).toHaveLength(0);
    expect(discoverStore.get().error).toContain("alphaXiv");
  });

  test("a needs_user alphaXiv result reloads the source list so the account row asks to reconnect", async () => {
    let listCalls = 0;
    setOpClientForTests({
      discover: {
        search: async () => ({
          data: [],
          providers: [{ source: "alphaxiv", status: "error", count: 0, durationMs: 1, errorClass: "needs_user" }],
          total: 0,
        }),
        list: async () => {
          listCalls++;
          return { items: [{ name: "alphaxiv", enabled: false, defaultEnabled: false, auth: "expired", canConnect: true }] };
        },
      },
      approval: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    discoverStore.update((s) => ({ ...s, keywords: "x", selectedSources: ["alphaxiv"] }));
    await searchDiscover(true);
    await new Promise((r) => setTimeout(r, 0));
    expect(listCalls).toBe(1);
    expect(discoverStore.get().sources[0]?.auth).toBe("expired");
  });

  test("subscriptions manages unread read-state, subscription updates, and renders feed actions", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      subscription: {
        list: async () => ({
          items: [
            {
              id: "sub-1",
              name: "cs.LG",
              kind: "rss",
              feedUrl: "https://arxiv.org/rss/cs.LG",
              enabled: true,
              intervalMinutes: 1440,
              revision: 3,
              unreadCount: 2,
              createdAt: 1,
              updatedAt: 1,
            },
          ],
        }),
        update: async (input: unknown) => {
          calls.push({ op: "subscription.update", input });
          return { subscription: { id: "sub-1", revision: 4 } };
        },
      },
      feed: {
        list: async (input: unknown) => {
          calls.push({ op: "feed.list", input });
          return {
            data: [
              {
                id: "fe-1",
                subscriptionId: "sub-1",
                externalId: "ext-1",
                title: "Test Feed Entry",
                authors: ["Alice Smith"],
                year: 2025,
                readAt: 1700000000001,
                fetchedAt: 1700000000000,
              },
            ],
          };
        },
        update: async (input: unknown) => {
          calls.push({ op: "feed.update", input });
          return { updated: 1, read: true };
        },
      },
      approval: {
        list: async () => ({ items: [] }),
        grant: async (input: unknown) => {
          calls.push({ op: "approval.grant", input });
          return { policyRevision: 2 };
        },
      },
    } as unknown as OpClient);

    subscriptionsStore.update((s) => ({ ...s, selectedId: null, unreadOnly: false }));
    settingsStore.update((s) => ({ ...s, approvals: [] }));
    await loadSubscriptions();

    await toggleFeedEntryRead("fe-1", true);
    expect(calls.some((c) => c.op === "feed.update" && Array.isArray((c.input as { ids?: string[] }).ids))).toBe(true);

    // Even when loaded page-1 entries are already read (unread on later page), "Mark all read" renders and hits server query via subscriptionId.
    await markAllFeedRead();
    expect(
      calls.some(
        (c) =>
          c.op === "feed.update" &&
          (c.input as { subscriptionId?: string; read?: boolean }).subscriptionId === "sub-1" &&
          (c.input as { read?: boolean }).read === true,
      ),
    ).toBe(true);

    const subsTopbarHtml = renderTemplateToString(renderSubscriptionsTopbar(() => {}));
    expect(subsTopbarHtml).toContain("Mark all read");
    const allEntriesHtml = renderTemplateToString(renderSubscriptionsView(() => {}));
    expect(allEntriesHtml).toContain("https://arxiv.org");
    expect(allEntriesHtml).toContain('tabindex="0"');
    expect(allEntriesHtml).toContain("aria-expanded=false");

    // When a specific subscription is selected, markAllFeedRead sends subscriptionId.
    subscriptionsStore.update((s) => ({ ...s, selectedId: "sub-1" }));
    await markAllFeedRead();

    await updateSubscription({ id: "sub-1", expectedRevision: 3, enabled: false });
    expect(
      calls.some(
        (c) =>
          c.op === "subscription.update" &&
          (c.input as { expectedRevision?: number }).expectedRevision === 3,
      ),
    ).toBe(true);

    const subsHtml = renderTemplateToString(renderSubscriptionsView(() => {}));
    expect(subsHtml).toContain("Mark unread");
    expect(subsHtml).toContain("Add to Library");
    expect(subsHtml).toContain("Pause");
  });
});
