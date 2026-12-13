import { extractionErrorKey, extractionStore } from "../features/card/state";
import { discoverStore } from "../features/discover/state";
import { libraryStore, ocrParseStore } from "../features/library/state";
import { setAttachmentMenu } from "../features/library/view/detailAttachments";
import { backupStore, parseDockerStore, resetBackupState, resetParseDockerState, settingsStore } from "../features/settings/state";
import { wizardStore, type WizardStep } from "../features/onboarding/state";
import { useMessages } from "../i18n/i18n";
import { appStore, showToast } from "../shell/app";

/**
 * Fixture hook for `internal/tools/ui-lint`: states that need a failure the headless fixtures cannot
 * provoke (no LLM provider means extraction never runs) are seeded through a DOM event instead of a
 * global, so nothing is exposed on `window`. It only writes view state; it never calls the backend.
 */
export const UI_LINT_SEED_EVENT = "armari:ui-lint-seed";

export interface UiLintSeedDetail {
  kind:
    | "card-extract-error"
    | "card-extract-error-clear"
    | "privacy-offline"
    | "privacy-offline-clear"
    | "toast-error"
    | "approvals-rows"
    | "approvals-rows-clear"
    | "retraction"
    | "retraction-clear"
    | "attachment-state"
    | "attachment-state-clear"
    | "toast-clear"
    | "wizard-open"
    | "wizard-close"
    | "discover-alphaxiv"
    | "discover-alphaxiv-clear"
    | "discover-progress"
    | "discover-progress-clear"
    | "mineru-cloud"
    | "mineru-cloud-clear"
    | "paddleocr"
    | "paddleocr-clear"
    | "backup"
    | "backup-clear"
    | "parse-docker"
    | "parse-docker-clear";
  /** First-run wizard page to show (`wizard-open`). */
  step?: WizardStep;
  /** Show the failed-submission line on the library page (`wizard-open`). */
  wizardError?: boolean;
  /** Show the cloud-sync folder warning on the library page (`wizard-open`). */
  wizardCloud?: boolean;
  /** `discover-alphaxiv`: which alphaXiv account state to show. */
  state?: AlphaXivSeedState;
  /** `attachment-state`: which attachment layout to show in the open detail pane (menu open where named). */
  attachment?: "changed-menu" | "missing-menu" | "linked-menu" | "needs-ocr" | "needs-ocr-service";
  /** `mineru-cloud`: the MinerU cloud card before the user approved and set a token, or fully set up. */
  mineru?: "needs-setup" | "ready";
  /** `paddleocr`: the PaddleOCR section as a local service, before setup in the cloud, or fully set up in the cloud. */
  paddleocr?: "local" | "cloud-needs-setup" | "cloud-ready";
  /** `backup`: also open the restore confirmation dialog. */
  restoreConfirm?: boolean;
  /** `parse-docker`: the Docker row available, starting, started, failed, or Docker installed but not running. */
  docker?: "available" | "starting" | "started" | "failed" | "not-running";
  /** Failure text; defaults to the localized rate-limit message, which is what a real provider failure shows. */
  message?: string;
}

/** alphaXiv account states the headless fixture cannot reach (it has no account and no browser). */
export type AlphaXivSeedState = "connected-oauth" | "connected-key" | "connected-key-oauth" | "expired" | "connecting" | "key-form" | "read-only";

type MineruSnapshot = Pick<ReturnType<typeof settingsStore.get>, "configItems" | "secrets" | "approvals">;
let mineruBeforeSeed: MineruSnapshot | null = null;

type PaddleocrSnapshot = Pick<ReturnType<typeof settingsStore.get>, "configItems" | "secrets" | "approvals" | "serviceStatuses">;
let paddleocrBeforeSeed: PaddleocrSnapshot | null = null;

type DiscoverSnapshot = Pick<ReturnType<typeof discoverStore.get>, "sources" | "alphaxiv">;
let discoverBeforeSeed: DiscoverSnapshot | null = null;

type DiscoverProgressSnapshot = Pick<ReturnType<typeof discoverStore.get>, "items" | "runs" | "loading" | "selectedSources" | "keywords" | "total" | "hasMore">;
let discoverProgressBeforeSeed: DiscoverProgressSnapshot | null = null;

