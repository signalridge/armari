import type {
  ModelInfoView,
  OutboundApproval,
  PrivacyGetOut,
  ServiceInfoView,
  ServiceStatusInfo,
} from "../../api/ops.gen";
import type { Messages } from "../../locales";
import type { ApprovalPurpose } from "./approvalPurposes";
import type { BadgeTone } from "../../ui/badge";
import { formatJobMessageLabel, formatPrivacyModeLabel } from "../../i18n/i18n";

export interface DataFlowRow {
  feature: string;
  target: string;
  payload: string;
  status: string;
}

export interface DerivedServiceBadge {
  label: string;
  tone: BadgeTone;
  truncate?: boolean;
}

export interface DerivedServiceBadgePair {
  localityBadge: DerivedServiceBadge | null;
  statusBadge: DerivedServiceBadge;
}

const DISABLED_PROVIDERS = new Set(["", "none", "disabled"]);

/**
 * Matches Go `config.Resolve*Target` and `ops.handleServiceList`: a service row
 * is effectively enabled iff `enabled === true` and its provider is not empty,
 * `"none"`, or `"disabled"`.
 */
export function isServiceEffectivelyEnabled(
  svc: Partial<ServiceInfoView> & Pick<ServiceInfoView, "enabled">,
): boolean {
  if (!svc.enabled) return false;
  const prov = (svc.provider ?? "").trim().toLowerCase();
  return !DISABLED_PROVIDERS.has(prov);
}

/**
 * Matches Go `privacy.Policy.Check` (`IsLocalCapable`) and `ops.handleServiceList`:
 * in-process `"builtin"` models and loopback endpoints (`127.0.0.1`, `::1`, `localhost`)
 * never leave the local machine and remain permitted in `offline` and `no_upstream` modes.
 */
export function isServiceLocalOrLoopback(
  svc: Partial<ServiceInfoView> & Pick<ServiceInfoView, "loopback">,
): boolean {
  const prov = (svc.provider ?? "").trim().toLowerCase();
  return prov === "builtin" || Boolean(svc.loopback);
}

export function normalizeApprovalOrigin(rawUrl: string | undefined | null): string {
  const trimmed = (rawUrl ?? "").trim();
  if (!trimmed) return "";
  try {
    return new URL(trimmed).origin.toLowerCase();
  } catch {
    return "";
  }
}

function approvalPurposesForServiceKind(kind: string | undefined | null): string[] {
  switch ((kind ?? "").trim().toLowerCase()) {
    case "parser":
    case "parse":
      return ["parse", "grobid", "docling", "mineru", "paddleocr"];
    case "embedding":
    case "embed":
      return ["embed", "embedding"];
    case "rerank":
      return ["rerank"];
    case "llm":
      return ["llm"];
    default:
      return [];
  }
}

export function hasActiveApprovalForPurposes(
  approvals: readonly OutboundApproval[],
  purposes: readonly string[],
): boolean {
  const allowed = new Set(purposes.map((p) => p.toLowerCase()));
  return approvals.some(
    (a) =>
      !a.revokedAt &&
      allowed.has((a.purpose ?? "").trim().toLowerCase()) &&
      Boolean((a.normalizedOrigin ?? "").trim()),
  );
}

/**
 * Matches Go `privacy.Policy.IsNonLoopbackConfirmed` + `wire.privacyKindsForPurpose`:
 * non-loopback endpoints require an active (unrevoked) approval matching both purpose
 * and normalized origin (`scheme://host[:non-default-port]`).
 */
export function isServiceOriginApproved(
  svc: Pick<ServiceInfoView, "kind" | "provider" | "loopback" | "baseUrl">,
  approvals: readonly OutboundApproval[],
  probe?: Pick<ServiceStatusInfo, "confirmed"> | null,
): boolean {
  if (isServiceLocalOrLoopback(svc)) return true;
  if (probe?.confirmed) return true;
  const origin = normalizeApprovalOrigin(svc.baseUrl);
  if (!origin) return false;
  const allowedPurposes = new Set(approvalPurposesForServiceKind(svc.kind));
  if (allowedPurposes.size === 0) return false;
  return approvals.some(
    (a) =>
      !a.revokedAt &&
      allowedPurposes.has((a.purpose ?? "").trim().toLowerCase()) &&
      normalizeApprovalOrigin(a.normalizedOrigin) === origin,
  );
}

export function resolveEffectiveNetworkMode(privacy: PrivacyGetOut | null | undefined): string {
  return (
    privacy?.effectiveMode ||
    privacy?.libraryNetworkMode ||
    privacy?.defaultNetworkMode ||
    ""
  )
    .trim()
    .toLowerCase();
}

export function isOutboundBlockedMode(mode: string): boolean {
  return mode === "offline" || mode === "no_upstream";
}

/**
 * Single source of truth for the `Parsers & Embeddings` service badges in Settings.
 */
