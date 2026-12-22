import { html, nothing, type TemplateResult } from "lit-html";
import { live } from "lit-html/directives/live.js";
import { pickLocalFilesHost } from "../../../api/host";
import type { PaperGetOut } from "../../../api/ops.gen";
import { appStore, showToast } from "../../../shell/app";
import { openCandidatesDialog } from "../../import";
import { openMergeDialog } from "./MergeDialog";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { regenerateCitationKey } from "../../card/state";
import {
  applyTagsToPapers,
  attachSupplementFiles,
  buildAgentContextMarkdown,
  commitRestorePapers,
  compareCollections,
  confirmPaperAsOK,
  convertAttachmentToNote,
  downloadOpenAccessPDF,
  flattenVisibleTree,
  getAncestorChain,
  getAttachmentNoteSourceMap,
  isMarkdownAttachment,
  libraryStore,
  setCollectionMembershipForPapers,
  updatePaperMetadata,
  type PaperUpdatePatch,
} from "../state/library";
import { settingsStore } from "../../settings/state";
import { badge, tag } from "../../../ui/badge";
import { button, iconButton, segmentedControl } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { list } from "../../../ui/list";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { buildHighlightSlices, sanitizePaperText } from "../../../ui/sanitizer";
import { stripMarkdownSyntax } from "./libraryRows";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { truncate } from "../../../ui/truncate";
import { formatDate, formatRelativeTime } from "../../../ui/format";
import {
  formatDuplicateReasonLabel,
  formatFetchPdfReasonLabel,
  formatNeedsReviewReasonLabel,
  useMessages,
} from "../../../i18n/i18n";
import { copyToClipboard, formatPlatformPath } from "../../../ui/platform";
import { handleRelinkAttachment, renderAttachmentRowActions } from "./detailAttachments";
import { needsOcrNotice } from "./detailNeedsOcr";
import {
  bumpMetadataDraftAfterQuickPatch,
  getMetadataEditDraft,
  renderMetadataEditForm,
  startPaperMetadataEdit,
  syncMetadataDraftForPaper,
} from "./DetailMetadataForm";
import { requestPurgePapersConfirm, requestSoftDeletePapersConfirm } from "./LibraryOrgDialogs";
import { resolveTagDotIndex } from "./libraryRows";
import { refreshDetailView } from "./detailShared";
import { retractionBanner } from "./retractionNotice";

let tagInputPaperId: string | null = null;
let inlineTagInput = "";
let infoMutating = false;

export function resetDetailOverviewDraft(): void {
  tagInputPaperId = null;
  inlineTagInput = "";
  infoMutating = false;
}

registerLibraryScopedReset(resetDetailOverviewDraft);

function syncOverviewState(paper: PaperGetOut): void {
  syncMetadataDraftForPaper(paper);
  if (tagInputPaperId !== paper.id) {
    tagInputPaperId = paper.id;
    inlineTagInput = "";
    infoMutating = false;
  }
}


function applyQuickOrgPatch(paper: PaperGetOut, patch: PaperUpdatePatch): void {
  if (infoMutating || paper.deletedAt != null) return;
  infoMutating = true;
  const startRev = paper.revision;
  void updatePaperMetadata(paper.id, startRev, patch)
    .then((res) => {
      if (res.ok && res.paper) {
        bumpMetadataDraftAfterQuickPatch(res.paper, startRev);
      }
    })
    .finally(() => {
      infoMutating = false;
      refreshDetailView();
    });
}

