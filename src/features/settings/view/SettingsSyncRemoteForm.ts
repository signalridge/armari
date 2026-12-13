import { html, nothing, type TemplateResult } from "lit-html";
import type { SyncRemoteCheckOut, SyncRemoteView } from "../../../api/ops.gen";
import { findActiveApproval, grantApproval, settingsStore } from "../state/settings";
import {
  checkSyncRemoteVisibility,
  clearSyncFormVisibility,
  createSyncRemote,
  runSyncNow,
  syncStore,
  updateSyncRemote,
} from "../state/sync";
import { badge } from "../../../ui/badge";
import { button, segmentedControl, textInput, toggle } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { formatDateTime, formatRelativeTime } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { isOutboundBlockedMode, resolveEffectiveNetworkMode } from "../settingsPrivacyRules";

type RemoteFormKind = "git" | "huggingface" | "webdav";

let formKind: RemoteFormKind = "git";
let formUrl = "";
let formHfUser = "";
let formHfRepo = "";
let formBranch = "main";
let formUsername = "";
let formCommitterName = "";
let formCommitterEmail = "";
let formToken = "";
let formOnDemandPdf = false;
let formIncludePrivate = false;
let formAutoSyncMinutes = 0;
let formSubmitting = false;

const remoteTokenDrafts: Record<string, string> = {};

/**
 * Clears all unsaved remote form inputs and write-only token drafts from memory.
 */
export function resetSyncRemoteFormDrafts(): void {
  formKind = "git";
  formUrl = "";
  formHfUser = "";
  formHfRepo = "";
  formBranch = "main";
  formUsername = "";
  formCommitterName = "";
  formCommitterEmail = "";
  formToken = "";
  formOnDemandPdf = false;
  formIncludePrivate = false;
  formAutoSyncMinutes = 0;
  formSubmitting = false;
  for (const key of Object.keys(remoteTokenDrafts)) {
    delete remoteTokenDrafts[key];
  }
  clearSyncFormVisibility();
}

export function isSyncHttpUrl(raw: string): boolean {
  const s = raw.trim().toLowerCase();
  return s.startsWith("http://") || s.startsWith("https://");
}

function renderTokenStatusBadge(
  status: string,
  m: ReturnType<typeof useMessages>["m"],
): TemplateResult {
  switch (status) {
    case "configured":
      return badge({ label: m.syncTokenStatusConfigured(), tone: "ok" });
    case "locked":
      return badge({ label: m.syncTokenStatusLocked(), tone: "danger" });
    case "unavailable":
      return badge({ label: m.syncTokenStatusUnavailable(), tone: "warn" });
    default:
      return badge({ label: m.syncTokenStatusAbsent() });
  }
}

export function renderSyncVisibilityBadge(
  vis: string,
  m: ReturnType<typeof useMessages>["m"],
): TemplateResult {
  switch (vis) {
    case "private":
      return badge({ label: m.syncVisibilityPrivate(), tone: "ok" });
    case "public":
      return badge({ label: m.syncVisibilityPublic(), tone: "danger" });
    case "unchecked":
      return badge({ label: m.syncVisibilityUnchecked() });
    default:
      return badge({ label: m.syncVisibilityUnknown(), tone: "warn" });
  }
}