export function deriveServiceBadges(
  svc: ServiceInfoView,
  opts: {
    probe?: ServiceStatusInfo | null;
    privacy: PrivacyGetOut | null;
    approvals: readonly OutboundApproval[];
    models?: readonly ModelInfoView[];
    m: Messages;
  },
): DerivedServiceBadgePair {
  const { probe, privacy, approvals, models, m } = opts;
  if (!isServiceEffectivelyEnabled(svc)) {
    return {
      localityBadge: null,
      statusBadge: {
        label: m.settingsDisabled(),
        tone: "default",
      },
    };
  }

  const localOrLoopback = isServiceLocalOrLoopback(svc);
  const localityBadge: DerivedServiceBadge = localOrLoopback
    ? { label: m.settingsLoopbackBadge(), tone: "ok" }
    : { label: m.settingsNonLoopbackBadge(), tone: "warn" };

  if (probe) {
    return {
      localityBadge,
      statusBadge: {
        label: probe.available
          ? m.serviceStateReady()
          : formatJobMessageLabel(probe.error, m) || m.serviceStateOffline(),
        tone: probe.available ? "ok" : "warn",
        truncate: true,
      },
    };
  }

  if ((svc.provider ?? "").trim().toLowerCase() === "builtin" && models && models.length > 0) {
    const modelName = (svc.model ?? "").trim().toLowerCase();
    const matched = models.find(
      (mod) =>
        mod.id.toLowerCase() === modelName ||
        (mod.profile && mod.profile.toLowerCase() === modelName) ||
        (!modelName && svc.kind === "rerank" && mod.kind === "reranker"),
    );
    if (matched && (!matched.installed || !matched.verified)) {
      return {
        localityBadge,
        statusBadge: {
          label: matched.installed ? m.settingsModelVerifyFailed() : m.settingsModelNotInstalled(),
          tone: "warn",
          truncate: true,
        },
      };
    }
  }

  const effectiveMode = resolveEffectiveNetworkMode(privacy);
  if (!localOrLoopback) {
    if (isOutboundBlockedMode(effectiveMode)) {
      return {
        localityBadge,
        statusBadge: {
          label: formatPrivacyModeLabel(effectiveMode, m),
          tone: "warn",
          truncate: true,
        },
      };
    }
    if (!isServiceOriginApproved(svc, approvals)) {
      return {
        localityBadge,
        statusBadge: {
          label: m.graphApprovalRequired(),
          tone: "warn",
          truncate: true,
        },
      };
    }
  }

  return {
    localityBadge,
    statusBadge: {
      label: m.settingsEnabled(),
      tone: "accent",
    },
  };
}

/**
 * Single source of truth for the 14 `Outbound & Privacy` Data Flows rows in Settings,
 * mirroring `internal/domain/privacy/privacy.go`, `internal/app/wire/privacy.go`,
 * `internal/app/wire/graph.go`, and `internal/app/wire/sync.go`.
 */