export function renderOverviewTab(paper: PaperGetOut): TemplateResult {
  syncOverviewState(paper);
  const app = appStore.get();
  const lib = libraryStore.get();
  const { m, locale } = useMessages();
  const isTrashed = paper.deletedAt != null;

  const mainAtt = paper.attachments?.find((a) => a.role === "main");
  const oaEv = paper.openAccessEvidence ?? null;
  const effPrivacyMode = settingsStore.get().privacy?.effectiveMode;
  const privacyBlocksOA =
    paper.private || effPrivacyMode === "offline" || effPrivacyMode === "no_upstream";
  const fetchPdfReason =
    typeof paper.extra?.fetch_pdf_reason === "string" ? paper.extra.fetch_pdf_reason : "";
  const needsReviewReason =
    typeof paper.extra?.needs_review_reason === "string" ? paper.extra.needs_review_reason : "";
  const noteSources = getAttachmentNoteSourceMap(paper);
  const matchedPaperHit = lib.query.trim()
    ? lib.searchHits.find((h) => h.paperId === paper.id)
    : undefined;
  const firstSnippet = matchedPaperHit?.snippets?.[0];

  const revealText =
    app.platform === "mac"
      ? m.detailRevealMac()
      : app.platform === "win"
        ? m.detailRevealWin()
        : m.detailRevealLinux();

  // The row label already says "DOI / arXiv", so a DOI is shown bare (it starts with "10."); only an
  // arXiv id keeps its prefix, to tell the two apart.
  const idDisplay = paper.doi ? paper.doi : paper.arxivId ? `arXiv:${paper.arxivId}` : "";

  const extData = lib.detailExtraction?.extracted ? lib.detailExtraction.data : undefined;
  const cardSummary =
    extData && typeof extData["tldr"] === "string"
      ? extData["tldr"]
      : extData && typeof extData["method"] === "string"
        ? extData["method"]
        : "";

  const extraAtts = (paper.attachments ?? []).filter((a) => a.id !== mainAtt?.id);
  const showDesktopPaths = app.inMyGo && app.canExposePaths;
  const draft = getMetadataEditDraft();
  const activeDraft = draft && draft.paperId === paper.id ? draft : null;
  const assignedColIds = new Set(paper.collections ?? []);
  const flatCols = flattenVisibleTree(
    lib.collections,
    lib.collections.map((c) => c.id),
    compareCollections,
  );
  const unassignedCols = flatCols.filter((row) => !assignedColIds.has(row.item.id));
  const assignedTagNames = new Set((paper.tags ?? []).map((t) => t.name));
  const suggestedTags = lib.tags.filter((t) => !assignedTagNames.has(t.name));
  const agentLabel = paper.private
    ? m.privateAgentBlocked()
    : firstSnippet
      ? m.agentBoxHitLabel()
      : m.agentBoxLibraryLabel();

  return html`
    ${paper.deletedAt != null
      ? html`<div class="warn-box">
          <div class="insp-inline">
            ${icon("trash-2", 16)}
            <strong>${m.navTrash()}</strong>
          </div>
          <div class="sec-ink">
            ${m.trashBannerDesc(formatRelativeTime(paper.deletedAt, locale))}
          </div>
          <div class="insp-inline">
            ${button({
              label: m.toolbarRestore(),
              size: "sm",
              variant: "primary",
              iconName: "rotate-ccw",
              onClick: () => void commitRestorePapers([paper.id]),
            })}
            ${button({
              label: m.trashPurgeBtn(),
              size: "sm",
              variant: "danger",
              iconName: "trash-2",
              onClick: () => void requestPurgePapersConfirm([paper.id]),
            })}
          </div>
        </div>`
      : nothing}

    ${retractionBanner(paper.retraction, m)}
    ${needsOcrNotice(paper)}

    ${firstSnippet
      ? (() => {
          const hitKind = firstSnippet.kind ?? "body";
          return html`<div class="hit-box">
            <div class="insp-inline">
              ${hitKind === "note"
                ? badge({ label: m.detailTabNotes() })
                : hitKind === "abstract"
                  ? badge({ label: m.abstractHeading() })
                  : hitKind === "annotation"
                    ? badge({ label: `${m.detailTabAnnotations()} · ${m.listPageLabel(String(firstSnippet.locator?.page ?? 1))}` })
                    : html`<span class="s-where">
                        ${firstSnippet.section || firstSnippet.locator?.pageLabel || m.matchedHitLabel()}${firstSnippet.locator?.page != null ? ` · ${m.listPageLabel(String(firstSnippet.locator.page))}` : ""}
                      </span>`}
            </div>
            <div>
              ${hitKind === "note" && (!firstSnippet.highlights || firstSnippet.highlights.length === 0)
                ? stripMarkdownSyntax(firstSnippet.text)
                : buildHighlightSlices(firstSnippet.text, firstSnippet.highlights).map((sl) =>
                    sl.mark ? html`<mark class="hit">${sl.text}</mark>` : html`${sl.text}`,
                  )}
            </div>
          </div>`;
        })()
      : nothing}

    ${mainAtt && mainAtt.state === "missing"
      ? html`<div class="warn-box">
          <div class="insp-inline">
            ${icon("circle-x", 16)}
            <strong>${m.missingAttachmentTitle()}</strong>
          </div>
          <div class="sec-ink">${m.missingAttachmentDesc()}</div>
          ${showDesktopPaths && mainAtt.path
            ? html`<div class="mono muted ui-truncate ui-truncate-1" title=${mainAtt.path}>
                ${formatPlatformPath(mainAtt.path, app.platform, true)}
              </div>`
            : nothing}
          ${(app.inMyGo && !isTrashed) || (showDesktopPaths && mainAtt.path)
            ? html`<div class="insp-inline">
                ${app.inMyGo && !isTrashed
                  ? button({
                      label: m.detailRelinkAttachment(),
                      size: "sm",
                      variant: "primary",
                      onClick: () => void handleRelinkAttachment(mainAtt, paper),
                    })
                  : nothing}
                ${showDesktopPaths && mainAtt.path
                  ? button({
                      label: m.filerefCopyPathAria(),
                      size: "sm",
                      variant: "secondary",
                      onClick: async () => {
                        await copyToClipboard(mainAtt.path!);
                        showToast(m.filerefCopied());
                      },
                    })
                  : nothing}
              </div>`
            : nothing}
        </div>`
      : nothing}

    ${!isTrashed && paper.status === "needs_review"
      ? html`<div class="warn-box">
          <div class="insp-inline">
            ${icon("circle-alert", 16)}
            <strong>${m.needsReviewBannerTitle()}</strong>
          </div>
          ${needsReviewReason
            ? html`<div class="sec-ink">${formatNeedsReviewReasonLabel(needsReviewReason, m)}</div>`
            : nothing}
          <div class="insp-inline">
            ${button({
              label: m.candidatesOpenButton(),
              size: "sm",
              variant: "primary",
              iconName: "sparkles",
              onClick: () => openCandidatesDialog(paper.id),
            })}
            ${button({
              label: m.needsReviewConfirmAsIsBtn(),
              size: "sm",
              variant: "secondary",
              iconName: "check",
              onClick: () => void confirmPaperAsOK(paper.id, paper.revision),
            })}
          </div>
        </div>`
      : nothing}

    ${!isTrashed && lib.detailDuplicates.length > 0
      ? html`<div class="warn-box">
          <div class="insp-inline">
            ${icon("git-fork", 16)}
            <strong>${m.mergeDuplicatesBannerTitle(lib.detailDuplicates.length)}</strong>
          </div>
          <div class="insp-stack">
            ${lib.detailDuplicates.map(
              (dup) => html`<div class="insp-inline-nowrap">
                <div class="grow">
                  <div class="ui-truncate ui-truncate-1" title=${sanitizePaperText(dup.title)}>
                    ${sanitizePaperText(dup.title)}
                  </div>
                  <div class="muted">
                    ${[formatDuplicateReasonLabel(dup.reason, m), dup.year].filter(Boolean).join(" · ")}
                  </div>
                </div>
                ${button({
                  label: m.mergeOpenButton(),
                  size: "sm",
                  variant: "secondary",
                  onClick: () => openMergeDialog(paper.id, dup.paperId),
                })}
              </div>`,
            )}
          </div>
        </div>`
      : nothing}

    ${!isTrashed
      ? html`<div class="org-controls-strip">
          ${segmentedControl({
            ariaLabel: m.detailReadStatus(),
            size: "sm",
            value: (paper.readStatus || "unread") as "unread" | "reading" | "read",
            options: [
              { value: "unread", label: m.detailStatusUnread() },
              { value: "reading", label: m.detailStatusReading() },
              { value: "read", label: m.detailStatusRead() },
            ],
            onChange: (next) => {
              if (next === paper.readStatus) return;
              applyQuickOrgPatch(paper, { readStatus: next });
            },
          })}
          <div class="rating-stars" role="group" aria-label=${m.detailRating()} title=${m.detailRatingClearHint()}>
            ${[1, 2, 3, 4, 5].map((star) => {
              const filled = star <= (paper.rating ?? 0);
              return html`<button
                type="button"
                class="star-btn ${filled ? "active" : ""}"
                aria-label=${m.detailRatingAria(star)}
                title=${m.detailRatingAria(star)}
                aria-pressed=${filled ? "true" : "false"}
                @click=${() => applyQuickOrgPatch(paper, { rating: paper.rating === star ? 0 : star })}
              >${icon("star", 14, { filled })}</button>`;
            })}
          </div>
          ${button({
            label: m.detailFlagLabel(),
            iconName: "flag",
            size: "xs",
            variant: "ghost",
            selected: paper.flagged,
            onClick: () => applyQuickOrgPatch(paper, { flagged: !paper.flagged }),
          })}
          ${button({
            label: m.detailPrivateLabel(),
            iconName: "lock",
            size: "xs",
            variant: paper.private ? "agent" : "ghost",
            selected: paper.private,
            onClick: () => applyQuickOrgPatch(paper, { private: !paper.private }),
          })}
        </div>`
      : nothing}

    ${!isTrashed && activeDraft
      ? nothing /* tag and folder changes would bump the revision under the open edit form */
      : propertyList({
          className: "insp-props",
          rows: [
            fieldRow({
              label: m.navTags(),
              value: html`<div class="insp-stack">
                ${(paper.tags ?? []).length > 0
                  ? html`<div class="insp-inline">
                      ${(paper.tags ?? []).map((t, idx) =>
                        tag({
                          label: t.name,
                          colorIndex: resolveTagDotIndex(t.color, idx),
                          removable: !isTrashed,
                          removeLabel: m.detailRemoveTagAria(t.name),
                          onRemove: () => void applyTagsToPapers([paper.id], [], [t.name]),
                        }),
                      )}
                    </div>`
                  : isTrashed
                    ? html`<span class="muted">${m.detailNoTags()}</span>`
                    : nothing}
                ${!isTrashed
                  ? html`<div class="insp-inline-nowrap insp-add">
                      <input
                        type="text"
                        class="ui-input ui-control-xs"
                        list="armari-tag-suggestions"
                        aria-label=${m.detailAddTagPlaceholder()}
                        placeholder=${m.detailAddTagPlaceholder()}
                        .value=${live(inlineTagInput)}
                        @input=${(e: InputEvent) => {
                          inlineTagInput = (e.target as HTMLInputElement).value;
                        }}
                        @keydown=${(e: KeyboardEvent) => {
                          if (e.key === "Enter" && inlineTagInput.trim()) {
                            e.preventDefault();
                            const val = inlineTagInput.trim();
                            inlineTagInput = "";
                            void applyTagsToPapers([paper.id], [val], []);
                          }
                        }}
                      />
                      ${suggestedTags.length > 0
                        ? html`<datalist id="armari-tag-suggestions">
                            ${suggestedTags.map((t) => html`<option value=${t.name}></option>`)}
                          </datalist>`
                        : nothing}
                      ${iconButton({
                        iconName: "plus",
                        size: "xs",
                        ariaLabel: m.detailAddTagBtn(),
                        title: m.detailAddTagBtn(),
                        onClick: () => {
                          const val = inlineTagInput.trim();
                          if (!val) return;
                          inlineTagInput = "";
                          void applyTagsToPapers([paper.id], [val], []);
                        },
                      })}
                    </div>`
                  : nothing}
              </div>`,
            }),
            fieldRow({
              label: m.detailFolders(),
              value: html`<div class="insp-stack">
                ${(paper.collections ?? []).length > 0
                  ? html`<div class="insp-inline">
                      ${(paper.collections ?? []).map((cid) => {
                        const chain = getAncestorChain(lib.collections, cid);
                        const label =
                          chain.length > 0
                            ? chain.map((c) => c.name).join(" / ")
                            : (lib.collections.find((c) => c.id === cid)?.name ?? cid);
                        return tag({
                          label,
                          removable: !isTrashed,
                          removeLabel: m.detailRemoveFromFolderAria(label),
                          onRemove: () => void setCollectionMembershipForPapers([paper.id], cid, "remove"),
                        });
                      })}
                    </div>`
                  : isTrashed || unassignedCols.length === 0
                    ? html`<span class="muted">${m.detailNoFolders()}</span>`
                    : nothing}
                ${!isTrashed && unassignedCols.length > 0
                  ? select({
                      size: "xs",
                      className: "is-quiet insp-add",
                      ariaLabel: m.detailAddToFolderBtn(),
                      value: "",
                      placeholder: m.detailAddToFolderBtn(),
                      options: unassignedCols.map((row) => ({
                        value: row.item.id,
                        label: `${"— ".repeat(row.depth)}${row.item.name}`,
                      })),
                      onChange: (cid) => {
                        if (!cid) return;
                        void setCollectionMembershipForPapers([paper.id], cid, "add");
                      },
                    })
                  : nothing}
              </div>`,
            }),
          ],
        })}

    ${cardSummary
      ? html`<div class="card-callout">
          <div class="insp-inline">
            <strong>${m.detailTabCard()}</strong>
            <span class="grow"></span>
            ${badge({ label: paper.hasFulltext ? m.detailIndexed() : m.detailNotIndexed() })}
          </div>
          <div>${sanitizePaperText(cardSummary)}</div>
        </div>`
      : nothing}

    ${paper.abstract
      ? html`<div class="insp-abstract">
          <div class="insp-abstract-hd">${m.abstractHeading()}</div>
          <div>${sanitizePaperText(paper.abstract)}</div>
        </div>`
      : nothing}

    ${!isTrashed && activeDraft
      ? renderMetadataEditForm(paper, activeDraft)
      : propertyList({
          className: "insp-props",
          rows: [
            ...(paper.venue || paper.venueShort
              ? [fieldRow({ label: m.detailVenue(), value: sanitizePaperText(paper.venue || paper.venueShort) })]
              : []),
            fieldRow({
              label: m.tableColYear(),
              value: paper.year
                ? html`<span class="tnum">${String(paper.year)}</span>`
                : html`<span class="muted">${m.settingsValueNotSet()}</span>`,
            }),
            fieldRow({
              label: "DOI / arXiv",
              mono: Boolean(idDisplay),
              value: idDisplay
                ? html`<span class="ui-truncate ui-truncate-1" title=${idDisplay} data-allow-hash="true">${idDisplay}</span>`
                : html`<span class="muted">${m.settingsValueNotSet()}</span>`,
              actions: idDisplay
                ? iconButton({
                    iconName: "copy",
                    size: "xs",
                    ariaLabel: m.detailCopyIdAria(),
                    title: m.detailCopyIdAria(),
                    onClick: async () => {
                      await copyToClipboard(paper.doi ? paper.doi : (paper.arxivId ?? ""));
                      showToast(m.filerefCopied());
                    },
                  })
                : nothing,
            }),
            fieldRow({
              label: m.detailCitationKey(),
              mono: Boolean(paper.citationKey),
              value:
                paper.citationKey ||
                html`<span
                  class="muted"
                  title=${paper.status === "draft" ? m.detailCitationKeyDraftHint() : nothing}
                >${m.settingsValueNotSet()}</span>`,
              actions: isTrashed
                ? nothing
                : iconButton({
                    iconName: "refresh-cw",
                    size: "xs",
                    ariaLabel: m.regenCiteKeyBtn(),
                    title: paper.citationKey ? m.regenCiteKeyBtn() : m.detailCitationKeyDraftHint(),
                    onClick: () => void regenerateCitationKey(paper.id, paper.revision),
                  }),
            }),
            fieldRow({
              label: m.detailAddedAt(),
              value: html`<span class="tnum">${formatDate(paper.addedAt, locale)}</span>`,
            }),
            ...(mainAtt
              ? [
                  fieldRow({
                    label: showDesktopPaths ? m.localPath() : m.controlledAttachment(),
                    value: renderAttachmentRowActions(mainAtt, paper, revealText, showDesktopPaths),
                  }),
                  fieldRow({
                    label: m.detailSha256(),
                    mono: true,
                    value: html`<span data-allow-hash="true">
                      ${truncate({ text: mainAtt.sha256, mode: "middle", maxChars: 20, mono: true })}
                    </span>`,
                    actions: iconButton({
                      iconName: "copy",
                      size: "xs",
                      ariaLabel: m.filerefCopyHashAria(),
                      onClick: async () => {
                        await copyToClipboard(mainAtt.sha256);
                        showToast(m.filerefCopied());
                      },
                    }),
                  }),
                ]
              : [
                  fieldRow({
                    label: m.detailFiles(),
                    value: html`<span class="muted">${m.detailNoFile()}</span>`,
                  }),
                  fieldRow({
                    label: m.oaEvidenceHeading(),
                    value: oaEv
                      ? html`<div class="insp-stack">
                          <div class="insp-inline">
                            ${badge({
                              label:
                                !oaEv.source || oaEv.source === oaEv.criterion
                                  ? oaEv.criterion
                                  : `${oaEv.source} · ${oaEv.criterion}`,
                              tone: "ok",
                            })}
                            ${!isTrashed
                              ? button({
                                  label: m.oaDownloadPdfBtn(),
                                  iconName: "download",
                                  size: "xs",
                                  variant: "secondary",
                                  disabled: privacyBlocksOA,
                                  title: privacyBlocksOA
                                    ? m.fetchPdfReasonPrivacy()
                                    : `${oaEv.source || "oa"} · ${oaEv.criterion}`,
                                  onClick: () => void downloadOpenAccessPDF(paper.id),
                                })
                              : nothing}
                          </div>
                          <span class="mono muted ui-truncate ui-truncate-1" title=${oaEv.url}>${oaEv.url}</span>
                        </div>`
                      : html`<span class="muted">
                          ${fetchPdfReason ? formatFetchPdfReasonLabel(fetchPdfReason, m) : m.oaNoEvidenceLabel()}
                        </span>`,
                  }),
                ]),
            ...(extraAtts.length > 0 || showDesktopPaths
              ? [
                  fieldRow({
                    label: m.attachmentsSectionTitle(extraAtts.length).replace(/\s*\(\d+\)\s*$/, ""),
                    labelCount: extraAtts.length,
                    value: html`<div class="insp-stack">
                      ${extraAtts.map((att) => {
                        const isMd = isMarkdownAttachment(att);
                        const mappedNoteId = att.sha256 ? noteSources[att.sha256] : undefined;
                        const alreadyConverted = Boolean(
                          mappedNoteId && (paper.notes ?? []).some((n) => n.id === mappedNoteId),
                        );
                        return html`<div class="insp-inline">
                          ${renderAttachmentRowActions(att, paper, revealText, showDesktopPaths)}
                          ${alreadyConverted ? badge({ label: m.attachmentConvertedBadge(), tone: "ok" }) : nothing}
                          ${!isTrashed && isMd
                            ? button({
                                label: m.attachmentConvertToNoteBtn(),
                                iconName: "sticky-note",
                                size: "xs",
                                variant: "ghost",
                                title: m.attachmentConvertKeepSourceHint(),
                                onClick: () => void convertAttachmentToNote(att.id, paper.id),
                              })
                            : nothing}
                        </div>`;
                      })}
                      ${!isTrashed && showDesktopPaths
                        ? html`<div>
                            ${button({
                              label: m.attachmentAttachFileBtn(),
                              iconName: "plus",
                              size: "xs",
                              variant: "ghost",
                              onClick: async () => {
                                const paths = await pickLocalFilesHost();
                                if (paths.length > 0) {
                                  await attachSupplementFiles(paper.id, paths);
                                }
                              },
                            })}
                          </div>`
                        : nothing}
                    </div>`,
                  }),
                ]
              : []),
          ],
        })}

    ${!isTrashed
      ? html`<div class="insp-quiet-actions">
          ${!activeDraft
            ? button({
                label: m.detailEditMetadataBtn(),
                iconName: "sliders-horizontal",
                size: "xs",
                variant: "ghost",
                onClick: () => startPaperMetadataEdit(paper),
              })
            : nothing}
          ${paper.status !== "needs_review"
            ? button({
                label: m.candidatesOpenButton(),
                iconName: "sparkles",
                size: "xs",
                variant: "ghost",
                onClick: () => openCandidatesDialog(paper.id),
              })
            : nothing}
          ${button({
            label: m.mergeOpenButton(),
            iconName: "git-fork",
            size: "xs",
            variant: "ghost",
            onClick: () => openMergeDialog(paper.id, lib.detailDuplicates[0]?.paperId),
          })}
          ${button({
            label: m.detailMoveToTrashBtn(),
            iconName: "trash-2",
            size: "xs",
            variant: "danger",
            onClick: () => void requestSoftDeletePapersConfirm([paper.id]),
          })}
        </div>`
      : nothing}

    <div class="agent-box ${paper.private ? "is-private" : ""}">
      ${icon("terminal", 14)}
      <span class="grow ui-truncate ui-truncate-1" title=${agentLabel}>${agentLabel}</span>
      ${button({
        label: m.copyBtn(),
        variant: "agent",
        size: "sm",
        disabled: paper.private,
        title: paper.private ? m.privateAgentBlocked() : m.copyForAgent(),
        onClick: async () => {
          const text = buildAgentContextMarkdown({
            paper,
            extraction: lib.detailExtraction,
            canExposePaths: app.canExposePaths,
            passageSnippet: firstSnippet
              ? {
                  section: firstSnippet.section,
                  page: firstSnippet.locator?.page,
                  text: firstSnippet.text,
                }
              : null,
          });
          if (!text) {
            showToast(m.privateAgentBlocked(), "warn");
            return;
          }
          await copyToClipboard(text);
          showToast(m.filerefCopied());
        },
      })}
    </div>
  `;
}
