import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import { appStore, closeDetailDrawer, openDetailDrawer, setViewportWidth } from "./app";
import {
  addGraphNodeToLibrary,
  approveGraphProvider,
  findGraphPaths,
  graphStore,
  loadGraph,
  openGraphExpandPanel,
  previewGraphExpansion,
  runGraphExpansion,
  setGraphPathsInput,
  setGraphViewMode,
} from "../features/graph/state/graph";
import { libraryStore } from "../features/library/state";
import { settingsStore } from "../features/settings/state/settings";
import { renderGraphTopbar } from "../features/graph/view/GraphTopbar";
import { renderGraphView } from "../features/graph/view/GraphView";
import { renderSettingsView } from "../features/settings/view/SettingsView";
import { installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

describe("lit-html view templates", () => {
  test("citation graph renders SVG canvas/list, neighbors, paths, approval-gated expand, and responsive drawer", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      graph: {
        get: async (input: unknown) => {
          calls.push({ op: "graph.get", input });
          return {
            seedNodeIds: ["paper:p1"],
            nodes: [
              {
                id: "paper:p1",
                paperId: "p1",
                inLibrary: true,
                citationKey: "bahri2022scarf",
                title: "SCARF: Contrastive Tabular Learning",
                authors: ["Dara Bahri"],
                year: 2022,
                venue: "ICLR",
                inDegree: 1,
                outDegree: 1,
              },
              {
                id: "doi:10.1234/ext",
                inLibrary: false,
                title: "External Cited Foundation Paper",
                authors: ["Jane Doe"],
                year: 2020,
                doi: "10.1234/ext",
                inDegree: 1,
                outDegree: 0,
              },
            ],
            edges: [
              {
                citingId: "paper:p1",
                citedId: "doi:10.1234/ext",
                sources: ["openalex"],
                isInfluential: true,
              },
            ],
            scope: "all",
          };
        },
        neighbors: async () => ({
          seed: { id: "paper:p1", inLibrary: true, title: "SCARF", inDegree: 1, outDegree: 1 },
          data: [
            {
              node: {
                id: "doi:10.1234/ext",
                inLibrary: false,
                title: "External Cited Foundation Paper",
                inDegree: 1,
                outDegree: 0,
              },
              direction: "outgoing",
              sources: ["openalex"],
              isInfluential: true,
            },
          ],
          scope: "all",
        }),
        context: async () => ({
          paperId: "p1",
          items: [
            {
              citingNodeId: "paper:p1",
              citedNodeId: "doi:10.1234/ext",
              citedTitle: "External Cited Foundation Paper",
              direction: "outgoing",
              sources: ["s2"],
              contexts: ["Building on prior contrastive work <script>alert(1)</script>."],
              isInfluential: true,
            },
          ],
          scope: "all",
        }),
        paths: async (input: unknown) => {
          calls.push({ op: "graph.paths", input });
          return {
            fromNodeId: "paper:p1",
            toNodeId: "paper:p2",
            directed: true,
            maxHops: 4,
            scope: "all",
            found: true,
            nodes: [
              { id: "paper:p1", inLibrary: true, title: "SCARF", inDegree: 0, outDegree: 1 },
              { id: "paper:p2", inLibrary: true, title: "Target Paper", inDegree: 1, outDegree: 0 },
            ],
            paths: [{ nodeIds: ["paper:p1", "paper:p2"], edges: [], length: 1 }],
          };
        },
        expand: async (input: unknown) => {
          calls.push({ op: "graph.expand", input });
          const dry = (input as { dryRun?: boolean }).dryRun;
          return {
            paperIds: ["p1"],
            cacheHit: Boolean(dry),
            dryRun: Boolean(dry),
            changes: dry ? [{ kind: "expand", target: "p1", detail: "cache hit for doi:10.1" }] : undefined,
          };
        },
      },
      approval: {
        list: async () => ({
          items: [{ id: "appr-1", libraryId: "default", purpose: "graph", normalizedOrigin: "https://api.semanticscholar.org", createdAt: 1 }],
          policyRevision: 1,
        }),
        grant: async (input: unknown) => {
          calls.push({ op: "approval.grant", input });
          return { policyRevision: 2 };
        },
      },
      privacy: {
        get: async () => ({
          defaultNetworkMode: "identifiers_only",
          effectiveMode: "identifiers_only",
          features: { scrapeIdentifier: true, scrapeTitle: false, downloadPdf: false, layoutParse: true, embedding: true, extract: false, updateCheck: false },
        }),
      },
      paper: {
        create: async (input: unknown) => {
          calls.push({ op: "paper.create", input });
          return { id: "p-new-ext" };
        },
      },
    } as unknown as OpClient);

    setViewportWidth(1280);
    await loadGraph("p1");
    expect(graphStore.get().nodes).toHaveLength(2);
    expect(graphStore.get().neighbors.items).toHaveLength(1);
    expect(graphStore.get().contexts.items).toHaveLength(1);

    const canvasHtml = renderTemplateToString(renderGraphView());
    expect(canvasHtml).toContain("graph-map");
    expect(canvasHtml).toContain("graph-legend");
    expect(canvasHtml).toContain("SCARF");
    expect(canvasHtml).toContain("External Cited Foundation Paper");

    setGraphViewMode("list");
    const listHtml = renderTemplateToString(renderGraphView());
    expect(listHtml).toContain('role="listbox"');

    setGraphPathsInput({ fromPaperId: "p1", toPaperId: "p2", maxHops: 4 });
    await findGraphPaths();
    expect(graphStore.get().paths.found).toBe(true);

    await openGraphExpandPanel();
    await approveGraphProvider("openalex");
    expect(
      calls.some(
        (c) =>
          c.op === "approval.grant" &&
          (c.input as { purpose?: string; targetUrl?: string }).purpose === "graph" &&
          (c.input as { targetUrl?: string }).targetUrl === "https://api.openalex.org",
      ),
    ).toBe(true);

    await previewGraphExpansion();
    expect(graphStore.get().expand.dryRunResult?.dryRun).toBe(true);

    const expandDlgHtml = renderTemplateToString(renderGraphView());
    expect(expandDlgHtml).toContain("Expand Citation Graph");
    expect(expandDlgHtml).toContain("cache hit for doi:10.1");

    await runGraphExpansion();
    expect(calls.some((c) => c.op === "graph.expand" && !(c.input as { dryRun?: boolean }).dryRun)).toBe(true);
    // Completed short-wait expansion (no jobId, cacheHit=false) still reloads graph!
    expect(calls.filter((c) => c.op === "graph.get").length).toBeGreaterThanOrEqual(2);

    await addGraphNodeToLibrary(graphStore.get().nodes[1]!);
    expect(calls.some((c) => c.op === "paper.create")).toBe(true);

    // Responsive <1100px hides graph inspector until drawer opens.
    setViewportWidth(1024);
    closeDetailDrawer();
    const compactClosed = renderTemplateToString(renderGraphView());
    expect(compactClosed).not.toContain("<aside class=\"inspector");
    openDetailDrawer();
    const compactOpen = renderTemplateToString(renderGraphView());
    expect(compactOpen).toContain("inspector is-drawer");
    closeDetailDrawer();
    setViewportWidth(1280);
  });

  test("settings view renders remote access PATs, OAuth client grants, passkeys, and audit log", () => {
    setViewportWidth(1280);
    settingsStore.update((s) => ({
      ...s,
      tokens: [
        {
          id: "pat-1",
          kind: "pat",
          libraryId: "default",
          label: "Remote Claude",
          scopes: ["armari:read"],
          toolAllowlist: [],
          createdAt: 1700000000000,
          expiresAt: Date.now() + 86400_000,
        },
        {
          id: "oa-1",
          kind: "oauth_access",
          libraryId: "default",
          clientId: "https://client.example/meta.json",
          familyId: "fam-oauth-1",
          scopes: ["armari:read", "armari:content"],
          toolAllowlist: [],
          createdAt: 1700000000000,
          expiresAt: Date.now() + 3600_000,
        },
      ],
      oauthClients: [
        {
          clientId: "armcid_local_1",
          kind: "preregistered",
          name: "Pre-registered Zotero",
          redirectUris: ["http://127.0.0.1:8787/oauth/callback"],
          tokenEndpointAuthMethod: "client_secret_post",
          grantTypes: ["authorization_code", "refresh_token"],
          responseTypes: ["code"],
          scopes: ["armari:read", "armari:content"],
          createdAt: 1700000000000,
          updatedAt: 1700000000000,
        },
      ],
      lastCreatedOAuthSecret: {
        clientId: "armcid_local_1",
        name: "Pre-registered Zotero",
        secret: "armcs_render_once",
      },
      passkeys: [
        {
          id: "pk-1",
          credentialId: "cred-1234",
          label: "Studio Mac",
          createdAt: 1700000000000,
        },
      ],
      auditLogs: [
        {
          id: "aud-1",
          createdAt: 1700000000000,
          opName: "paper.list",
          outcomeCode: "ok",
          durationMs: 7,
          clientId: "https://client.example/meta.json",
        },
      ],
    }));

    const html = renderTemplateToString(
      renderSettingsView({ name: "settings", section: "remote" }, []),
    );
    expect(html).toContain("Remote Claude");
    expect(html).toContain("Pre-registered Zotero");
    expect(html).toContain("http://127.0.0.1:8787/oauth/callback");
    expect(html).toContain("armcs_render_once");
    expect(html).toContain("https://client.example/meta.json");
    expect(html).toContain("Studio Mac");
    expect(html).toContain("paper.list");
  });

  test("settings remote view renders headless/remote listener controls, dry-run preview, warnings, and redacts server TLS paths in web mode", () => {
    setViewportWidth(1280);
    const prevApp = appStore.get();
    try {
      appStore.update((a) => ({
        ...a,
        headless: true,
        canExposePaths: false,
        libraryId: "default",
      }));
      settingsStore.update((s) => ({
        ...s,
        configRevision: "rev-head-1",
        configItems: {
          "remote.enabled": true,
          "remote.listen": "0.0.0.0:8443",
          "remote.public_url": "https://library.example.com",
          "remote.web_ui_enabled": true,
          "remote.trusted_proxies": ["127.0.0.1/32"],
        },
        sectionErrors: {
          remote: "remote.trusted_proxies invalid",
        },
        privacy: {
          defaultNetworkMode: "offline",
          libraryNetworkMode: "offline",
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
        },
        restartRequired: true,
        remoteListenerDryRun: {
          restartRequired: true,
          changes: [{ kind: "update", target: "remote.web_ui_enabled", detail: "reload=restart" }],
        },
      }));

      const webHtml = renderTemplateToString(
        renderSettingsView({ name: "settings", section: "remote" }, []),
      );
      expect(webHtml).toContain("Headless server");
      expect(webHtml).toContain("/ui/");
      expect(webHtml).toContain("remote.trusted_proxies invalid");
      expect(webHtml).toContain("0.0.0.0:8443");
      expect(webHtml).toContain("https://library.example.com");
      expect(webHtml).toContain("remote.web_ui_enabled");
      expect(webHtml).toContain("hidden in Web mode");
      expect(webHtml).not.toContain("HTTP on");
      expect(webHtml).not.toContain("armari:online");
      expect(webHtml).not.toContain("armari:write");
      expect(webHtml).not.toContain("/etc/armari/cert.pem");

      appStore.update((a) => ({ ...a, canExposePaths: true }));
      const desktopHtml = renderTemplateToString(
        renderSettingsView({ name: "settings", section: "remote" }, []),
      );
      expect(desktopHtml).toContain("/etc/armari/cert.pem");
    } finally {
      appStore.set(prevApp);
    }
  });
});