export function derivePrivacyDataFlowRows(opts: {
  privacy: PrivacyGetOut | null;
  services: readonly ServiceInfoView[];
  approvals: readonly OutboundApproval[];
  configItems: Record<string, unknown>;
  m: Messages;
}): DataFlowRow[] {
  const { privacy, services, approvals, configItems, m } = opts;
  const features = privacy?.features;
  const effectiveMode = resolveEffectiveNetworkMode(privacy);
  const isOfflineMode = effectiveMode === "offline";
  const isOutboundBlocked = isOutboundBlockedMode(effectiveMode);
  const isIdentifiersOnlyMode = effectiveMode === "identifiers_only";
  const effectiveStatusLabel = effectiveMode
    ? formatPrivacyModeLabel(effectiveMode, m)
    : m.settingsFlowControlledByConfig();

  const mcpHttpOn = configItems["mcp.http_enabled"] === true;
  const remoteEnabled = configItems["remote.enabled"] === true;

  const upstreamStatus = (enabled: boolean | undefined, needsTitle = false): string => {
    if (!enabled) return m.settingsDisabled();
    if (isOutboundBlocked) return effectiveStatusLabel;
    if (needsTitle && isIdentifiersOnlyMode) return effectiveStatusLabel;
    return m.settingsFlowEnabled();
  };

  const approvalGatedUpstreamStatus = (
    purposes: readonly ApprovalPurpose[],
    unapprovedFallback: string,
  ): string => {
    if (isOutboundBlocked) return effectiveStatusLabel;
    if (hasActiveApprovalForPurposes(approvals, purposes)) {
      return m.settingsFlowEnabled();
    }
    return unapprovedFallback;
  };

  const localCapableServiceStatus = (
    featureEnabled: boolean | undefined,
    kind: "parser" | "embedding" | "llm",
  ): string => {
    if (!featureEnabled) return m.settingsDisabled();
    if (services.length === 0) {
      return isOutboundBlocked ? effectiveStatusLabel : m.settingsFlowControlledByConfig();
    }
    const enabledForKind = services.filter(
      (svc) => (svc.kind ?? "").trim().toLowerCase() === kind && isServiceEffectivelyEnabled(svc),
    );
    if (enabledForKind.length === 0) {
      return m.settingsDisabled();
    }
    // Loopback and in-process builtin services are permitted in every mode, including offline/no_upstream.
    if (enabledForKind.some((svc) => isServiceLocalOrLoopback(svc))) {
      return m.settingsFlowEnabled();
    }
    if (isOutboundBlocked) {
      return effectiveStatusLabel;
    }
    if (enabledForKind.some((svc) => isServiceOriginApproved(svc, approvals))) {
      return m.settingsFlowEnabled();
    }
    return m.graphApprovalRequired();
  };

  return [
    {
      feature: m.settingsFlowScrapeIdTitle(),
      target: m.settingsFlowScrapeIdTarget(),
      payload: m.settingsFlowScrapeIdPayload(),
      status: upstreamStatus(features?.scrapeIdentifier),
    },
    {
      feature: m.settingsFlowScrapeTitleTitle(),
      target: m.settingsFlowScrapeTitleTarget(),
      payload: m.settingsFlowScrapeTitlePayload(),
      status: upstreamStatus(features?.scrapeTitle, true),
    },
    {
      feature: m.settingsFlowSiteScrapeTitle(),
      target: m.settingsFlowSiteScrapeTarget(),
      payload: m.settingsFlowSiteScrapePayload(),
      status: approvalGatedUpstreamStatus(["site_scrape"], m.graphApprovalRequired()),
    },
    {
      feature: m.settingsFlowScholarTitle(),
      target: m.settingsFlowScholarTarget(),
      payload: m.settingsFlowScholarPayload(),
      status: m.settingsFlowScholarStatus(),
    },
    {
      feature: m.settingsFlowDiscoverTitle(),
      target: m.settingsFlowDiscoverTarget(),
      payload: m.settingsFlowDiscoverPayload(),
      status: approvalGatedUpstreamStatus(["discover", "feed"], m.graphApprovalRequired()),
    },
    {
      feature: m.settingsFlowDiscoverMcpTitle(),
      target: m.settingsFlowDiscoverMcpTarget(),
      payload: m.settingsFlowDiscoverMcpPayload(),
      status: approvalGatedUpstreamStatus(["discover"], m.graphApprovalRequired()),
    },
    {
      feature: m.settingsFlowCitationGraphTitle(),
      target: m.settingsFlowCitationGraphTarget(),
      payload: m.settingsFlowCitationGraphPayload(),
      status: approvalGatedUpstreamStatus(["graph"], m.graphApprovalRequired()),
    },
    {
      feature: m.settingsFlowFetchPdfTitle(),
      target: m.settingsFlowFetchPdfTarget(),
      payload: m.settingsFlowFetchPdfPayload(),
      status: upstreamStatus(features?.downloadPdf),
    },
    {
      feature: m.settingsFlowParseLayoutTitle(),
      target: m.settingsFlowParseLayoutTarget(),
      payload: m.settingsFlowParseLayoutPayload(),
      status: localCapableServiceStatus(features?.layoutParse, "parser"),
    },
    {
      feature: m.settingsFlowEmbeddingTitle(),
      target: m.settingsFlowEmbeddingTarget(),
      payload: m.settingsFlowEmbeddingPayload(),
      status: localCapableServiceStatus(features?.embedding, "embedding"),
    },
    {
      feature: m.settingsFlowExtractionTitle(),
      target: m.settingsFlowExtractionTarget(),
      payload: m.settingsFlowExtractionPayload(),
      status: localCapableServiceStatus(features?.extract, "llm"),
    },
    {
      feature: m.settingsFlowMcpReadonlyTitle(),
      target: m.settingsFlowMcpReadonlyTarget(),
      payload: m.settingsFlowMcpReadonlyPayload(),
      status: mcpHttpOn ? m.settingsFlowMcpReadonlyStatusHttpOn() : m.settingsFlowMcpReadonlyStatusHttpOff(),
    },
    {
      feature: m.settingsFlowRemoteAccessTitle(),
      target: m.settingsFlowRemoteAccessTarget(),
      payload: m.settingsFlowRemoteAccessPayload(),
      status: isOfflineMode
        ? effectiveStatusLabel
        : remoteEnabled
          ? m.settingsFlowEnabled()
          : m.settingsDisabled(),
    },
    {
      feature: m.settingsFlowRemoteSyncTitle(),
      target: m.settingsFlowRemoteSyncTarget(),
      payload: m.settingsFlowRemoteSyncPayload(),
      status: approvalGatedUpstreamStatus(["sync"], m.settingsDisabled()),
    },
  ];
}
