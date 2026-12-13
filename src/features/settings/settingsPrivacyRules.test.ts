import { describe, expect, test } from "bun:test";
import type { OutboundApproval, PrivacyGetOut, ServiceInfoView, ServiceStatusInfo } from "../../api/ops.gen";
import { messagesIn } from "../../locales";
import {
  derivePrivacyDataFlowRows,
  deriveServiceBadges,
  isServiceEffectivelyEnabled,
  isServiceLocalOrLoopback,
  isServiceOriginApproved,
} from "./settingsPrivacyRules";

function makePrivacy(effectiveMode: string, overrides?: Partial<PrivacyGetOut["features"]>): PrivacyGetOut {
  return {
    defaultNetworkMode: effectiveMode,
    libraryNetworkMode: effectiveMode,
    effectiveMode,
    features: {
      scrapeIdentifier: true,
      scrapeTitle: true,
      downloadPdf: true,
      layoutParse: true,
      embedding: true,
      extract: true,
      updateCheck: true,
      ...overrides,
    },
  };
}

describe("settingsPrivacyRules single source of truth", () => {
  const en = messagesIn("en");

  test("isServiceEffectivelyEnabled and isServiceLocalOrLoopback match Go config.Resolve*Target and ops.handleServiceList", () => {
    expect(
      isServiceEffectivelyEnabled({ name: "llm", kind: "llm", provider: "none", enabled: false, loopback: false }),
    ).toBe(false);
    expect(
      isServiceEffectivelyEnabled({ name: "llm", kind: "llm", provider: "none", enabled: true, loopback: false }),
    ).toBe(false);
    expect(
      isServiceEffectivelyEnabled({ name: "llm", kind: "llm", provider: "disabled", enabled: true, loopback: false }),
    ).toBe(false);
    expect(
      isServiceEffectivelyEnabled({ name: "llm", kind: "llm", provider: "", enabled: true, loopback: false }),
    ).toBe(false);
    expect(
      isServiceEffectivelyEnabled({
        name: "anthropic",
        kind: "llm",
        provider: "anthropic",
        baseUrl: "https://api.anthropic.com",
        enabled: false,
        loopback: false,
      }),
    ).toBe(false);

    const builtinEmb: ServiceInfoView = {
      name: "embedding",
      kind: "embedding",
      provider: "builtin",
      model: "minishlab/potion-multilingual-128M",
      enabled: true,
      loopback: false,
    };
    expect(isServiceEffectivelyEnabled(builtinEmb)).toBe(true);
    expect(isServiceLocalOrLoopback(builtinEmb)).toBe(true);

    const loopbackOllama: ServiceInfoView = {
      name: "embedding",
      kind: "embedding",
      provider: "ollama",
      baseUrl: "http://127.0.0.1:11434",
      enabled: true,
      loopback: true,
    };
    expect(isServiceLocalOrLoopback(loopbackOllama)).toBe(true);

    const cloudOpenAI: ServiceInfoView = {
      name: "llm",
      kind: "llm",
      provider: "openai",
      baseUrl: "https://api.openai.com/v1",
      enabled: true,
      loopback: false,
    };
    expect(isServiceLocalOrLoopback(cloudOpenAI)).toBe(false);
  });

  test("isServiceOriginApproved checks active non-revoked approvals by normalized origin and service kind", () => {
    const cloudOpenAI: ServiceInfoView = {
      name: "llm",
      kind: "llm",
      provider: "openai",
      baseUrl: "https://api.openai.com/v1/chat/completions",
      enabled: true,
      loopback: false,
    };
    const approvals: OutboundApproval[] = [
      {
        id: "a-embed",
        libraryId: "lib-1",
        purpose: "embed",
        normalizedOrigin: "https://api.openai.com",
        createdAt: 1,
      },
      {
        id: "a-revoked-llm",
        libraryId: "lib-1",
        purpose: "llm",
        normalizedOrigin: "https://api.openai.com",
        createdAt: 1,
        revokedAt: 2,
      },
    ];
    // Purpose mismatch ('embed' approval does not authorize 'llm') + revoked 'llm' approval -> false!
    expect(isServiceOriginApproved(cloudOpenAI, approvals)).toBe(false);

    const withActiveLlm: OutboundApproval[] = [
      ...approvals,
      {
        id: "a-active-llm",
        libraryId: "lib-1",
        purpose: "llm",
        normalizedOrigin: "https://api.openai.com",
        createdAt: 3,
      },
    ];
    expect(isServiceOriginApproved(cloudOpenAI, withActiveLlm)).toBe(true);
  });

  test("derivePrivacyDataFlowRows matches domain/privacy across offline, no_upstream, identifiers_only, and identifiers_and_title", () => {
    const defaultServices: ServiceInfoView[] = [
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
    ];

    // 1. Offline mode with default config: builtin embedding is Active, unconfigured parser/LLM are Disabled, upstream flows are Offline
    const offlineRows = derivePrivacyDataFlowRows({
      privacy: makePrivacy("offline"),
      services: defaultServices,
      approvals: [],
      configItems: {},
      m: en,
    });
    const byFeature = (rows: typeof offlineRows) =>
      Object.fromEntries(rows.map((r) => [r.feature, r.status]));

    expect(byFeature(offlineRows)).toMatchObject({
      [en.settingsFlowScrapeIdTitle()]: en.outboundOffline(),
      [en.settingsFlowScrapeTitleTitle()]: en.outboundOffline(),
      [en.settingsFlowCitationGraphTitle()]: en.outboundOffline(),
      [en.settingsFlowFetchPdfTitle()]: en.outboundOffline(),
      [en.settingsFlowParseLayoutTitle()]: en.settingsDisabled(),
      [en.settingsFlowEmbeddingTitle()]: en.settingsFlowEnabled(),
      [en.settingsFlowExtractionTitle()]: en.settingsDisabled(),
      [en.settingsFlowRemoteAccessTitle()]: en.outboundOffline(),
      [en.settingsFlowRemoteSyncTitle()]: en.outboundOffline(),
    });
    // No update checker exists yet, so no update-check row is listed.
    expect(byFeature(offlineRows)).not.toHaveProperty(en.settingsFlowUpdateCheckTitle());

    // 2. no_upstream mode with cloud OpenAI LLM (even approved!) + loopback GROBID + remote.enabled=true:
    // Loopback GROBID -> Active; cloud OpenAI -> No upstream; Citation Graph & Remote Sync -> No upstream; Remote Access -> Active!
    const noUpRows = derivePrivacyDataFlowRows({
      privacy: makePrivacy("no_upstream"),
      services: [
        { name: "llm", kind: "llm", provider: "openai", baseUrl: "https://api.openai.com/v1", enabled: true, loopback: false },
        { name: "embedding", kind: "embedding", provider: "openai", baseUrl: "https://api.openai.com/v1", enabled: true, loopback: false },
        { name: "grobid", kind: "parser", provider: "grobid", baseUrl: "http://127.0.0.1:8070", enabled: true, loopback: true },
      ],
      approvals: [
        { id: "a1", libraryId: "l1", purpose: "llm", normalizedOrigin: "https://api.openai.com", createdAt: 1 },
        { id: "a2", libraryId: "l1", purpose: "embed", normalizedOrigin: "https://api.openai.com", createdAt: 1 },
      ],
      configItems: { "remote.enabled": true },
      m: en,
    });
    expect(byFeature(noUpRows)).toMatchObject({
      [en.settingsFlowScrapeIdTitle()]: en.outboundNoUpstream(),
      [en.settingsFlowCitationGraphTitle()]: en.outboundNoUpstream(),
      [en.settingsFlowParseLayoutTitle()]: en.settingsFlowEnabled(),
      [en.settingsFlowEmbeddingTitle()]: en.outboundNoUpstream(),
      [en.settingsFlowExtractionTitle()]: en.outboundNoUpstream(),
      [en.settingsFlowRemoteAccessTitle()]: en.settingsFlowEnabled(),
      [en.settingsFlowRemoteSyncTitle()]: en.outboundNoUpstream(),
    });

    // 3. identifiers_only mode: title scrape blocked as Identifiers only; unapproved cloud LLM -> Needs approval; approved cloud LLM -> Active
    const idOnlyUnapproved = derivePrivacyDataFlowRows({
      privacy: makePrivacy("identifiers_only"),
      services: [
        { name: "llm", kind: "llm", provider: "openai", baseUrl: "https://api.openai.com/v1", enabled: true, loopback: false },
      ],
      approvals: [],
      configItems: {},
      m: en,
    });
    expect(byFeature(idOnlyUnapproved)).toMatchObject({
      [en.settingsFlowScrapeIdTitle()]: en.settingsFlowEnabled(),
      [en.settingsFlowScrapeTitleTitle()]: en.outboundIdentifiers(),
      [en.settingsFlowExtractionTitle()]: en.graphApprovalRequired(),
      [en.settingsFlowCitationGraphTitle()]: en.graphApprovalRequired(),
    });

    const idOnlyApproved = derivePrivacyDataFlowRows({
      privacy: makePrivacy("identifiers_only"),
      services: [
        { name: "llm", kind: "llm", provider: "openai", baseUrl: "https://api.openai.com/v1", enabled: true, loopback: false },
      ],
      approvals: [
        { id: "a1", libraryId: "l1", purpose: "llm", normalizedOrigin: "https://api.openai.com", createdAt: 1 },
        { id: "a2", libraryId: "l1", purpose: "graph", normalizedOrigin: "https://api.openalex.org", createdAt: 1 },
      ],
      configItems: {},
      m: en,
    });
    expect(byFeature(idOnlyApproved)).toMatchObject({
      [en.settingsFlowExtractionTitle()]: en.settingsFlowEnabled(),
      [en.settingsFlowCitationGraphTitle()]: en.settingsFlowEnabled(),
    });
  });

  test("deriveServiceBadges hides locality pill on disabled rows (including anthropic), preserves Disabled after probe, and localizes probe errors", () => {
    const disabledAnthropic: ServiceInfoView = {
      name: "anthropic",
      kind: "llm",
      provider: "anthropic",
      baseUrl: "https://api.anthropic.com",
      enabled: false,
      loopback: false,
    };
    const disabledProbe: ServiceStatusInfo = {
      service: "anthropic",
      url: "https://api.anthropic.com",
      available: false,
      loopback: false,
      confirmed: false,
      enabled: false,
      checked_at: 1,
      generation: 1,
    };
    const anthBadges = deriveServiceBadges(disabledAnthropic, {
      probe: disabledProbe,
      privacy: makePrivacy("identifiers_only"),
      approvals: [],
      m: en,
    });
    expect(anthBadges.localityBadge).toBeNull();
    expect(anthBadges.statusBadge).toEqual({
      label: en.settingsDisabled(),
      tone: "default",
    });

    const unapprovedCloudLlm: ServiceInfoView = {
      name: "llm",
      kind: "llm",
      provider: "openai",
      baseUrl: "https://api.openai.com/v1",
      enabled: true,
      loopback: false,
    };
    const cloudUnapprovedBadges = deriveServiceBadges(unapprovedCloudLlm, {
      privacy: makePrivacy("identifiers_only"),
      approvals: [],
      m: en,
    });
    expect(cloudUnapprovedBadges.localityBadge).toEqual({
      label: en.settingsNonLoopbackBadge(),
      tone: "warn",
    });
    expect(cloudUnapprovedBadges.statusBadge).toEqual({
      label: en.graphApprovalRequired(),
      tone: "warn",
      truncate: true,
    });

    const cloudBlockedOffline = deriveServiceBadges(unapprovedCloudLlm, {
      privacy: makePrivacy("no_upstream"),
      approvals: [{ id: "a1", libraryId: "l1", purpose: "llm", normalizedOrigin: "https://api.openai.com", createdAt: 1 }],
      m: en,
    });
    expect(cloudBlockedOffline.statusBadge).toEqual({
      label: en.outboundNoUpstream(),
      tone: "warn",
      truncate: true,
    });
  });
});

describe("site scrape approval purpose", () => {
  test("a granted site_scrape approval enables the site-scrape data flow row", () => {
    const en = messagesIn("en");
    const rowStatus = (approvals: OutboundApproval[]) =>
      derivePrivacyDataFlowRows({
        privacy: makePrivacy("standard"),
        services: [],
        approvals,
        configItems: {},
        m: en,
      }).find((r) => r.feature === en.settingsFlowSiteScrapeTitle())?.status;
    expect(rowStatus([])).toBe(en.graphApprovalRequired());
    expect(
      rowStatus([{ id: "a1", libraryId: "l1", purpose: "site_scrape", normalizedOrigin: "https://example.org:443", createdAt: 1 }]),
    ).toBe(en.settingsFlowEnabled());
  });
});