export function renderSyncRemoteCard(
  rem: SyncRemoteView,
  onRequestDelete: (target: SyncRemoteView) => void,
  onRefresh?: () => void,
): TemplateResult {
  const st = syncStore.get();
  const settings = settingsStore.get();
  const { m, locale } = useMessages();
  const isBusy = st.mutatingRemoteId === rem.id;
  const isActive = st.runningSync || st.activeJob !== null;
  const isWebDAV = rem.kind === "webdav";
  const kindLabel = isWebDAV
    ? m.syncKindWebdav()
    : rem.isHuggingFace
      ? m.syncKindHuggingFace()
      : m.syncKindGit();
  const visResult: SyncRemoteCheckOut | undefined = st.visibilityByRemoteId[rem.id];
  const effectiveVisibility = visResult?.visibility || rem.visibility;
  const isPublic = effectiveVisibility === "public";
  // Only show the self-hosted confirmation banner when sync-remote.check
  // explicitly reported requiresConfirmation (unknown visibility on self-hosted host).
  const showUnknownSelfHostedWarn = Boolean(
    !isWebDAV &&
      !rem.confirmedNotPublic &&
      visResult?.requiresConfirmation,
  );
  const needsApproval = isSyncHttpUrl(rem.url) && !findActiveApproval("sync", rem.url);
  const effectiveMode = resolveEffectiveNetworkMode(settings.privacy);
  const offlineBlocked = isOutboundBlockedMode(effectiveMode) && isSyncHttpUrl(rem.url);
  const tokenDraft = remoteTokenDrafts[rem.id] ?? "";

  const intervalOptions = [
    { value: "0", label: m.syncAutoIntervalManual() },
    { value: "15", label: m.syncAutoInterval15m() },
    { value: "30", label: m.syncAutoInterval30m() },
    { value: "60", label: m.syncAutoInterval60m() },
    { value: "360", label: m.syncAutoInterval6h() },
  ];

  return card({
    padding: "md",
    header: html`<div class="sync-header">
      <div class="sync-inline">
        ${badge({ label: kindLabel, tone: rem.isHuggingFace ? "accent" : "default" })}
        <strong class="sync-remote-title ui-truncate ui-truncate-1" title=${rem.url}>${rem.name || rem.url}</strong>
        ${rem.lastSyncAt
          ? html`<span class="muted sync-meta" title=${formatDateTime(rem.lastSyncAt, locale)}>
              ${formatRelativeTime(rem.lastSyncAt, locale)}
            </span>`
          : nothing}
      </div>
      <div class="sync-inline">
        ${toggle({
          checked: rem.enabled,
          disabled: isBusy,
          label: m.syncEnabledToggle(),
          ariaLabel: `${m.syncEnabledToggle()} ${rem.name || rem.url}`,
          onToggle: (next) => void updateSyncRemote(rem.id, rem.revision, { enabled: next }),
        })}
        ${button({
          label: m.syncNowBtn(),
          size: "sm",
          variant: "secondary",
          iconName: "cloud",
          disabled: isBusy || !rem.enabled || isActive || offlineBlocked,
          onClick: () => void runSyncNow(rem.id),
        })}
        ${button({
          label: m.syncRemoveRemoteBtn(),
          size: "sm",
          variant: "danger",
          disabled: isBusy,
          onClick: () => onRequestDelete(rem),
        })}
      </div>
    </div>`,
    children: html`<div class="sync-stack">
      ${isWebDAV
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div role="note" class="sync-inline">
              ${icon("triangle-alert", 14)}
              <span>${m.syncWebdavNoHistoryWarn()}</span>
            </div>`,
          })
        : nothing}

      ${needsApproval
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="sync-inline">
              ${icon("shield", 14)}
              <span class="grow">${m.syncApprovalRequiredWarn()}</span>
              ${button({
                label: m.syncApproveOriginBtn(),
                size: "sm",
                variant: "primary",
                onClick: () => void grantApproval("sync", rem.url),
              })}
            </div>`,
          })
        : nothing}

      ${isPublic
        ? card({
            tone: "danger",
            padding: "sm",
            children: html`<div role="alert" class="sync-stack">
              <div class="sync-inline">
                ${icon("triangle-alert", 14)}
                <span>${m.syncVisibilityPublicWarn()}</span>
              </div>
              ${toggle({
                checked: rem.allowPublicMetadataOnly,
                disabled: isBusy,
                label: m.syncAllowPublicMetaOnly(),
                ariaLabel: m.syncAllowPublicMetaOnly(),
                onToggle: (next) =>
                  void updateSyncRemote(rem.id, rem.revision, { allowPublicMetadataOnly: next }),
              })}
            </div>`,
          })
        : nothing}

      ${showUnknownSelfHostedWarn
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="sync-stack">
              <div class="sync-inline">
                ${icon("info", 14)}
                <span>${m.syncVisibilityUnknownWarn()}</span>
              </div>
              ${toggle({
                checked: rem.confirmedNotPublic,
                disabled: isBusy,
                label: m.syncConfirmNotPublic(),
                ariaLabel: m.syncConfirmNotPublic(),
                onToggle: (next) =>
                  void updateSyncRemote(rem.id, rem.revision, { confirmedNotPublic: next }),
              })}
            </div>`,
          })
        : nothing}

      ${propertyList({
        divided: true,
        compact: true,
        rows: [
          fieldRow({
            label: m.syncUrlLabel(),
            mono: true,
            value: html`<span class="ui-truncate ui-truncate-1" title=${rem.url}>${rem.url}</span>`,
            actions: isSyncHttpUrl(rem.url) && !needsApproval
              ? badge({ label: m.syncApprovalApprovedBadge(), tone: "ok" })
              : nothing,
          }),
          ...(!isWebDAV
            ? [
                fieldRow({
                  label: m.syncCheckVisibilityBtn(),
                  value: html`<div class="sync-inline">
                    ${renderSyncVisibilityBadge(effectiveVisibility, m)}
                    ${rem.branch ? badge({ label: rem.branch }) : nothing}
                  </div>`,
                  actions: button({
                    label: st.checkingVisibility
                      ? m.syncCheckingVisibilityBtn()
                      : m.syncCheckVisibilityBtn(),
                    size: "sm",
                    variant: "secondary",
                    disabled: st.checkingVisibility || offlineBlocked || needsApproval,
                    onClick: () => void checkSyncRemoteVisibility({ id: rem.id }),
                  }),
                }),
              ]
            : []),
          fieldRow({
            label: m.syncPdfModeLabel(),
            value: segmentedControl<"all" | "ondemand">({
              ariaLabel: m.syncPdfModeLabel(),
              size: "sm",
              value: rem.onDemandPdf ? "ondemand" : "all",
              options: [
                { value: "all", label: m.syncPdfModeAll() },
                { value: "ondemand", label: m.syncPdfModeOnDemand() },
              ],
              onChange: (next) =>
                void updateSyncRemote(rem.id, rem.revision, {
                  onDemandPdf: next === "ondemand",
                }),
            }),
          }),
          fieldRow({
            label: m.syncIncludePrivateLabel(),
            description: m.syncIncludePrivateDesc(),
            value: toggle({
              checked: rem.includePrivate,
              disabled: isBusy,
              ariaLabel: m.syncIncludePrivateLabel(),
              onToggle: (next) =>
                void updateSyncRemote(rem.id, rem.revision, { includePrivate: next }),
            }),
          }),
          fieldRow({
            label: m.syncConvertLinkedLabel(),
            description: m.syncConvertLinkedDesc(),
            value: toggle({
              checked: rem.convertLinkedToManaged,
              disabled: isBusy,
              ariaLabel: m.syncConvertLinkedLabel(),
              onToggle: (next) =>
                void updateSyncRemote(rem.id, rem.revision, { convertLinkedToManaged: next }),
            }),
          }),
          fieldRow({
            label: m.syncAutoIntervalLabel(),
            value: select({
              size: "sm",
              ariaLabel: m.syncAutoIntervalLabel(),
              value: String(rem.autoSyncIntervalMinutes ?? 0),
              options: intervalOptions,
              disabled: isBusy,
              onChange: (next) =>
                void updateSyncRemote(rem.id, rem.revision, {
                  autoSyncIntervalMinutes: Number.parseInt(next, 10) || 0,
                }),
            }),
          }),
          fieldRow({
            label: m.syncTokenLabel(),
            value: html`<div class="sync-stack">
              <div class="sync-inline">${renderTokenStatusBadge(rem.tokenStatus, m)}</div>
              <div class="sync-inline">
                ${textInput({
                  type: "password",
                  size: "sm",
                  value: tokenDraft,
                  placeholder:
                    rem.tokenStatus === "configured"
                      ? m.syncTokenPlaceholderReplace()
                      : m.syncTokenPlaceholder(),
                  ariaLabel: m.syncTokenLabel(),
                  onInput: (val) => {
                    remoteTokenDrafts[rem.id] = val;
                    onRefresh?.();
                  },
                })}
                ${button({
                  label: m.syncTokenSaveBtn(),
                  size: "sm",
                  variant: "secondary",
                  disabled: isBusy || !tokenDraft.trim(),
                  onClick: async () => {
                    const tok = (remoteTokenDrafts[rem.id] ?? "").trim();
                    if (!tok) return;
                    const updated = await updateSyncRemote(
                      rem.id,
                      rem.revision,
                      { token: tok },
                      m.syncTokenUpdatedToast(),
                    );
                    if (updated) {
                      remoteTokenDrafts[rem.id] = "";
                      onRefresh?.();
                    }
                  },
                })}
                ${rem.tokenStatus === "configured"
                  ? button({
                      label: m.syncTokenClearBtn(),
                      size: "sm",
                      variant: "danger",
                      disabled: isBusy,
                      onClick: () =>
                        void updateSyncRemote(
                          rem.id,
                          rem.revision,
                          { token: null },
                          m.syncTokenClearedToast(),
                        ),
                    })
                  : nothing}
              </div>
            </div>`,
          }),
        ],
      })}
    </div>`,
  });
}

export function renderSyncAddRemoteForm(onRefresh?: () => void): TemplateResult {
  const st = syncStore.get();
  const settings = settingsStore.get();
  const { m } = useMessages();

  const canSubmit =
    !formSubmitting &&
    (formKind === "huggingface"
      ? Boolean(formHfUser.trim() && formHfRepo.trim())
      : Boolean(formUrl.trim()));

  const hfPreviewUrl =
    formKind === "huggingface" && formHfUser.trim() && formHfRepo.trim()
      ? `https://huggingface.co/datasets/${formHfUser.trim()}/${formHfRepo.trim()}`
      : "";
  const candidateUrl = formKind === "huggingface" ? hfPreviewUrl : formUrl.trim();
  const effectiveMode = resolveEffectiveNetworkMode(settings.privacy);
  const formOfflineBlocked = isOutboundBlockedMode(effectiveMode) && isSyncHttpUrl(candidateUrl);
  const formNeedsApproval =
    Boolean(candidateUrl) &&
    isSyncHttpUrl(candidateUrl) &&
    !findActiveApproval("sync", candidateUrl);

  const canCheckFormVis =
    !st.checkingVisibility &&
    formKind !== "webdav" &&
    Boolean(candidateUrl) &&
    !formOfflineBlocked &&
    !formNeedsApproval;

  const intervalOptions = [
    { value: "0", label: m.syncAutoIntervalManual() },
    { value: "15", label: m.syncAutoInterval15m() },
    { value: "30", label: m.syncAutoInterval30m() },
    { value: "60", label: m.syncAutoInterval60m() },
    { value: "360", label: m.syncAutoInterval6h() },
  ];

  const handleCreate = async () => {
    if (!canSubmit) return;
    formSubmitting = true;
    onRefresh?.();
    try {
      const created = await createSyncRemote({
        kind: formKind,
        url: formKind === "huggingface" ? undefined : formUrl.trim(),
        huggingFaceUser: formKind === "huggingface" ? formHfUser.trim() : undefined,
        huggingFaceRepo: formKind === "huggingface" ? formHfRepo.trim() : undefined,
        branch: formKind === "webdav" ? undefined : formBranch.trim() || "main",
        username: formUsername.trim() || undefined,
        committerName: formKind === "webdav" ? undefined : formCommitterName.trim() || undefined,
        committerEmail: formKind === "webdav" ? undefined : formCommitterEmail.trim() || undefined,
        token: formToken.trim() || undefined,
        onDemandPdf: formOnDemandPdf,
        includePrivate: formIncludePrivate,
        autoSyncIntervalMinutes: formAutoSyncMinutes,
      });
      if (created) {
        resetSyncRemoteFormDrafts();
      }
    } finally {
      formSubmitting = false;
      onRefresh?.();
    }
  };

  return card({
    padding: "md",
    header: html`<strong>${m.syncAddRemoteTitle()}</strong>`,
    children: html`<div class="sync-stack">
      ${formKind === "webdav"
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div role="note" class="sync-inline">
              ${icon("triangle-alert", 14)}
              <span>${m.syncWebdavNoHistoryWarn()}</span>
            </div>`,
          })
        : nothing}

      ${propertyList({
        divided: true,
        compact: true,
        rows: [
          fieldRow({
            label: m.syncKindLabel(),
            value: segmentedControl<RemoteFormKind>({
              ariaLabel: m.syncKindLabel(),
              size: "sm",
              value: formKind,
              options: [
                { value: "git", label: m.syncKindGit() },
                { value: "huggingface", label: m.syncKindHuggingFace() },
                { value: "webdav", label: m.syncKindWebdav() },
              ],
              onChange: (next) => {
                formKind = next;
                clearSyncFormVisibility();
                onRefresh?.();
              },
            }),
          }),
          ...(formKind === "huggingface"
            ? [
                fieldRow({
                  label: m.syncHfUserLabel(),
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formHfUser,
                    placeholder: m.syncHfUserPlaceholder(),
                    ariaLabel: m.syncHfUserLabel(),
                    onInput: (val) => {
                      formHfUser = val;
                      clearSyncFormVisibility();
                      onRefresh?.();
                    },
                  }),
                }),
                fieldRow({
                  label: m.syncHfRepoLabel(),
                  description: hfPreviewUrl
                    ? html`<span class="mono">${hfPreviewUrl}</span>`
                    : undefined,
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formHfRepo,
                    placeholder: m.syncHfRepoPlaceholder(),
                    ariaLabel: m.syncHfRepoLabel(),
                    onInput: (val) => {
                      formHfRepo = val;
                      clearSyncFormVisibility();
                      onRefresh?.();
                    },
                  }),
                }),
              ]
            : [
                fieldRow({
                  label: m.syncUrlLabel(),
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formUrl,
                    placeholder:
                      formKind === "webdav"
                        ? m.syncUrlPlaceholderWebdav()
                        : m.syncUrlPlaceholderGit(),
                    ariaLabel: m.syncUrlLabel(),
                    onInput: (val) => {
                      formUrl = val;
                      clearSyncFormVisibility();
                      onRefresh?.();
                    },
                  }),
                }),
              ]),
          ...(formKind !== "webdav"
            ? [
                fieldRow({
                  label: m.syncBranchLabel(),
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formBranch,
                    placeholder: "main",
                    ariaLabel: m.syncBranchLabel(),
                    onInput: (val) => {
                      formBranch = val;
                      onRefresh?.();
                    },
                  }),
                }),
              ]
            : []),
          fieldRow({
            label: m.syncUsernameLabel(),
            value: textInput({
              type: "text",
              size: "sm",
              value: formUsername,
              ariaLabel: m.syncUsernameLabel(),
              onInput: (val) => {
                formUsername = val;
                onRefresh?.();
              },
            }),
          }),
          ...(formKind !== "webdav"
            ? [
                fieldRow({
                  label: m.syncCommitterNameLabel(),
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formCommitterName,
                    ariaLabel: m.syncCommitterNameLabel(),
                    onInput: (val) => {
                      formCommitterName = val;
                      onRefresh?.();
                    },
                  }),
                }),
                fieldRow({
                  label: m.syncCommitterEmailLabel(),
                  value: textInput({
                    type: "text",
                    size: "sm",
                    value: formCommitterEmail,
                    ariaLabel: m.syncCommitterEmailLabel(),
                    onInput: (val) => {
                      formCommitterEmail = val;
                      onRefresh?.();
                    },
                  }),
                }),
              ]
            : []),
          fieldRow({
            label: m.syncTokenLabel(),
            value: textInput({
              type: "password",
              size: "sm",
              value: formToken,
              placeholder: m.syncTokenPlaceholder(),
              ariaLabel: m.syncTokenLabel(),
              onInput: (val) => {
                formToken = val;
                onRefresh?.();
              },
            }),
          }),
          fieldRow({
            label: m.syncPdfModeLabel(),
            value: segmentedControl<"all" | "ondemand">({
              ariaLabel: m.syncPdfModeLabel(),
              size: "sm",
              value: formOnDemandPdf ? "ondemand" : "all",
              options: [
                { value: "all", label: m.syncPdfModeAll() },
                { value: "ondemand", label: m.syncPdfModeOnDemand() },
              ],
              onChange: (next) => {
                formOnDemandPdf = next === "ondemand";
                onRefresh?.();
              },
            }),
          }),
          fieldRow({
            label: m.syncIncludePrivateLabel(),
            description: m.syncIncludePrivateDesc(),
            value: toggle({
              checked: formIncludePrivate,
              ariaLabel: m.syncIncludePrivateLabel(),
              onToggle: (next) => {
                formIncludePrivate = next;
                onRefresh?.();
              },
            }),
          }),
          fieldRow({
            label: m.syncAutoIntervalLabel(),
            value: select({
              size: "sm",
              ariaLabel: m.syncAutoIntervalLabel(),
              value: String(formAutoSyncMinutes),
              options: intervalOptions,
              onChange: (next) => {
                formAutoSyncMinutes = Number.parseInt(next, 10) || 0;
                onRefresh?.();
              },
            }),
          }),
        ],
      })}

      ${formKind !== "webdav" && formNeedsApproval && !formOfflineBlocked
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="sync-inline" data-testid="sync-form-approval-banner">
              ${icon("shield", 14)}
              <span class="grow">${m.syncApprovalRequiredWarn()}</span>
              ${button({
                label: m.syncApproveOriginBtn(),
                size: "sm",
                variant: "primary",
                onClick: () => void grantApproval("sync", candidateUrl),
              })}
            </div>`,
          })
        : nothing}

      ${st.formVisibilityCheck
        ? card({
            tone:
              st.formVisibilityCheck.visibility === "public"
                ? "danger"
                : st.formVisibilityCheck.visibility === "unknown"
                  ? "warn"
                  : "subtle",
            padding: "sm",
            children: html`<div class="sync-stack">
              <div class="sync-inline">
                ${renderSyncVisibilityBadge(st.formVisibilityCheck.visibility, m)}
                <span class="mono muted ui-truncate ui-truncate-1">${st.formVisibilityCheck.url}</span>
              </div>
              ${st.formVisibilityCheck.publicPdfBlocked
                ? html`<div>${m.syncVisibilityPublicWarn()}</div>`
                : st.formVisibilityCheck.requiresConfirmation
                  ? html`<div>${m.syncVisibilityUnknownWarn()}</div>`
                  : nothing}
            </div>`,
          })
        : nothing}

      ${st.formVisibilityError
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div role="alert">${st.formVisibilityError}</div>`,
          })
        : nothing}

      <div class="sync-inline">
        ${formKind !== "webdav"
          ? button({
              label: st.checkingVisibility
                ? m.syncCheckingVisibilityBtn()
                : m.syncCheckVisibilityBtn(),
              size: "sm",
              variant: "secondary",
              disabled: !canCheckFormVis,
              onClick: () =>
                void checkSyncRemoteVisibility({
                  url: formKind === "huggingface" ? undefined : formUrl.trim(),
                  huggingFaceUser: formKind === "huggingface" ? formHfUser.trim() : undefined,
                  huggingFaceRepo: formKind === "huggingface" ? formHfRepo.trim() : undefined,
                  token: formToken.trim() || undefined,
                }),
            })
          : nothing}
        <span class="grow"></span>
        ${button({
          label: m.syncAddRemoteBtn(),
          size: "sm",
          variant: "primary",
          iconName: "plus",
          loading: formSubmitting,
          disabled: !canSubmit,
          onClick: () => void handleCreate(),
        })}
      </div>
    </div>`,
  });
}