describe("graph expand with a private seed", () => {
  test("disables Expand Online, explains why, and states that private papers are never sent", async () => {
    setOpClientForTests({
      approval: { list: async () => ({ items: [] }) },
      privacy: { get: async () => ({ effectiveMode: "ask" }) },
    } as unknown as OpClient);
    const prevItems = libraryStore.get().items;
    const prevSeed = graphStore.get().seedPaperId;
    try {
      libraryStore.update((s) => ({
        ...s,
        items: [{ id: "priv-1", title: "Secret", private: true } as never],
      }));
      graphStore.update((s) => ({ ...s, seedPaperId: "priv-1" }));
      const toolbar = renderTemplateToString(renderGraphTopbar());
      expect(toolbar).toMatch(/Expand Online/);
      expect(toolbar).toContain("This paper is private");

      await openGraphExpandPanel();
      const dlg = renderTemplateToString(renderGraphView());
      expect(dlg).toContain("Private papers are never sent to external services");
      expect(dlg).toContain('data-testid="graph-expand-private-warn"');

      libraryStore.update((s) => ({ ...s, items: [{ id: "priv-1", title: "Secret", private: false } as never] }));
      const open = renderTemplateToString(renderGraphView());
      expect(open).not.toContain('data-testid="graph-expand-private-warn"');
      expect(open).toContain("Private papers are never sent to external services");
    } finally {
      libraryStore.update((s) => ({ ...s, items: prevItems }));
      graphStore.update((s) => ({ ...s, seedPaperId: prevSeed, expand: { ...s.expand, open: false } }));
    }
  });

  test("a private seed outside the loaded list is found through a server lookup", async () => {
    setOpClientForTests({
      approval: { list: async () => ({ items: [] }) },
      privacy: { get: async () => ({ effectiveMode: "ask" }) },
      paper: { list: async () => ({ data: [{ id: "far-1", title: "Far", private: true }], total: 1 }) },
    } as unknown as OpClient);
    const prevItems = libraryStore.get().items;
    const prevSeed = graphStore.get().seedPaperId;
    try {
      libraryStore.update((s) => ({ ...s, items: [] }));
      graphStore.update((s) => ({ ...s, seedPaperId: "far-1", privateById: {} }));
      expect(renderTemplateToString(renderGraphView())).not.toContain("This paper is private");
      await openGraphExpandPanel();
      expect(renderTemplateToString(renderGraphView())).toContain("This paper is private");
    } finally {
      libraryStore.update((s) => ({ ...s, items: prevItems }));
      graphStore.update((s) => ({ ...s, seedPaperId: prevSeed, privateById: {}, expand: { ...s.expand, open: false } }));
    }
  });
});