/** Mode the privacy view showed before `privacy-offline` overrode it (the headless fixture runs no_upstream). */
let retractionBeforeSeed: { items: ReturnType<typeof libraryStore.get>["items"]; detail: ReturnType<typeof libraryStore.get>["detailPaper"] } | null = null;

let attachmentBeforeSeed: {
  detail: ReturnType<typeof libraryStore.get>["detailPaper"];
  inMyGo: boolean;
  canExposePaths: boolean;
} | null = null;

let approvalsBeforeSeed: ReturnType<typeof settingsStore.get>["approvals"] | null = null;

let privacyModeBeforeSeed: string | null = null;

export function installUiLintSeed(target: Document = document): void {
  target.addEventListener(UI_LINT_SEED_EVENT, (ev) => {
    const detail = (ev as CustomEvent<UiLintSeedDetail>).detail;
    if (detail?.kind === "privacy-offline" || detail?.kind === "privacy-offline-clear") {
      // The web host cannot change the library's network mode, so the offline look is seeded as view state.
      const priv = settingsStore.get().privacy;
      if (!priv) return;
      if (detail.kind === "privacy-offline") {
        if (privacyModeBeforeSeed === null) privacyModeBeforeSeed = priv.effectiveMode;
        settingsStore.update((s) => (s.privacy ? { ...s, privacy: { ...s.privacy, effectiveMode: "offline" } } : s));
      } else if (privacyModeBeforeSeed !== null) {
        const restore = privacyModeBeforeSeed;
        privacyModeBeforeSeed = null;
        settingsStore.update((s) => (s.privacy ? { ...s, privacy: { ...s.privacy, effectiveMode: restore } } : s));
      }
      return;
    }
    if (detail?.kind === "backup") {
      // The headless host has no folder pickers, so the Backup & Restore rows and their dialog are seeded as view state.
      backupStore.update((s) => ({
        ...s,
        seeded: true,
        lastBackup: { done: true, dir: "/Users/example/Backups/armari-backup-20261211-090000", files: 128, verified: 126, missing: 1, changed: 1, warnings: 2 },
        confirmRestoreOpen: Boolean(detail.restoreConfirm),
      }));
      return;
    }
    if (detail?.kind === "parse-docker") {
      // The headless host has no Docker, so the Parsers row is seeded as view state.
      const d = detail.docker ?? "available";
      parseDockerStore.update((s) => ({
        ...s,
        checked: true,
        seeded: true,
        docker: d === "not-running" ? "not_running" : "ready",
        busy: d === "starting",
        last: d === "started" ? "started" : d === "failed" ? "failed" : d === "not-running" ? "not_running" : null,
        output: d === "failed" ? "pull access denied for grobid/grobid, repository does not exist or may require docker login" : "",
      }));
      return;
    }
    if (detail?.kind === "parse-docker-clear") {
      resetParseDockerState();
      return;
    }
    if (detail?.kind === "backup-clear") {
      resetBackupState();
      return;
    }
    if (detail?.kind === "approvals-rows") {
      // The headless fixture has no approvals: show a granted row with a long origin and a revoked one.
      if (approvalsBeforeSeed === null) approvalsBeforeSeed = settingsStore.get().approvals;
      const row = (id: string, purpose: string, origin: string, revokedAt: number | null) => ({
        id,
        libraryId: "lint",
        purpose,
        normalizedOrigin: origin,
        createdAt: 1,
        revokedAt,
      });
      settingsStore.update((s) => ({
        ...s,
        approvals: [
          row("lint-appr-1", "site_scrape", "https://a-very-long-publisher-hostname.example-university.edu.cn:8443", null),
          row("lint-appr-2", "parse", "https://mineru.net:443", 2),
        ],
      }));
      return;
    }
    if (detail?.kind === "approvals-rows-clear") {
      if (approvalsBeforeSeed !== null) {
        const back = approvalsBeforeSeed;
        approvalsBeforeSeed = null;
        settingsStore.update((s) => ({ ...s, approvals: back }));
      }
      return;
    }
    if (detail?.kind === "retraction") {
      // The fixture papers are not retracted; the first rows and the open detail pane are marked as view state.
      const cur = libraryStore.get();
      if (!retractionBeforeSeed) retractionBeforeSeed = { items: cur.items, detail: cur.detailPaper };
      const base = retractionBeforeSeed;
      const retraction = {
        status: "retracted",
        noticeUrl: "https://retractionwatch.com/example-notice",
        reasons: ["Data fabrication", "Falsification of results"],
      };
      libraryStore.update((s) => ({
        ...s,
        items: base.items.map((p, i) => (i < 3 ? { ...p, retraction: i === 1 ? { ...retraction, status: "concern" } : retraction } : p)),
        detailPaper: base.detail ? { ...base.detail, retraction } : base.detail,
      }));
      return;
    }
    if (detail?.kind === "retraction-clear") {
      if (retractionBeforeSeed) {
        const back = retractionBeforeSeed;
        retractionBeforeSeed = null;
        libraryStore.update((s) => ({ ...s, items: back.items, detailPaper: back.detail }));
      }
      return;
    }
    if (detail?.kind === "attachment-state") {
      // The headless fixture is a browser, where the attachment menu is hidden and files are never changed or
      // scanned: show the desktop layout with a seeded main file as view state.
      const cur = libraryStore.get();
      const app = appStore.get();
      if (!attachmentBeforeSeed) {
        attachmentBeforeSeed = { detail: cur.detailPaper, inMyGo: app.inMyGo, canExposePaths: app.canExposePaths };
      }
      const variant = detail.attachment ?? "changed-menu";
      const state = variant === "changed-menu" ? "changed" : variant === "missing-menu" ? "missing" : "ok";
      const main = {
        id: "lint-att-main",
        role: "main",
        linkMode: variant === "linked-menu" || variant === "changed-menu" ? "linked" : "managed",
        path: "/Users/lint/Papers/attention-is-all-you-need-long-file-name.pdf",
        contentType: "application/pdf",
        sha256: "a".repeat(64),
        size: 2_400_000,
        pageCount: 12,
        hasTextLayer: variant === "needs-ocr" || variant === "needs-ocr-service" ? false : true,
        state,
        addedAt: 1,
      };
      appStore.update((st) => ({ ...st, inMyGo: true, canExposePaths: true }));
      libraryStore.update((st) =>
        st.detailPaper ? { ...st, detailPaper: { ...st.detailPaper, attachments: [main] } } : st,
      );
      // A layout service that can OCR the scan: seed a fresh offer so the notice shows "Parse with ...".
      ocrParseStore.update(() => ({
        queued: {},
        offers:
          variant === "needs-ocr-service"
            ? { [main.id]: { offer: { status: "available", service: "mineru", remote: true }, probing: false, at: Date.now() + 3_600_000 } }
            : {},
      }));
      setAttachmentMenu(variant === "needs-ocr" || variant === "needs-ocr-service" ? null : main.id);
      return;
    }
    if (detail?.kind === "attachment-state-clear") {
      setAttachmentMenu(null);
      ocrParseStore.update(() => ({ offers: {}, queued: {} }));
      if (attachmentBeforeSeed) {
        const back = attachmentBeforeSeed;
        attachmentBeforeSeed = null;
        appStore.update((st) => ({ ...st, inMyGo: back.inMyGo, canExposePaths: back.canExposePaths }));
        libraryStore.update((st) => ({ ...st, detailPaper: back.detail }));
      }
      return;
    }
    if (detail?.kind === "toast-error") {
      // An operation error as users see it: localized headline, raw server text behind "Details".
      const { m } = useMessages();
      showToast(m.opErrInvalidArgument(), "danger", 60000, 'device: invalid argument: unsupported scheme ""');
      return;
    }
    if (detail?.kind === "toast-clear") {
      appStore.update((st) => ({ ...st, toasts: [] }));
      return;
    }
    if (detail?.kind === "wizard-open") {
      // The headless fixtures always have a library, so the wizard is opened over the app to audit its pages.
      wizardStore.update((s) => ({
        ...s,
        checking: false,
        open: true,
        step: detail.step ?? "network",
        mode: "offline",
        name: null,
        libraryDir: "/Users/lint/Library/Application Support/armari/library",
        defaultLibraryDir: "/Users/lint/Library/Application Support/armari/library",
        submitting: false,
        cloudSynced: detail.wizardCloud === true,
        error: detail.wizardError
          ? `${useMessages().m.wizardCreateFailed()}: ${useMessages().m.opErrAlreadyExists()}`
          : null,
      }));
      return;
    }
    if (detail?.kind === "wizard-close") {
      wizardStore.update((s) => ({ ...s, open: false }));
      return;
    }
    if (detail?.kind === "mineru-cloud") {
      // The headless fixture has no MinerU account, so the cloud mode is seeded as view state.
      const cur = settingsStore.get();
      if (!mineruBeforeSeed) {
        mineruBeforeSeed = { configItems: cur.configItems, secrets: cur.secrets, approvals: cur.approvals };
      }
      const base = mineruBeforeSeed;
      const ready = detail.mineru === "ready";
      settingsStore.update((s) => ({
        ...s,
        configItems: { ...base.configItems, "services.mineru.enabled": true, "services.mineru.mode": "cloud" },
        secrets: ready
          ? [...base.secrets, { slot: "mineru_api_token", service: "mineru", backend: "memory", status: "configured" }]
          : base.secrets,
        approvals: ready
          ? [
              ...base.approvals,
              {
                id: "lint-mineru-approval",
                libraryId: "lint",
                purpose: "parse",
                normalizedOrigin: "https://mineru.net:443",
                createdAt: 0,
                revokedAt: null,
              },
            ]
          : base.approvals,
      }));
      return;
    }
    if (detail?.kind === "mineru-cloud-clear") {
      if (mineruBeforeSeed) {
        const back = mineruBeforeSeed;
        mineruBeforeSeed = null;
        settingsStore.update((s) => ({ ...s, configItems: back.configItems, secrets: back.secrets, approvals: back.approvals }));
      }
      return;
    }
    if (detail?.kind === "paddleocr") {
      // The headless fixture has no PaddleOCR service or AI Studio account, so each state is seeded as view state.
      const cur = settingsStore.get();
      if (!paddleocrBeforeSeed) {
        paddleocrBeforeSeed = {
          configItems: cur.configItems,
          secrets: cur.secrets,
          approvals: cur.approvals,
          serviceStatuses: cur.serviceStatuses,
        };
      }
      const base = paddleocrBeforeSeed;
      const state = detail.paddleocr ?? "local";
      const cloud = state !== "local";
      const ready = state === "cloud-ready";
      const caps = {
        engine: "paddleocr-vl",
        provides: ["abstract", "references_raw", "sections", "tables", "formulas_latex", "figures", "code", "footnotes", "ocr"],
        coords: "block",
        source: cloud ? "static" : "probe",
      };
      settingsStore.update((s) => ({
        ...s,
        configItems: {
          ...base.configItems,
          "services.paddleocr.enabled": true,
          "services.paddleocr.mode": cloud ? "cloud" : "local",
          "services.paddleocr.url": "http://127.0.0.1:8080",
        },
        secrets: ready
          ? [...base.secrets, { slot: "paddleocr_api_token", service: "paddleocr", backend: "memory", status: "configured" }]
          : base.secrets,
        approvals: ready
          ? [
              ...base.approvals,
              {
                id: "lint-paddleocr-approval",
                libraryId: "lint",
                purpose: "parse",
                normalizedOrigin: "https://paddleocr.aistudio-app.com:443",
                createdAt: 0,
                revokedAt: null,
              },
            ]
          : base.approvals,
        serviceStatuses:
          state === "cloud-needs-setup"
            ? base.serviceStatuses
            : [
                ...base.serviceStatuses.filter((p) => p.service !== "paddleocr"),
                {
                  service: "paddleocr",
                  url: cloud ? "https://paddleocr.aistudio-app.com" : "http://127.0.0.1:8080",
                  loopback: !cloud,
                  confirmed: true,
                  enabled: true,
                  available: true,
                  checked_at: 0,
                  generation: 1,
                  capabilities: caps,
                },
              ],
      }));
      return;
    }
    if (detail?.kind === "paddleocr-clear") {
      if (paddleocrBeforeSeed) {
        const back = paddleocrBeforeSeed;
        paddleocrBeforeSeed = null;
        settingsStore.update((s) => ({
          ...s,
          configItems: back.configItems,
          secrets: back.secrets,
          approvals: back.approvals,
          serviceStatuses: back.serviceStatuses,
        }));
      }
      return;
    }
    if (detail?.kind === "discover-alphaxiv") {
      const cur = discoverStore.get();
      if (!discoverBeforeSeed) discoverBeforeSeed = { sources: cur.sources, alphaxiv: cur.alphaxiv };
      const base = discoverBeforeSeed;
      const patch = alphaXivSeed(detail.state ?? "connected-oauth");
      discoverStore.update((s) => ({
        ...s,
        sources: base.sources.map((src) => (src.name === "alphaxiv" ? { ...src, ...patch.source } : src)),
        alphaxiv: { ...base.alphaxiv, ...patch.ui },
      }));
      return;
    }
    if (detail?.kind === "discover-alphaxiv-clear") {
      if (discoverBeforeSeed) {
        const back = discoverBeforeSeed;
        discoverBeforeSeed = null;
        discoverStore.update((s) => ({ ...s, sources: back.sources, alphaxiv: back.alphaxiv }));
      }
      return;
    }
    if (detail?.kind === "discover-progress") {
      // Partial results with one source still pending, one failed: a state the fixture cannot reach (no network).
      const cur = discoverStore.get();
      if (!discoverProgressBeforeSeed) {
        discoverProgressBeforeSeed = {
          items: cur.items, runs: cur.runs, loading: cur.loading, selectedSources: cur.selectedSources,
          keywords: cur.keywords, total: cur.total, hasMore: cur.hasMore,
        };
      }
      const paper = (title: string, arxivId: string, src: string) => ({
        type: "article", title, year: 2017, arxivId, canDownloadPdf: true, sources: [src], inLibrary: false,
        creators: [{ family: "Vaswani", given: "Ashish", role: "author" }],
        abstract: "We propose a new simple network architecture based solely on attention mechanisms.",
      });
      const [fast, failed, slow] = ["arxiv", "dblp", "openalex"];
      discoverStore.update((s) => ({
        ...s,
        keywords: "attention",
        loading: true,
        selectedSources: [fast, failed, slow],
        items: [paper("Attention Is All You Need", "1706.03762", fast), paper("Neural Machine Translation by Jointly Learning to Align and Translate", "1409.0473", fast)],
        runs: [
          { source: fast, status: "done", hasMore: false, total: 2, loaded: 2, provider: { source: fast, status: "ok", count: 2, durationMs: 400 } },
          { source: failed, status: "failed", hasMore: false, total: 0, loaded: 0, provider: { source: failed, status: "rate_limited", count: 0, durationMs: 90 } },
          { source: slow, status: "pending", hasMore: false, total: 0, loaded: 0 },
        ],
        total: 2,
        hasMore: false,
      }));
      return;
    }
    if (detail?.kind === "discover-progress-clear") {
      if (discoverProgressBeforeSeed) {
        const back = discoverProgressBeforeSeed;
        discoverProgressBeforeSeed = null;
        discoverStore.update((s) => ({ ...s, ...back }));
      }
      return;
    }
    if (detail?.kind === "card-extract-error-clear") {
      extractionStore.update((s) => ({ ...s, errorByPaperId: {} }));
      return;
    }
    if (detail?.kind !== "card-extract-error") return;
    const paperId = libraryStore.get().selectedPaperId;
    if (!paperId) return;
    const message = detail.message ?? useMessages().m.opErrRateLimited();
    extractionStore.update((s) => ({
      ...s,
      errorByPaperId: {
        ...s.errorByPaperId,
        [extractionErrorKey(paperId, s.activeSchemaId)]: message,
      },
    }));
  });
}

function alphaXivSeed(state: AlphaXivSeedState): {
  source: Record<string, unknown>;
  ui: Record<string, unknown>;
} {
  switch (state) {
    case "connected-oauth":
      return { source: { auth: "connected", authMethod: "oauth", canConnect: true }, ui: {} };
    case "connected-key":
      return { source: { auth: "connected", authMethod: "api_key", hasApiKey: true, canConnect: true }, ui: {} };
    case "connected-key-oauth":
      return {
        source: { auth: "connected", authMethod: "api_key", hasApiKey: true, hasOauth: true, canConnect: true },
        ui: {},
      };
    case "expired":
      return { source: { auth: "expired", authMethod: "oauth", canConnect: true }, ui: {} };
    case "connecting":
      return {
        source: { auth: "not_connected", canConnect: true },
        ui: { connecting: true, authUrl: "https://api.alphaxiv.org/auth/oauth2/authorize" },
      };
    case "key-form":
      return {
        source: { auth: "not_connected", canConnect: true },
        ui: { keyFormOpen: true, keyDraft: "ax-example-key" },
      };
    case "read-only":
      return { source: { auth: "not_connected", canConnect: false }, ui: {} };
  }
}
