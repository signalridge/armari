import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { getOpClient, setOpClientForTests } from "../api/client";
import type { OpClient, PaperGetOut } from "../api/ops.gen";
import { appStore } from "./app";
import { graphStore } from "../features/graph/state/graph";
import { jobsStore } from "../features/jobs/state/jobs";
import { libraryStore } from "../features/library/state/library";
import { subscriptionsStore } from "../features/subscriptions/state/subscriptions";
import { setActiveCatalogLocale } from "../i18n/localeState";
import { renderCommandPalette, resetCmdkState } from "./CommandPalette";
import { renderDetailPane } from "../features/library/view/DetailPane";
import { graphStatusSummary } from "../features/graph/view/GraphTopbar";
import { renderGraphView } from "../features/graph/view/GraphView";
import { truncateVisualUnits } from "../features/graph/view/text";
import { renderJobsView } from "../features/jobs/view/JobsView";
import { renderLibraryView } from "../features/library/view/LibraryView";
import { closeMergeDialog, getMergeDialogState, openMergeDialog, renderMergeDialog, resetMergeDialogState } from "../features/library/view/MergeDialog";
import { renderSettingsView } from "../features/settings/view/SettingsView";
import { renderSubscriptionsTopbar, renderSubscriptionsView } from "../features/subscriptions/view/SubscriptionsView";
import { settingsStore } from "../features/settings/state/settings";
import { renderAnnotationList } from "../features/reader/view/AnnotationList";
import { annotationsStore } from "../features/reader/view/annotationsState";
import { readerStore } from "../features/reader/view/readerState";

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToText(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

describe("GraphView, SubscriptionsView, and JobsView templates", () => {
  const initialApp = appStore.get();
  const initialGraph = graphStore.get();
  const initialJobs = jobsStore.get();
  const initialLib = libraryStore.get();
  const initialSubs = subscriptionsStore.get();

  afterEach(() => {
    appStore.set(initialApp);
    graphStore.set(initialGraph);
    jobsStore.set(initialJobs);
    libraryStore.set(initialLib);
    subscriptionsStore.set(initialSubs);
    setActiveCatalogLocale("en");
  });

  test("GraphView mounts the map host and shows the inline zero-edge hint when edges=0", () => {
    graphStore.update((s) => ({
      ...s,
      seedNodeIds: ["paper:p1"],
      nodes: [
        {
          id: "paper:p1",
          paperId: "p1",
          inLibrary: true,
          title: "Attention Is All You Need",
          authors: ["Ashish Vaswani"],
          year: 2017,
          inDegree: 0,
          outDegree: 0,
        },
      ],
      edges: [],
      viewMode: "map",
      includeUnmatchedRefs: false,
    }));

    const htmlStr = renderTemplateToText(renderGraphView());
    expect(htmlStr).toContain("graph-canvas-stage");
    expect(htmlStr).toContain("graph-isolated-hint");
    expect(htmlStr).toContain("No cached citation edges yet");
    expect(htmlStr).toContain("graph-map");
    expect(htmlStr).toContain("Attention Is All You Need");
  });

  test("SubscriptionsView disables Unread only and Refresh All when there are 0 subscriptions", () => {
    setActiveCatalogLocale("de");
    subscriptionsStore.update((s) => ({
      ...s,
      subscriptions: [],
      feedEntries: [],
      unreadOnly: false,
      refreshing: false,
    }));

    const htmlStr = renderTemplateToText(renderSubscriptionsTopbar(() => {}));
    const headerHtml = htmlStr.split("</header>")[0] ?? "";
    // Both 'Nur ungelesene' and 'Alle aktualisieren' are disabled, while 'Neues Abonnement' stays enabled.
    const buttons = headerHtml.split("<button").slice(1);
    const unreadBtn = buttons.find((b) => b.includes("Nur ungelesene")) ?? "";
    const refreshBtn = buttons.find((b) => b.includes("Alle aktualisieren")) ?? "";
    const addBtn = buttons.find((b) => b.includes("Neues Abonnement")) ?? "";
    expect(unreadBtn).toContain("?disabled=true");
    expect(refreshBtn).toContain("?disabled=true");
    expect(addBtn).not.toContain("?disabled=true");
  });

  test("JobsView uses CountBadge on filter chips and collapses skipped-not-configured rows with Configure CTA and no Retry", () => {
    const now = Date.now();
    jobsStore.update((s) => ({
      ...s,
      stats: {
        total: 43,
        running: 0,
        queued: 0,
        failed: 0,
        skipped: 41,
        done: 2,
        canceled: 0,
        paused: false,
      },
      items: [
        {
          id: "job-1",
          kind: "embed",
          status: "skipped",
          priority: 0,
          attempts: 1,
          error: "embedding service not configured",
          createdAt: now - 5000,
        },
        {
          id: "job-2",
          kind: "embed",
          status: "skipped",
          priority: 0,
          attempts: 1,
          error: "embedding service not configured",
          createdAt: now - 3000,
        },
        {
          id: "job-3",
          kind: "parse.builtin",
          status: "done",
          priority: 0,
          attempts: 1,
          createdAt: now - 1000,
        },
      ],
    }));

    const htmlStr = renderTemplateToText(renderJobsView());
    // Filter chips render CountBadge instead of "(43)" text
    expect(htmlStr).toContain('data-ui="count-badge"');
    expect(htmlStr).not.toContain("All (43)");
    // Two identical skipped-not-configured jobs collapse into one grouped row with count 2 + Configure button and no Retry
    expect(htmlStr.split("job-summary-row").length - 1).toBe(1);
    expect(htmlStr).toContain("Configure");
    expect(htmlStr).not.toContain(">Retry<");
    expect(htmlStr).not.toContain("#job-3");
  });

  test("JobsView always prefers real paper title over stale bare arXiv stem and falls back to ID only when untitled", () => {
    const basePaper = {
      seq: 1,
      revision: 1,
      status: "ok",
      type: "article",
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
      hasPdf: true,
    };
    libraryStore.update((s) => ({
      ...s,
      items: [{ ...basePaper, id: "p-vit", title: "2010.11929", arxivId: "2010.11929" }],
    }));
    jobsStore.update((s) => ({
      ...s,
      papersById: {
        "p-vit": {
          ...basePaper,
          id: "p-vit",
          title: "An Image Is Worth 16x16 Words: Transformers for Image Recognition at Scale",
          arxivId: "2010.11929",
        },
        "p-untitled": {
          ...basePaper,
          id: "p-untitled",
          title: "1910.10683",
          arxivId: "1910.10683",
        },
      },
      items: [
        { id: "j1", kind: "chunk", paperId: "p-vit", status: "done", priority: 0, attempts: 1, createdAt: 10 },
        { id: "j2", kind: "chunk", paperId: "p-untitled", status: "done", priority: 0, attempts: 1, createdAt: 11 },
      ],
    }));

    const htmlStr = renderTemplateToText(renderJobsView());
    expect(htmlStr).toContain("An Image Is Worth 16x16 Words");
    expect(htmlStr).toContain("arXiv:1910.10683");
  });

  test("JobsView groups wrapped modelstore privacy skips with Configure button and hides raw URL trace", () => {
    jobsStore.update((s) => ({
      ...s,
      items: [
        {
          id: "j-dl-1",
          kind: "embed",
          status: "skipped",
          priority: 0,
          attempts: 1,
          error:
            'modelstore: download unavailable: request model.safetensors: Get "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/73908c/model.safetensors": privacy: network mode is offline (kind=model_download, host=huggingface.co)',
          createdAt: 100,
        },
      ],
    }));

    const htmlStr = renderTemplateToText(renderJobsView());
    expect(htmlStr).toContain("Blocked by privacy or network mode");
    expect(htmlStr).toContain("Configure");
    expect(htmlStr).not.toContain("https://huggingface.co/");
  });

  test("LibraryView distinguishes Abstract vs Note search hits, preserves <mark> highlights and PDF .s-file provenance, and avoids duplicate reset search RPCs", async () => {
    appStore.update((s) => ({ ...s, headless: false, canExposePaths: true }));
    const mainPdf = {
      attachmentId: "att-1",
      filename: "1706.03762.pdf",
      path: "/tmp/lib/1706.03762.pdf",
      sha256: "bdfaa68d89800000",
      state: "ok",
      linkMode: "managed",
    };

    // 1. Abstract hit in By Paper mode (attachment_id = NULL -> locator undefined):
    // must render Abstract badge (not Notes), preserve <mark class="hit"> + *sqrt(d_k)*, and show PDF .s-file!
    libraryStore.update((s) => ({
      ...s,
      allTotal: 10,
      selection: { kind: "bucket", bucket: "all" },
      query: "dot-product",
      searchWarnings: [{ code: "semanticUnavailable", details: { reason: "语义检索已禁用" } }],
      searchGrouping: "paper",
      searchTotal: 1,
      searchHits: [
        {
          paperId: "p1",
          citationKey: "vaswani2017attention",
          title: "Attention Is All You Need",
          authors: ["Ashish Vaswani"],
          year: 2017,
          venue: "NeurIPS 2017",
          score: 0.95,
          file: mainPdf,
          snippets: [
            {
              hitId: "chunk:1",
              chunkId: 1,
              text: "Scaled dot-product attention divides by *sqrt(d_k)*.",
              highlights: [[7, 18]],
            },
          ],
        },
      ],
    }));
    const paperAbsHtml = renderTemplateToText(renderLibraryView());
    expect(paperAbsHtml).toContain(">Abstract<");
    expect(paperAbsHtml).not.toContain(">Notes<");
    expect(paperAbsHtml).toContain('<mark class="hit">dot-product</mark>');
    expect(paperAbsHtml).toContain("*sqrt(d_k)*");
    expect(paperAbsHtml).toContain("1706.03762.pdf");
    // Clamped degraded-search badge in .subbar must carry .ui-badge-truncate / .ui-truncate
    expect(paperAbsHtml).toContain("ui-badge ui-badge-warn ui-badge-truncate");

    // 2. Abstract hit in By Passage mode: renders Abstract badge, <mark> highlight, and fallback main PDF .s-file
    libraryStore.update((s) => ({
      ...s,
      searchGrouping: "passage",
      searchTotal: 200,
      passageHits: [
        {
          hitId: "chunk:1",
          chunkId: 1,
          paperId: "p1",
          citationKey: "vaswani2017attention",
          title: "Attention Is All You Need",
          section: "",
          text: "Scaled dot-product attention divides by *sqrt(d_k)*.",
          score: 0.95,
          file: mainPdf,
          locator: undefined,
        },
      ],
    }));
    const passageAbsHtml = renderTemplateToText(renderLibraryView());
    expect(passageAbsHtml).toContain("200 passages");
    expect(passageAbsHtml).toContain(">Abstract<");
    expect(passageAbsHtml).not.toContain(">Notes<");
    expect(passageAbsHtml).toContain('<mark class="hit">dot-product</mark>');
    expect(passageAbsHtml).toContain("1706.03762.pdf");

    // 3. Explicit Note hit (kind = 'note') in By Passage mode: renders Notes badge without fake 'p. 1'
    libraryStore.update((s) => ({
      ...s,
      passageHits: [
        {
          hitId: "chunk:2",
          chunkId: 2,
          paperId: "p1",
          title: "Attention Is All You Need",
          text: "## Transformer Architecture Notes\n- Scaled dot-product attention",
          score: 0.9,
          file: mainPdf,
          locator: undefined,
          ...({ kind: "note" } as Record<string, unknown>),
        },
      ],
    }));
    const passageNoteHtml = renderTemplateToText(renderLibraryView());
    expect(passageNoteHtml).toContain(">Notes<");
    expect(passageNoteHtml).not.toContain("Passage · p. 1");
    expect(passageNoteHtml).not.toContain("/tmp/lib/1706.03762.pdf");

    // 4. Empty search in All Papers vs scoped bucket: scoped reset dispatches paper.search ONCE
    libraryStore.update((s) => ({
      ...s,
      query: "nonexistent-term",
      searchGrouping: "paper",
      searchTotal: 0,
      passageHits: [],
      searchHits: [],
    }));
    const emptyAllHtml = renderTemplateToText(renderLibraryView());
    expect(emptyAllHtml).not.toContain("Clear filters (search all 10 papers)");
    expect(emptyAllHtml).toContain("Clear search");

    let searchRpcCalls = 0;
    const prevClient = getOpClient();
    setOpClientForTests({
      paper: {
        search: async () => {
          searchRpcCalls += 1;
          return { data: [], total: 0 };
        },
        list: async () => ({ items: [], total: 10 }),
      },
      collection: { list: async () => ({ items: [] }) },
      tag: { list: async () => ({ items: [] }) },
      smartFilter: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    try {
      libraryStore.update((s) => ({
        ...s,
        selection: { kind: "bucket", bucket: "unread" },
        query: "nonexistent-term",
        searchTotal: 0,
        searchHits: [],
      }));
      const scopedTpl = renderLibraryView();
      const findClickHandlers = (node: unknown, out: Array<() => void> = []): Array<() => void> => {
        if (!node || typeof node !== "object") return out;
        if (Array.isArray(node)) {
          node.forEach((n) => findClickHandlers(n, out));
          return out;
        }
        const maybe = node as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
        if (Array.isArray(maybe.strings) && Array.isArray(maybe.values)) {
          maybe.strings.forEach((str, i) => {
            const v = maybe.values?.[i];
            if (typeof v === "function" && str.trimEnd().endsWith("@click=")) {
              out.push(v as () => void);
            } else {
              findClickHandlers(v, out);
            }
          });
        }
        return out;
      };
      const handlers = findClickHandlers(scopedTpl);
      const resetClick = handlers[handlers.length - 1];
      expect(typeof resetClick).toBe("function");
      resetClick!();
      await new Promise((r) => setTimeout(r, 20));
      expect(searchRpcCalls).toBe(1);
    } finally {
      setOpClientForTests(prevClient);
    }
  });

  test("SettingsView Data Flows and Service badges follow real config/privacy rules across offline, no_upstream, and online modes", () => {
    const prevSettings = settingsStore.get();
    try {
      // Case A: offline mode — builtin/loopback embedding is Active, upstream flows are Offline, disabled services have no locality pill
      settingsStore.update((s) => ({
        ...s,
        configRevision: "rev-1",
        privacy: {
          defaultNetworkMode: "offline",
          libraryNetworkMode: "offline",
          effectiveMode: "offline",
          features: {
            scrapeIdentifier: true,
            scrapeTitle: true,
            downloadPdf: true,
            layoutParse: true,
            embedding: true,
            extract: true,
            updateCheck: true,
          },
        },
        services: [
          { name: "llm", kind: "llm", provider: "none", enabled: false, loopback: false },
          {
            name: "anthropic",
            kind: "llm",
            provider: "anthropic",
            baseUrl: "https://api.anthropic.com",
            enabled: false,
            loopback: false,
          },
          {
            name: "embedding",
            kind: "embedding",
            provider: "builtin",
            model: "minishlab/potion-multilingual-128M",
            enabled: true,
            loopback: true,
          },
          { name: "grobid", kind: "parser", provider: "grobid", baseUrl: "http://127.0.0.1:8070", enabled: false, loopback: true },
        ],
        serviceStatuses: [
          {
            service: "embedding",
            url: "",
            available: false,
            loopback: true,
            confirmed: true,
            enabled: true,
            checked_at: 1,
            generation: 1,
            error:
              "modelstore: verification failed: cache path is not a regular directory: /Users/alice/Library/Application Support/armari/models",
          },
          {
            service: "anthropic",
            url: "https://api.anthropic.com",
            available: false,
            loopback: false,
            confirmed: false,
            enabled: false,
            checked_at: 1,
            generation: 1,
          },
        ],
        secrets: [{ slot: "openai_api_key", service: "openai", backend: "memory", status: "unconfigured" }],
      }));

      const privOfflineHtml = renderTemplateToText(
        renderSettingsView({ name: "settings", section: "privacy" }, []),
      );
      // Built-in embedding is allowed in offline mode -> Active, while disabled parser/LLM are Disabled!
      expect(privOfflineHtml).toContain("Embedding computation</td>");
      expect(privOfflineHtml).toContain(">Active<");

      const svcHtml = renderTemplateToText(
        renderSettingsView({ name: "settings", section: "parsers" }, []),
      );
      expect(svcHtml).not.toContain("Disabled · Local loopback");
      expect(svcHtml).not.toContain("Non-loopback");
      expect(svcHtml).not.toContain("modelstore:");
      expect(svcHtml).not.toContain("/Users/");
      expect(svcHtml).toContain("ui-badge ui-badge-warn ui-badge-truncate");

      // Case B: no_upstream mode with all parsers/LLM/embeddings disabled -> zero Active or Controlled in config rows!
      settingsStore.update((s) => ({
        ...s,
        privacy: {
          ...s.privacy!,
          defaultNetworkMode: "no_upstream",
          libraryNetworkMode: "no_upstream",
          effectiveMode: "no_upstream",
        },
        services: [
          { name: "llm", kind: "llm", provider: "none", enabled: false, loopback: false },
          {
            name: "anthropic",
            kind: "llm",
            provider: "anthropic",
            baseUrl: "https://api.anthropic.com",
            enabled: false,
            loopback: false,
          },
          { name: "embedding", kind: "embedding", provider: "openai", baseUrl: "https://api.openai.com/v1", enabled: true, loopback: false },
          { name: "grobid", kind: "parser", provider: "grobid", baseUrl: "http://127.0.0.1:8070", enabled: false, loopback: true },
        ],
      }));
      const privNoUpHtml = renderTemplateToText(
        renderSettingsView({ name: "settings", section: "privacy" }, []),
      );
      expect(privNoUpHtml).not.toContain(">Active<");
      expect(privNoUpHtml).not.toContain("Controlled in config");

      const secHtml = renderTemplateToText(
        renderSettingsView({ name: "settings", section: "secrets" }, []),
      );
      expect(secHtml).toContain("?disabled=true");
    } finally {
      settingsStore.set(prevSettings);
    }
  });

  test("GraphView pluralizes 1 node and strips trailing middle-dot on truncation; DetailPane, MergeDialog, and CommandPalette deduplicate venue years", async () => {
    graphStore.update((s) => ({
      ...s,
      seedNodeIds: ["paper:p1"],
      nodes: [
        {
          id: "paper:p1",
          paperId: "p1",
          citationKey: "he2016cv",
          venue: "International Conference on Learning Representations",
          inLibrary: true,
          title: "LoRA: Low-Rank Adaptation of Large Language Models",
          authors: ["Edward Hu"],
          year: 2022,
          inDegree: 0,
          outDegree: 0,
        },
      ],
      edges: [],
    }));

    const statusSummary = graphStatusSummary();
    expect(statusSummary).toContain("1 node · 0 edges");
    expect(statusSummary).not.toContain("1 nodes");
    const gHtml = renderTemplateToText(renderGraphView());
    expect(gHtml).not.toContain("..");
    expect(gHtml).not.toContain("·…");
    expect(truncateVisualUnits("he2016cv · Internatio… · In library", 26)).toBe("he2016cv · Internatio…");

    // DetailPane Related Papers & MergeDialog side cards deduplicate 'NeurIPS 2022' + year 2022
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p1",
      detailTab: "refs",
      detailLoading: false,
      detailPaper: {
        id: "p1",
        seq: 1,
        citationKey: "wei2022chain",
        title: "Chain-Of-Thought Prompting",
        type: "article",
        venue: "NeurIPS 2022",
        venueShort: "",
        year: 2022,
        status: "ok",
        readStatus: "unread",
        rating: 0,
        flagged: false,
        private: false,
        creators: [],
        tags: [],
        collections: [],
        attachments: [],
        notes: [],
        fieldSources: {},
        revision: 1,
        addedAt: 1,
        updatedAt: 1,
      } as unknown as PaperGetOut,
      detailRelated: [
        {
          paperId: "p2",
          citationKey: "hu2022lora",
          title: "LoRA",
          authors: ["Edward Hu"],
          venue: "NeurIPS 2022",
          year: 2022,
          score: 0.85,
          citationRelation: "none",
        },
      ],
    }));
    const detailHtml = renderTemplateToText(renderDetailPane());
    expect(detailHtml).toContain("NeurIPS 2022");
    expect(detailHtml).not.toContain("NeurIPS 2022 · 2022");

    try {
      openMergeDialog("p1", "p2");
      const ms = getMergeDialogState();
      ms.keepId = "p1";
      ms.sourceId = "p2";
      ms.loadedPairKey = "p1:p2";
      ms.keepPaper = {
        ...(libraryStore.get().detailPaper as PaperGetOut),
        id: "p1",
        venue: "NeurIPS 2022",
        year: 2022,
      };
      ms.sourcePaper = {
        ...(libraryStore.get().detailPaper as PaperGetOut),
        id: "p2",
        venue: "ICML 2023",
        year: 2023,
      };
      const mergeHtml = renderTemplateToText(renderMergeDialog(() => {}));
      expect(mergeHtml).toContain("NeurIPS 2022");
      expect(mergeHtml).toContain("ICML 2023");
      expect(mergeHtml).not.toContain("NeurIPS 2022 · 2022");
      expect(mergeHtml).not.toContain("ICML 2023 · 2023");

      // CommandPalette paper group subtitle deduplicates venue year
      const prevCmdkClient = getOpClient();
      setOpClientForTests({
        passage: { search: async () => ({ data: [], totalCandidates: 0, totalTokens: 0 }) },
        paper: {
          search: async () => ({
            data: [
              {
                paperId: "p1",
                citationKey: "wei2022chain",
                title: "Chain-Of-Thought Prompting",
                authors: ["Jason Wei"],
                venue: "NeurIPS 2022",
                year: 2022,
                score: 0.9,
              },
            ],
            total: 1,
          }),
        },
      } as unknown as OpClient);
      try {
        appStore.update((s) => ({ ...s, cmdkOpen: true }));
        const cmdkInit = renderCommandPalette([], () => {});
        const findInputHandler = (node: unknown): ((e: InputEvent) => void) | null => {
          if (!node || typeof node !== "object") return null;
          if (Array.isArray(node)) {
            for (const n of node) {
              const found = findInputHandler(n);
              if (found) return found;
            }
            return null;
          }
          const maybe = node as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
          if (Array.isArray(maybe.strings) && Array.isArray(maybe.values)) {
            for (let i = 0; i < maybe.strings.length; i++) {
              const v = maybe.values[i];
              if (typeof v === "function" && (maybe.strings[i] ?? "").trimEnd().endsWith("@input=")) {
                return v as (e: InputEvent) => void;
              }
              const nested = findInputHandler(v);
              if (nested) return nested;
            }
          }
          return null;
        };
        const onInput = findInputHandler(cmdkInit);
        expect(typeof onInput).toBe("function");
        onInput!({ target: { value: "chain" } } as unknown as InputEvent);
        await new Promise((r) => setTimeout(r, 140));
        const cmdkHtml = renderTemplateToText(renderCommandPalette([], () => {}));
        expect(cmdkHtml).toContain("NeurIPS 2022 · wei2022chain");
        expect(cmdkHtml).not.toContain("NeurIPS 2022 · 2022");
      } finally {
        setOpClientForTests(prevCmdkClient);
      }
    } finally {
      closeMergeDialog();
      resetMergeDialogState();
      resetCmdkState();
    }

    const prevReader = readerStore.get();
    const prevAnn = annotationsStore.get();
    try {
      readerStore.update((s) => ({
        ...s,
        tabs: [
          {
            id: "t1",
            paperId: "p1",
            attachmentId: "att-1",
            title: "Paper",
            citationKey: null,
            url: "armari-pdf://localhost/att-1",
            sha256: "abc",
          },
        ],
        activeTabId: "t1",
      }));
      annotationsStore.update((s) => ({
        ...s,
        annotationsByAttachment: {
          "att-1": [
            {
              id: "ann-note-1",
              attachmentId: "att-1",
              type: "note",
              color: "key",
              pageIndex: 3,
              pageLabel: null,
              rects: [[100, 100, 120, 120]],
              sortIndex: "00003|00100|00100",
              text: "",
              comment: "Pin note comment",
              revision: 1,
              createdAt: 1,
              updatedAt: 1,
            },
          ],
        },
      }));
      const annHtml = renderTemplateToText(
        renderAnnotationList({ onSelectAnnotation: () => {}, onChanged: () => {} }),
      );
      expect(annHtml).toContain("Pin note comment");
      expect(annHtml).not.toContain("(No extracted text)");
    } finally {
      readerStore.set(prevReader);
      annotationsStore.set(prevAnn);
    }
  });
});
