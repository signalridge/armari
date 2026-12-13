import type { Messages } from "../locales";
import { formatDateTime } from "../ui/format";
import { getActiveCatalogLocale, getActiveMessages } from "./localeState";

export function useMessages(): { m: Messages; locale: string } {
  return {
    m: getActiveMessages(),
    locale: getActiveCatalogLocale(),
  };
}

export function formatJobStatusLabel(status: string | undefined, m: Messages): string {
  switch (status) {
    case "queued":
      return m.jobsStatusQueued();
    case "running":
      return m.jobsStatusRunning();
    case "done":
      return m.jobsStatusDone();
    case "skipped":
      return m.jobsStatusSkipped();
    case "failed":
      return m.jobsStatusFailed();
    case "canceled":
      return m.jobsStatusCanceled();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatFetchPdfReasonLabel(reason: string | undefined, m: Messages): string {
  switch (reason) {
    case "no_open_access":
      return m.fetchPdfReasonNoOA();
    case "privacy_denied":
      return m.fetchPdfReasonPrivacy();
    case "https_required":
      return m.fetchPdfReasonHttps();
    case "too_many_redirects":
      return m.fetchPdfReasonRedirects();
    case "too_large":
      return m.fetchPdfReasonTooLarge();
    case "not_pdf":
      return m.fetchPdfReasonNotPdf();
    case "timeout":
      return m.fetchPdfReasonTimeout();
    case "http_error":
      return m.fetchPdfReasonHttp();
    default:
      return reason || m.oaNoEvidenceLabel();
  }
}

export function formatPaperStatusLabel(status: string | undefined, m: Messages): string {
  switch (status) {
    case "ok":
      return m.paperStatusOk();
    case "needs_review":
      return m.paperStatusNeedsReview();
    case "draft":
      return m.paperStatusDraft();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatFileStateLabel(state: string | undefined, m: Messages): string {
  switch (state) {
    case "ok":
      return m.paperStatusOk();
    case "missing":
      return m.filerefMissing();
    case "changed":
      return m.filerefChanged();
    case "remote":
      return m.filerefRemote();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatPrivacyModeLabel(mode: string | undefined, m: Messages): string {
  switch (mode) {
    case "offline":
      return m.outboundOffline();
    case "no_upstream":
      return m.outboundNoUpstream();
    case "identifiers_only":
      return m.outboundIdentifiers();
    case "standard":
    case "identifiers_and_title":
      return m.outboundIdentifiersAndTitle();
    case "unrestricted":
      return m.outboundUnrestricted();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatPrivacyModeConsequence(mode: string | undefined, m: Messages): string {
  switch (mode) {
    case "offline":
      return m.onboardingModeOfflineDesc();
    case "no_upstream":
      return m.settingsOutboundNoUpstreamDesc();
    case "identifiers_only":
      return m.onboardingModeIdentifierDesc();
    case "standard":
    case "identifiers_and_title":
    case "unrestricted":
      return m.onboardingModeBothDesc();
    default:
      return "";
  }
}

export function formatReadStatusLabel(readStatus: string | undefined, m: Messages): string {
  switch (readStatus) {
    case "unread":
      return m.detailStatusUnread();
    case "reading":
      return m.detailStatusReading();
    case "read":
      return m.detailStatusRead();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatDuplicateReasonLabel(reason: string | undefined, m: Messages): string {
  const parts = (reason ?? "")
    .split(/[,\s]+/)
    .map((p) => p.trim().toLowerCase())
    .filter(Boolean);
  if (parts.length === 0) return m.outboundModeUnknown();
  return parts
    .map((p) => {
      if (p === "doi") return m.dupReasonDoi();
      if (p === "arxiv" || p === "arxiv_id") return m.dupReasonArxiv();
      if (p === "title" || p === "title_year") return m.dupReasonTitle();
      return p;
    })
    .join(" · ");
}

export function formatDownloadPdfReasonLabel(reason: string | undefined, m: Messages): string {
  switch (reason) {
    case "already_has_pdf":
      return m.oaDownloadAlreadyHasPdfToast();
    case "already_queued":
      return m.oaDownloadAlreadyQueuedToast();
    default:
      return formatFetchPdfReasonLabel(reason, m);
  }
}

export function formatCandidateQueryKindLabel(kind: string | undefined, m: Messages): string {
  switch ((kind ?? "").toLowerCase()) {
    case "identifier":
    case "doi":
    case "arxiv":
      return m.candQueryIdentifier();
    case "title":
      return m.candQueryTitle();
    default:
      return m.candQueryTitle();
  }
}

export function formatNeedsReviewReasonLabel(reason: string | undefined, m: Messages): string {
  const r = (reason ?? "").toLowerCase().trim();
  if (!r) return m.needsReviewReasonDefault();
  if (r.includes("cross-check") || r.includes("crosscheck") || r.includes("first-page")) {
    return m.needsReviewReasonCrossCheck();
  }
  if (r.includes("ambiguous") || r.includes("multiple")) {
    return m.needsReviewReasonAmbiguous();
  }
  if (r.includes("low_confidence") || r.includes("threshold") || r.includes("similarity")) {
    return m.needsReviewReasonLowConfidence();
  }
  return m.needsReviewReasonDefault();
}

export function formatDiscoverStatusLabel(status: string | undefined, m: Messages): string {
  switch ((status ?? "").toLowerCase()) {
    case "rate_limited":
      return m.discoverStatusRateLimited();
    case "disabled":
      return m.discoverStatusDisabled();
    case "error":
      return m.discoverStatusError();
    default:
      return m.discoverStatusError();
  }
}

export function formatGraphDirectionLabel(direction: string | undefined, m: Messages): string {
  switch ((direction ?? "").toLowerCase()) {
    case "outgoing":
      return m.graphDirOutgoing();
    case "incoming":
      return m.graphDirIncoming();
    case "both":
      return m.graphDirBoth();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatCitationIntentLabel(intent: string | undefined, m: Messages): string {
  switch ((intent ?? "").toLowerCase()) {
    case "background":
      return m.graphIntentBackground();
    case "methodology":
      return m.graphIntentMethodology();
    case "result":
    case "results":
      return m.graphIntentResult();
    default:
      return intent ?? m.outboundModeUnknown();
  }
}

export function formatOAuthAuthMethodLabel(method: string | undefined, m: Messages): string {
  switch ((method ?? "").toLowerCase()) {
    case "none":
      return m.oauthAuthMethodNone();
    case "client_secret_post":
      return m.oauthAuthMethodPost();
    case "client_secret_basic":
      return m.oauthAuthMethodBasic();
    default:
      return m.outboundModeUnknown();
  }
}

export function formatExtractionMessage(message: string | undefined, m: Messages): string {
  const trimmed = (message ?? "").trim();
  if (!trimmed || trimmed === "尚未抽取" || trimmed === "not_extracted") {
    return m.cardEmpty();
  }
  return trimmed;
}

export function formatExtractionSchemaName(
  schemaId: string | undefined,
  schemaName: string | undefined,
  m: Messages,
): string {
  if (schemaId === "paper_card" || schemaName === "论文卡片") {
    return m.cardSchemaPaperCardName();
  }
  return schemaName || schemaId || m.cardSchemaPaperCardName();
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function formatLibraryDisplayName(
  libraryId: string | undefined | null,
  m: Messages,
): string {
  const trimmed = (libraryId ?? "").trim();
  if (!trimmed || trimmed.toLowerCase() === "default" || UUID_RE.test(trimmed)) {
    return m.defaultLibraryName();
  }
  return trimmed;
}

export function formatProviderDisplayName(provider: string | undefined | null): string {
  const raw = (provider ?? "").trim();
  switch (raw.toLowerCase()) {
    case "arxiv":
      return "arXiv";
    case "openalex":
      return "OpenAlex";
    case "semanticscholar":
    case "semantic_scholar":
    case "s2":
      return "Semantic Scholar";
    case "crossref":
      return "Crossref";
    case "dblp":
      return "DBLP";
    case "unpaywall":
      return "Unpaywall";
    case "pubmed":
      return "PubMed";
    case "europepmc":
    case "europe_pmc":
      return "Europe PMC";
    case "openreview":
    case "open_review":
      return "OpenReview";
    case "lacuna":
      return "Lacuna Research";
    case "alphaxiv":
      return "alphaXiv";
    case "biorxiv":
      return "bioRxiv";
    case "medrxiv":
      return "medRxiv";
    case "acl":
      return "ACL Anthology";
    case "orcid":
      return "ORCID";
    case "datacite":
      return "DataCite";
    default:
      return raw;
  }
}

export function formatServiceKindLabel(
  kind: string | undefined | null,
  m: Messages,
): string {
  switch ((kind ?? "").trim().toLowerCase()) {
    case "llm":
      return m.serviceKindLlm();
    case "embedding":
    case "embed":
      return m.serviceKindEmbedding();
    case "rerank":
      return m.settingsRerankTitle();
    case "parser":
    case "parse":
      return m.serviceKindParser();
    default:
      return (kind ?? "").trim() || m.outboundModeUnknown();
  }
}

export function formatJobKindLabel(
  kind: string | undefined | null,
  m: Messages,
): string {
  switch ((kind ?? "").trim().toLowerCase()) {
    case "identify":
      return m.jobKindIdentify();
    case "scrape":
    case "preprint_recheck":
      return m.jobKindScrape();
    case "retraction_check":
      return m.jobKindRetraction();
    case "fetch_pdf":
      return m.jobKindDownloadPdf();
    case "parse":
    case "parse.builtin":
    case "parse.grobid":
    case "parse.layout":
      return m.jobKindParse();
    case "chunk":
      return m.jobKindChunk();
    case "embed":
    case "reconcile_embed":
      return m.jobKindEmbed();
    case "extract":
      return m.jobKindExtract();
    case "graph_expand":
      return m.jobKindGraph();
    case "subscription_refresh":
    case "subscription_schedule":
      return m.jobKindSubscription();
    case "import_zotero":
      return m.jobKindImportZotero();
    case "rebuild_index":
    case "rematch_refs":
    case "check_files":
    case "trash_purge":
    case "sched_prune_orphans":
      return m.jobKindMaintenance();
    default:
      return (kind ?? "").trim() || m.outboundModeUnknown();
  }
}

const LOCAL_FS_PATH_RE =
  /(?:\/(?:Users|home|var|private|tmp|opt|etc|Volumes|mnt|srv)\/[^:"'\r\n]+|[A-Za-z]:\\[^:"'\r\n]+)/g;

export function stripLocalFilesystemPaths(raw: string): string {
  return raw.replace(LOCAL_FS_PATH_RE, "").replace(/\s{2,}/g, " ").replace(/^[:\s-]+|[:\s-]+$/g, "").trim();
}

function matchModelStoreOrRuntimeError(trimmed: string, m: Messages): string | null {
  if (/model\s+not\s+installed|is\s+not\s+installed\s+locally/i.test(trimmed)) {
    return m.searchModelNotInstalled();
  }
  if (/failed\s+integrity\s+verification|modelstore:\s*verification\s+failed/i.test(trimmed)) {
    return m.searchModelVerifyFailed();
  }
  if (
    /modelstore:\s*unsupported\s+model|unknown\s+builtin\s+(?:embedding|reranker)\s+model|embed:\s*invalid\s+model\s+config/i.test(
      trimmed,
    )
  ) {
    return m.modelErrorUnsupported();
  }
  if (/modelstore:\s*download\s+unavailable/i.test(trimmed)) {
    return m.modelErrorDownloadUnavailable();
  }
  if (/modelstore:\s*provider\s+unavailable/i.test(trimmed)) {
    return m.modelErrorProviderUnavailable();
  }
  if (/modelstore:\s*operation\s+interrupted/i.test(trimmed)) {
    return m.modelErrorInterrupted();
  }
  if (/embed:\s*builtin\s+embedder\s+is\s+closed|load\s+potion\s+model|create\s+hugot/i.test(trimmed)) {
    return m.modelErrorReloadInterrupted();
  }
  if (
    /acquire\s+process\s+lock|create\s+(?:download\s+)?lock\s+dir|(?:marshal|write|backup|promote|stat)\s+(?:model|prepared|staged|existing|source\s+dir)|\bmodels[\\/].*\bmodel\.toml\b/i.test(
      trimmed,
    )
  ) {
    return m.modelErrorStorageFailed();
  }
  return null;
}

export function formatJobMessageLabel(
  message: string | undefined | null,
  m: Messages,
): string {
  const rawTrimmed = (message ?? "").trim();
  if (!rawTrimmed) return "";
  const trimmed = rawTrimmed.replace(/^JobCancelError:\s*(?:permanent:\s*)?/i, "").trim();
  const lower = trimmed.toLowerCase();

  const syncMode = /network mode is (no_upstream|offline)\b.*\bkind=sync\b/i.exec(trimmed);
  if (syncMode) {
    return m.jobSyncBlockedByMode((syncMode[1] ?? "").toLowerCase());
  }
  const certUntrusted = /server TLS certificate cannot be verified: (.+)$/i.exec(trimmed);
  if (certUntrusted) {
    return m.jobSyncCertUntrusted((certUntrusted[1] ?? "").trim());
  }
  const baseMissing = /remote base folder is missing on the server: "((?:[^"\\]|\\.)*)"/i.exec(trimmed);
  if (baseMissing) {
    return m.jobSyncBaseFolderMissing((baseMissing[1] ?? "").replace(/\\(.)/g, "$1"));
  }
  if (
    /\bprivacy:\s|outbound\s+requests\s+disabled\s+in\s+current\s+privacy\s+mode|outbound\s+request\s+denied/i.test(
      trimmed,
    )
  ) {
    return m.fetchPdfReasonPrivacy();
  }
  if (
    /outbound\s+approval\s+required|non-loopback\s+service\s+url\s+requires\s+user\s+confirmation/i.test(
      trimmed,
    )
  ) {
    return m.graphApprovalRequired();
  }
  if (/private\s+paper\s+cannot|paper\s+is\s+private/i.test(trimmed)) {
    return m.jobSkipPrivatePaper();
  }

  const modelErr = matchModelStoreOrRuntimeError(trimmed, m);
  if (modelErr !== null) {
    return modelErr;
  }

  if (/\bembedding\s+(?:service|provider)\s+not\s+configured\b/i.test(trimmed)) {
    return `${m.serviceKindEmbedding()} · ${m.settingsSecretUnconfigured()}`;
  }
  if (/\bllm\s+(?:service|provider)\s+not\s+configured\b/i.test(trimmed)) {
    return `${m.serviceKindLlm()} · ${m.settingsSecretUnconfigured()}`;
  }
  if (/missing\s+api\s+key/i.test(trimmed)) {
    return m.settingsLlmMissingKeyErr();
  }
  if (
    /\b(?:parser\s+(?:service|provider)\s+not\s+configured|grobid\s+service\s+unavailable|no\s+external\s+layout\s+parser)\b/i.test(
      trimmed,
    )
  ) {
    return `${m.serviceKindParser()} · ${m.settingsSecretUnconfigured()}`;
  }
  if (/^endpoint\s+url\s+is\s+not\s+configured$/i.test(lower)) {
    return m.settingsSecretUnconfigured();
  }
  if (/^invalid\s+endpoint\s+url\b/i.test(lower)) {
    return m.probeInvalidEndpointUrl();
  }
  if (/non-loopback\s+endpoint\s+requires\s+https/i.test(trimmed)) {
    return m.fetchPdfReasonHttps();
  }
  if (/^paused\s+during\s+backup$/i.test(lower)) {
    return m.jobPausedDuringBackup();
  }
  // OpenAlex daily budget (graph.QuotaExceededError): "...used up; ... (resets at <RFC 3339>)".
  const budget = /openalex\s+daily\s+request\s+budget\s+used\s+up[^()]*\(resets\s+at\s+(\S+?)\)/i.exec(trimmed);
  if (budget?.[1]) {
    const at = Date.parse(budget[1]);
    if (Number.isFinite(at)) {
      return m.jobQuotaDailyBudget(formatDateTime(at, getActiveCatalogLocale()));
    }
  }
  // Cloud parser daily quota (PaddleOCR AI Studio "daily page quota used up", MinerU "daily quota reached").
  if (/\b(?:paddleocr|mineru)\s+cloud\s+daily\s+(?:page\s+)?quota\b/i.test(trimmed)) {
    return m.jobQuotaParserDaily();
  }
  if (/i\/o\s+timeout|context\s+deadline\s+exceeded/i.test(trimmed)) {
    return m.fetchPdfReasonTimeout();
  }
  if (/connection\s+refused|econnrefused|no\s+such\s+host/i.test(trimmed)) {
    return m.serviceStateOffline();
  }
  if (/^http\s+\d{3}\b/i.test(trimmed)) {
    return m.fetchPdfReasonHttp();
  }

  if (LOCAL_FS_PATH_RE.test(trimmed)) {
    LOCAL_FS_PATH_RE.lastIndex = 0;
    const redacted = stripLocalFilesystemPaths(trimmed);
    return redacted || m.discoverStatusError();
  }
  return trimmed;
}

/**
 * One calm line for the search warnings of a result page (spec 11.3 M-I-20): indexBuilding shows the
 * indexing progress, semanticUnavailable the localized reason. Returns undefined when nothing is degraded.
 */
export function formatSearchWarnings(
  warnings: ReadonlyArray<{ code: string; details?: Record<string, unknown> }> | undefined,
  m: Messages,
): string | undefined {
  const building = warnings?.find((w) => w.code === "indexBuilding");
  if (building) {
    const pct = Number(building.details?.percent);
    return Number.isFinite(pct) ? m.searchIndexingProgress(pct) : m.searchSemanticDegraded();
  }
  const sem = warnings?.find((w) => w.code === "semanticUnavailable");
  if (!sem) return undefined;
  const reason = sem.details?.reason;
  return formatDegradedSearchReason(typeof reason === "string" ? reason : undefined, m);
}

export function formatDegradedSearchReason(
  reason: string | undefined | null,
  m: Messages,
): string {
  const trimmed = (reason ?? "").trim();
  if (!trimmed) return m.searchSemanticDegraded();

  const modelErr = matchModelStoreOrRuntimeError(trimmed, m);
  if (modelErr !== null) {
    return modelErr;
  }

  const pctMatch = /(?:已完成|indexing[^0-9]*)\s*(\d{1,3})\s*%/i.exec(trimmed);
  if (pctMatch?.[1]) {
    return m.searchIndexingProgress(Number(pctMatch[1]));
  }
  if (trimmed.includes("语义检索已禁用") || /semantic\s+search\s+(?:is\s+)?disabled/i.test(trimmed)) {
    return m.searchSemanticDisabled();
  }
  if (
    trimmed.includes("rerank 服务不可用") ||
    trimmed.includes("回退为混合检索排序") ||
    /\brerank(?:er)?\b/i.test(trimmed)
  ) {
    return m.searchRerankDegraded();
  }
  if (trimmed.includes("源论文尚未生成向量索引")) {
    return m.searchSourceUnindexed();
  }
  if (
    /fallback_to_fts|no_embedder|unindexed|embedding|向量|退化|关键词|keyword|unavailable|offline|disabled|not_configured/i.test(
      trimmed,
    )
  ) {
    return m.searchSemanticDegraded();
  }
  if (LOCAL_FS_PATH_RE.test(trimmed)) {
    LOCAL_FS_PATH_RE.lastIndex = 0;
    return stripLocalFilesystemPaths(trimmed) || m.searchSemanticDegraded();
  }
  return trimmed;
}
