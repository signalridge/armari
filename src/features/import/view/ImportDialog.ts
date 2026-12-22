import { html, nothing, type TemplateResult } from "lit-html";
import "./importDialog.css";
import { formatOpError, getOpClient } from "../../../api/client";
import { isDesktopHost, pickLocalFilesHost } from "../../../api/host";
import type { CreatorInput, ImportItemView } from "../../../api/ops.gen";
import { appStore, closeImportDialog, navigate, showToast, showOpError } from "../../../shell/app";
import { loadLibrary } from "../../library/state";
import { settingsStore } from "../../settings/state";
import { badge } from "../../../ui/badge";
import { button, rowCheck, segmentedControl, textInput } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { select } from "../../../ui/select";
import { tabs } from "../../../ui/tabs";
import { formatCreatorList } from "../../../ui/creators";
import { formatPrivacyModeConsequence, formatPrivacyModeLabel, useMessages } from "../../../i18n/i18n";
import {
  isZoteroImportBusy,
  renderZoteroImportBody,
  renderZoteroImportFooter,
  resetZoteroDraft,
} from "./ZoteroImportSection";

export interface StagedImportItem {
  id: string;
  label: string;
  kind: "pdf" | "doi" | "arxiv" | "pmid" | "bibtex" | "ris" | "endnote" | "csljson" | "url";
  detectedId?: string;
  url?: string;
  cslCount?: number;
  rawPath?: string;
  rawContent?: string;
  selected: boolean;
  isPrivate: boolean;
  outcome?: "imported" | "duplicate" | "failed";
  error?: string;
  /** The entry was imported, but something about it needs attention. */
  warning?: string;
}

export type AttachmentImportPolicy = "managed" | "linked" | "move";

const DOI_RE = /\b(10\.\d{4,9}\/[-._;()/:A-Za-z0-9]+)\b/;
const ARXIV_RE = /(?:arxiv\.org\/(?:abs|pdf)\/|arXiv:)(\d{4}\.\d{4,5}(?:v\d+)?)/i;
const PMID_RE = /^(?:https?:\/\/(?:www\.)?pubmed\.ncbi\.nlm\.nih\.gov\/|pmid\s*:\s*)([1-9]\d{0,11})\/?$/i;
const HTTP_URL_RE = /^https?:\/\/\S+$/i;

export interface ManualUrlFallbackDraft {
  sourceUrl: string;
  title: string;
  authors: string;
  year: string;
  venue: string;
  isPrivate: boolean;
  reason?: string;
}

const importDraft = {
  mode: "standard" as "standard" | "zotero",
  seenOpenSeq: -1,
  items: [] as StagedImportItem[],
  pasteText: "",
  policy: "managed" as AttachmentImportPolicy,
  collectionId: "",
  submitting: false,
  manualFallback: null as ManualUrlFallbackDraft | null,
};

let seqCounter = 1;

function detectCSLJsonCount(raw: string): number {
  try {
    const parsed = JSON.parse(raw) as unknown;
    const isCSLRecord = (v: unknown): boolean =>
      Boolean(
        v &&
          typeof v === "object" &&
          !Array.isArray(v) &&
          ("title" in v || "type" in v || "id" in v || "DOI" in v || "author" in v),
      );
    if (Array.isArray(parsed)) {
      const valid = parsed.filter(isCSLRecord);
      return valid.length > 0 ? valid.length : 0;
    }
    return isCSLRecord(parsed) ? 1 : 0;
  } catch {
    return 0;
  }
}

export function parseStagedInput(raw: string): StagedImportItem[] {
  const trimmed = raw.trim();
  if (!trimmed) return [];

  if (trimmed.startsWith("[") || trimmed.startsWith("{")) {
    const cslCount = detectCSLJsonCount(trimmed);
    if (cslCount > 0) {
      return [
        {
          id: `imp-${seqCounter++}`,
          label: `CSL-JSON (${cslCount})`,
          kind: "csljson",
          cslCount,
          rawContent: trimmed,
          selected: true,
          isPrivate: false,
        },
      ];
    }
  }

  if (/^%0\s+\S/m.test(trimmed)) {
    return [
      {
        id: `imp-${seqCounter++}`,
        label: "EndNote",
        kind: "endnote",
        rawContent: trimmed,
        selected: true,
        isPrivate: false,
      },
    ];
  }
  if (trimmed.includes("@") && trimmed.includes("{")) {
    return [
      {
        id: `imp-${seqCounter++}`,
        label: "BibTeX",
        kind: "bibtex",
        rawContent: trimmed,
        selected: true,
        isPrivate: false,
      },
    ];
  }
  if (/^TY\s+-\s+/m.test(trimmed)) {
    return [
      {
        id: `imp-${seqCounter++}`,
        label: "RIS",
        kind: "ris",
        rawContent: trimmed,
        selected: true,
        isPrivate: false,
      },
    ];
  }

  const lines = trimmed
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);

  return lines.map((line) => {
    const arxiv = ARXIV_RE.exec(line);
    if (arxiv?.[1]) {
      return {
        id: `imp-${seqCounter++}`,
        label: line,
        kind: "arxiv",
        detectedId: `arXiv:${arxiv[1]}`,
        selected: true,
        isPrivate: false,
      };
    }
    const pmid = PMID_RE.exec(line);
    if (pmid?.[1]) {
      return {
        id: `imp-${seqCounter++}`,
        label: line,
        kind: "pmid",
        detectedId: `PMID:${pmid[1]}`,
        selected: true,
        isPrivate: false,
      };
    }
    const doi = DOI_RE.exec(line);
    if (doi?.[1]) {
      return {
        id: `imp-${seqCounter++}`,
        label: line,
        kind: "doi",
        detectedId: doi[1],
        selected: true,
        isPrivate: false,
      };
    }
    if (HTTP_URL_RE.test(line)) {
      return {
        id: `imp-${seqCounter++}`,
        label: line,
        kind: "url",
        url: line,
        selected: true,
        isPrivate: false,
      };
    }
    const name = line.split(/[\\/]/).pop() || line;
    return {
      id: `imp-${seqCounter++}`,
      label: name,
      kind: "pdf",
      rawPath: line,
      selected: true,
      isPrivate: false,
    };
  });
}

/** Why a PDF named by an imported entry could not be attached, if any. */
function attachmentWarning(items: ImportItemView[]): string | undefined {
  return items.find((x) => x.attachmentError)?.attachmentError;
}

function parseManualAuthors(raw: string): CreatorInput[] {
  return raw
    .split(",")
    .map((part) => part.trim())
    .filter(Boolean)
    .map((name) => ({ family: name, literal: name, role: "author" }));
}

export async function submitStagedImports(
  items: StagedImportItem[],
  policy: AttachmentImportPolicy,
  collectionId?: string,
  options?: { defaultPrivate?: boolean },
): Promise<{
  imported: number;
  duplicates: number;
  failed: number;
  errors: string[];
  manualFallback?: ManualUrlFallbackDraft;
}> {
  const client = getOpClient();
  const linkMode = policy === "linked" ? "linked" : "managed";
  const moveSource = policy === "move";
  const targetCollectionId = collectionId?.trim() || undefined;
  const folderDefaultPrivate =
    options?.defaultPrivate ??
    Boolean(
      targetCollectionId &&
        settingsStore.get().collections.find((c) => c.id === targetCollectionId)?.defaultPrivate,
    );
  let imported = 0;
  let duplicates = 0;
  let failed = 0;
  const errors: string[] = [];
  let manualFallback: ManualUrlFallbackDraft | undefined;

  for (const isPrivate of [false, true]) {
    const batch = items.filter((it) => it.kind === "pdf" && (it.isPrivate || folderDefaultPrivate) === isPrivate);
    const filePaths = batch.map((it) => it.rawPath || it.label).filter(Boolean);
    if (filePaths.length > 0) {
      try {
        const res = await client.import.file({
          paths: filePaths,
          linkMode,
          moveSource,
          private: isPrivate,
          collectionId: targetCollectionId,
        });
        imported += res.imported ?? 0;
        duplicates += res.duplicates ?? 0;
        failed += res.failed ?? 0;
        const resItems = res.items ?? [];
        const normPath = (p: string) => p.replace(/\\/g, "/").replace(/\/+$/, "");
        for (const target of batch) {
          const rawKey = normPath(target.rawPath || target.label);
          const matches = resItems.filter((x) => {
            const src = normPath(x.source);
            return src === rawKey || (rawKey.length > 0 && src.startsWith(`${rawKey}/`));
          });
          if (matches.length === 0) {
            if ((res.failed ?? 0) > 0 && (res.imported ?? 0) === 0 && (res.duplicates ?? 0) === 0) {
              target.outcome = "failed";
            } else if ((res.duplicates ?? 0) > 0 && (res.imported ?? 0) === 0 && (res.failed ?? 0) === 0) {
              target.outcome = "duplicate";
              target.selected = false;
            } else {
              target.outcome = "imported";
              target.selected = false;
            }
            continue;
          }
          target.warning = attachmentWarning(matches);
          const errItem = matches.find((x) => Boolean(x.error) || x.outcome === "failed");
          if (errItem) {
            target.outcome = "failed";
            target.error = errItem.error;
            if (errItem.error) errors.push(errItem.error);
          } else if (matches.every((x) => Boolean(x.duplicate) || x.outcome === "duplicate")) {
            target.outcome = "duplicate";
            target.selected = false;
          } else {
            target.outcome = "imported";
            target.selected = false;
          }
        }
      } catch (err) {
        const msg = formatOpError(err);
        failed += filePaths.length;
        errors.push(msg);
        for (const target of batch) {
          target.outcome = "failed";
          target.error = msg;
        }
      }
    }
  }

  for (const it of items) {
    const itemPrivate = it.isPrivate || folderDefaultPrivate;
    if (it.kind === "doi" || it.kind === "arxiv" || it.kind === "pmid") {
      const identifier = it.detectedId || it.label;
      try {
        const res = await client.import.identifier({
          identifier,
          private: itemPrivate,
          collectionId: targetCollectionId,
        });
        if (res.duplicate) {
          duplicates += 1;
          it.outcome = "duplicate";
          it.selected = false;
        } else {
          imported += 1;
          it.outcome = "imported";
          it.selected = false;
        }
      } catch (err) {
        const msg = formatOpError(err);
        failed += 1;
        errors.push(msg);
        it.outcome = "failed";
        it.error = msg;
      }
    } else if (it.kind === "bibtex" || it.kind === "ris" || it.kind === "endnote" || it.kind === "csljson") {
      try {
        const res = await client.import.bibliography({
          content: it.rawContent ?? "",
          format: it.kind,
          private: itemPrivate,
          collectionId: targetCollectionId,
        });
        imported += res.imported ?? 0;
        duplicates += res.duplicates ?? 0;
        failed += res.failed ?? 0;
        it.warning = attachmentWarning(res.items ?? []);
        if ((res.failed ?? 0) > 0) {
          it.outcome = "failed";
          it.error = res.items?.find((x) => x.error)?.error;
          if (it.error) errors.push(it.error);
        } else if ((res.duplicates ?? 0) > 0 && (res.imported ?? 0) === 0) {
          it.outcome = "duplicate";
          it.selected = false;
        } else {
          it.outcome = "imported";
          it.selected = false;
        }
      } catch (err) {
        const msg = formatOpError(err);
        failed += 1;
        errors.push(msg);
        it.outcome = "failed";
        it.error = msg;
      }
    } else if (it.kind === "url") {
      const pageUrl = it.url || it.label;
      if (itemPrivate) {
        try {
          await client.paper.create({
            title: pageUrl,
            url: pageUrl,
            status: "draft",
            type: "article",
            private: true,
            collections: targetCollectionId ? [targetCollectionId] : undefined,
          });
          imported += 1;
          it.outcome = "imported";
          it.selected = false;
        } catch (err) {
          const msg = formatOpError(err);
          failed += 1;
          errors.push(msg);
          it.outcome = "failed";
          it.error = msg;
        }
        continue;
      }
      try {
        const scraped = await client.scrape.site({ url: pageUrl });
        const cand = scraped.candidate;
        if (!cand?.title?.trim()) {
          const reason = scraped.warnings?.join("; ") || "incomplete metadata";
          failed += 1;
          errors.push(reason);
          it.outcome = "failed";
          it.error = reason;
          manualFallback = {
            sourceUrl: pageUrl,
            title: "",
            authors: formatCreatorList(cand?.creators),
            year: cand?.year ? String(cand.year) : "",
            venue: cand?.venueShort || cand?.venue || "",
            isPrivate: itemPrivate,
            reason,
          };
          continue;
        }
        const candDoi = cand.doi?.trim();
        const candArxiv = cand.arxivId?.trim();
        if (candDoi || candArxiv) {
          const identifier = candDoi || `arXiv:${candArxiv}`;
          const res = await client.import.identifier({
            identifier,
            private: itemPrivate,
            collectionId: targetCollectionId,
          });
          if (res.duplicate) {
            duplicates += 1;
            it.outcome = "duplicate";
            it.selected = false;
          } else {
            if (cand.candidateToken && cand.openAccessPdfUrl && !candArxiv && res.paper?.id) {
              await client.scrape
                .apply({
                  paper: { id: res.paper.id },
                  source: "site",
                  candidateToken: cand.candidateToken,
                  status: "ok",
                })
                .catch(() => {});
            }
            imported += 1;
            it.outcome = "imported";
            it.selected = false;
          }
          continue;
        }
        // No DOI/arXiv: create a minimal draft, then apply the verified scrape.site candidate so
        // openAccessPdfUrl (JobFetchPDF), field provenance ("site"), and the pipeline run.
        const created = await client.paper.create({
          status: "draft",
          type: cand.type || "article",
          title: cand.title.trim(),
          url: cand.url || pageUrl,
          collections: targetCollectionId ? [targetCollectionId] : undefined,
        });
        let applied = false;
        if (cand.candidateToken) {
          // An expired token must not leave an empty draft behind: fill it in from the candidate.
          applied = await client.scrape
            .apply({
              paper: { id: created.id },
              source: "site",
              candidateToken: cand.candidateToken,
              overwriteUser: true,
              status: "ok",
            })
            .then(
              () => true,
              () => false,
            );
        }
        if (!applied) {
          await client.paper.update({
            selector: { id: created.id },
            expectedRevision: created.revision,
            status: "ok",
            type: cand.type || "article",
            title: cand.title.trim(),
            abstract: cand.abstract || undefined,
            year: cand.year ?? undefined,
            date: cand.date || undefined,
            venue: cand.venue || undefined,
            venueShort: cand.venueShort || undefined,
            volume: cand.volume || undefined,
            issue: cand.issue || undefined,
            pages: cand.pages || undefined,
            publisher: cand.publisher || undefined,
            pmid: cand.pmid || undefined,
            url: cand.url || pageUrl,
            language: cand.language || undefined,
            creators: cand.creators,
          });
        }
        imported += 1;
        it.outcome = "imported";
        it.selected = false;
      } catch (err) {
        const msg = formatOpError(err);
        failed += 1;
        errors.push(msg);
        it.outcome = "failed";
        it.error = msg;
        manualFallback = {
          sourceUrl: pageUrl,
          title: "",
          authors: "",
          year: "",
          venue: "",
          isPrivate: itemPrivate,
          reason: msg,
        };
      }
    }
  }

  return { imported, duplicates, failed, errors, manualFallback };
}

function syncExternalStagedPaths(): void {
  const staged = appStore.get().importStagedPaths;
  if (staged.length === 0) return;
  const existingPaths = new Set(importDraft.items.map((i) => i.rawPath || i.label));
  for (const p of staged) {
    const name = p.split(/[\\/]/).pop() || p;
    if (!existingPaths.has(p) && !existingPaths.has(name)) {
      importDraft.items.push({
        id: `imp-${seqCounter++}`,
        label: name,
        kind: "pdf",
        rawPath: p,
        selected: true,
        isPrivate: false,
      });
    }
  }
}

export function renderImportDialog(onRefresh: () => void): TemplateResult | typeof nothing {
  const app = appStore.get();
  if (!app.importOpen) {
    importDraft.seenOpenSeq = -1;
    return nothing;
  }

  if (importDraft.seenOpenSeq !== app.importOpenSeq) {
    importDraft.seenOpenSeq = app.importOpenSeq;
    importDraft.mode = app.importInitialTab === "zotero" ? "zotero" : "standard";
  }

  syncExternalStagedPaths();

  const settings = settingsStore.get();
  const { m } = useMessages();
  const isWeb = app.headless || !app.canExposePaths || !isDesktopHost();
  const selectedCol = settings.collections.find((c) => c.id === importDraft.collectionId);
  const effectiveDefaultPrivate = Boolean(selectedCol?.defaultPrivate);
  const selectedItems = importDraft.items.filter((i) => i.selected);
  const privateCount = selectedItems.filter((i) => i.isPrivate || effectiveDefaultPrivate).length;
  const modeLabel = formatPrivacyModeLabel(settings.privacy?.effectiveMode, m);
  const modeConsequence = formatPrivacyModeConsequence(settings.privacy?.effectiveMode, m);
  const isBusy = importDraft.submitting || (importDraft.mode === "zotero" && isZoteroImportBusy());

  const stagePaste = () => {
    if (!importDraft.pasteText.trim()) return;
    importDraft.items = [...importDraft.items, ...parseStagedInput(importDraft.pasteText)];
    importDraft.pasteText = "";
    onRefresh();
  };

  const resetAndClose = () => {
    importDraft.seenOpenSeq = -1;
    importDraft.mode = "standard";
    importDraft.items = [];
    importDraft.pasteText = "";
    importDraft.collectionId = "";
    importDraft.submitting = false;
    importDraft.manualFallback = null;
    resetZoteroDraft();
    closeImportDialog();
  };

  const dlgTitle =
    importDraft.mode === "zotero"
      ? m.importTabZotero()
      : importDraft.items.length > 0
        ? m.importDialogTitle(importDraft.items.length)
        : m.importTitle();

  const modeSwitcher = tabs<"standard" | "zotero">({
    ariaLabel: m.importTitle(),
    variant: "underline",
    activeId: importDraft.mode,
    items: [
      { id: "standard", label: m.importTabStandard(), iconName: "file-text", disabled: isBusy },
      { id: "zotero", label: m.importTabZotero(), iconName: "database", disabled: isBusy },
    ],
    onChange: (next) => {
      if (isBusy) return;
      importDraft.mode = next;
      onRefresh();
    },
  });

  const standardContent = html`<div class="dlg-stack">
    <div class="import-drop-zone">
      <textarea
        rows="2"
        class="import-paste-area"
        data-dialog-focus
        aria-label=${m.importPastePlaceholder()}
        .value=${importDraft.pasteText}
        placeholder=${m.importPastePlaceholder()}
        ?disabled=${importDraft.submitting}
        @input=${(e: InputEvent) => {
          importDraft.pasteText = (e.target as HTMLTextAreaElement).value;
          onRefresh();
        }}
        @keydown=${(e: KeyboardEvent) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && importDraft.pasteText.trim()) {
            e.preventDefault();
            stagePaste();
          }
        }}
      ></textarea>
      <div class="import-drop-actions">
        ${importDraft.pasteText.trim()
          ? button({
              label: m.importRecognizeBtn(),
              size: "sm",
              variant: "secondary",
              disabled: importDraft.submitting,
              onClick: stagePaste,
            })
          : nothing}
        ${!isWeb
          ? button({
              label: m.importPickFiles(),
              size: "sm",
              variant: "secondary",
              iconName: "folder",
              disabled: importDraft.submitting,
              onClick: async () => {
                const paths = await pickLocalFilesHost();
                if (paths.length > 0) {
                  importDraft.items = [...importDraft.items, ...parseStagedInput(paths.join("\n"))];
                  onRefresh();
                }
              },
            })
          : nothing}
      </div>
    </div>

    <div class="dlg-note">${isWeb ? m.importWebPasteOnlyNote() : m.importDropHint()}</div>

    ${settings.collections.length > 0
      ? html`<div class="import-target-bar">
          <span class="dlg-label">${m.importTargetFolderLabel()}</span>
          ${select({
            size: "sm",
            className: "import-target-select",
            ariaLabel: m.importTargetFolderLabel(),
            value: importDraft.collectionId,
            disabled: importDraft.submitting,
            options: [
              { value: "", label: m.importNoFolderOption() },
              ...settings.collections.map((c) => ({ value: c.id, label: c.name })),
            ],
            onChange: (next) => {
              importDraft.collectionId = next;
              onRefresh();
            },
          })}
          ${effectiveDefaultPrivate
            ? badge({ label: m.settingsDefaultPrivateToggle(), tone: "agent" })
            : nothing}
        </div>`
      : nothing}

    ${importDraft.items.length > 0
      ? html`<div class="import-staged-box ui-list is-divided">
          ${importDraft.items.map((item) => {
            const isPriv = item.isPrivate || effectiveDefaultPrivate;
            return html`<div
              class="ui-list-item imp-row ${item.outcome === "duplicate" ? "is-dup" : ""} ${isPriv ? "is-priv" : ""}"
            >
              ${rowCheck({
                checked: item.selected,
                ariaLabel: m.importSelectItemAria(),
                disabled: importDraft.submitting,
                onClick: () => {
                  item.selected = !item.selected;
                  onRefresh();
                },
              })}

              <div class="import-entry-main">
                <div class="import-entry-title ui-truncate ui-truncate-1" title=${item.label}>
                  ${item.label}
                </div>
                ${item.detectedId || item.error
                  ? html`<div class="mono dlg-note" data-allow-hash="true">
                      ${item.detectedId ? item.detectedId : nothing}
                      ${item.detectedId && item.error ? " · " : nothing}
                      ${item.error ? html`<span class="dlg-error">${item.error}</span>` : nothing}
                    </div>`
                  : nothing}
                ${item.warning
                  ? html`<div class="dlg-note" role="status">${m.importAttachmentFailed(item.warning)}</div>`
                  : nothing}
              </div>

              <div>
                ${item.outcome === "imported"
                  ? badge({ label: m.importOutcomeImported(), tone: "ok" })
                  : item.outcome === "duplicate"
                    ? badge({ label: m.importOutcomeDuplicate(), tone: "warn" })
                    : item.outcome === "failed"
                      ? badge({ label: m.importOutcomeFailed(), tone: "danger" })
                      : isPriv
                        ? badge({ label: m.importPrivateZeroOutbound(), tone: "agent" })
                        : item.kind === "csljson"
                          ? badge({ label: m.importFormatCslJson(item.cslCount ?? 1), tone: "accent" })
                          : item.kind === "url"
                            ? badge({ label: "URL", tone: "accent" })
                            : item.detectedId
                              ? badge({
                                  label:
                                    item.kind === "arxiv"
                                      ? m.importArxivBadge()
                                      : item.kind === "pmid"
                                        ? m.importPmidBadge()
                                        : m.importDoiBadge(),
                                  tone: "ok",
                                })
                              : badge({ label: item.kind.toUpperCase(), tone: "accent" })}
              </div>

              ${button({
                label: isPriv ? m.importMarkedPrivate() : m.importMarkPrivate(),
                iconName: "lock",
                size: "xs",
                variant: isPriv ? "agent" : "ghost",
                selected: isPriv,
                disabled: importDraft.submitting,
                onClick: () => {
                  item.isPrivate = !item.isPrivate;
                  onRefresh();
                },
              })}
            </div>`;
          })}
        </div>`
      : nothing}

    ${importDraft.manualFallback
      ? html`<div class="warn-box">
          <strong>${m.importSiteScrapeFailed()}</strong>
          <div class="mono dlg-note">${importDraft.manualFallback.sourceUrl}</div>
          ${importDraft.manualFallback.reason
            ? html`<div class="dlg-error" role="alert">${importDraft.manualFallback.reason}</div>`
            : nothing}
          <div class="import-manual-grid">
            ${textInput({
              value: importDraft.manualFallback.title,
              placeholder: m.importManualTitleLabel(),
              ariaLabel: m.importManualTitleLabel(),
              onInput: (v) => {
                if (importDraft.manualFallback) importDraft.manualFallback.title = v;
              },
            })}
            ${textInput({
              value: importDraft.manualFallback.authors,
              placeholder: m.importManualAuthorsLabel(),
              ariaLabel: m.importManualAuthorsLabel(),
              onInput: (v) => {
                if (importDraft.manualFallback) importDraft.manualFallback.authors = v;
              },
            })}
            ${textInput({
              value: importDraft.manualFallback.year,
              placeholder: m.importManualYearLabel(),
              ariaLabel: m.importManualYearLabel(),
              onInput: (v) => {
                if (importDraft.manualFallback) importDraft.manualFallback.year = v;
              },
            })}
            ${textInput({
              value: importDraft.manualFallback.venue,
              placeholder: m.importManualVenueLabel(),
              ariaLabel: m.importManualVenueLabel(),
              onInput: (v) => {
                if (importDraft.manualFallback) importDraft.manualFallback.venue = v;
              },
            })}
          </div>
          <div class="dlg-inline">
            <span class="grow"></span>
            ${button({
              label: m.importManualCreateBtn(),
              size: "sm",
              variant: "primary",
              onClick: async () => {
                const fb = importDraft.manualFallback;
                if (!fb || !fb.title.trim()) return;
                try {
                  const yr = Number.parseInt(fb.year, 10);
                  await getOpClient().paper.create({
                    status: "draft",
                    type: "article",
                    title: fb.title.trim(),
                    url: fb.sourceUrl,
                    venue: fb.venue.trim() || undefined,
                    year: Number.isFinite(yr) && yr > 0 ? yr : undefined,
                    creators: parseManualAuthors(fb.authors),
                    private: fb.isPrivate || effectiveDefaultPrivate,
                    collections: importDraft.collectionId ? [importDraft.collectionId] : undefined,
                  });
                  importDraft.manualFallback = null;
                  void loadLibrary(true);
                  resetAndClose();
                } catch (err) {
                  showOpError(err, "danger");
                }
              },
            })}
          </div>
        </div>`
      : nothing}

    ${!isWeb
      ? html`<div class="import-policy-bar">
          <span class="dlg-label">${m.importStorageLabel()}</span>
          ${segmentedControl({
            ariaLabel: m.importStorageLabel(),
            size: "sm",
            value: importDraft.policy,
            options: [
              { value: "managed", label: m.importPolicyManaged() },
              { value: "linked", label: m.importPolicyLinked() },
              { value: "move", label: m.importPolicyMove() },
            ],
            onChange: (next) => {
              importDraft.policy = next;
              onRefresh();
            },
          })}
          <span class="grow"></span>
          <span class="dlg-note">${m.importPolicyMoveHint()}</span>
        </div>`
      : nothing}
  </div>`;

  const standardFooter = html`
    <span class="dlg-note">
      ${m.importSelectionSummary(selectedItems.length, privateCount)}
    </span>
    <span class="grow"></span>
    ${button({
      label: m.settingsCancel(),
      variant: "secondary",
      disabled: importDraft.submitting,
      onClick: resetAndClose,
    })}
    ${button({
      label: importDraft.submitting
        ? m.importSubmittingLabel()
        : selectedItems.length > 0
          ? m.importConfirmCountBtn(selectedItems.length)
          : m.importTitle(),
      variant: "primary",
      iconName: selectedItems.length > 0 && !importDraft.submitting ? "check" : undefined,
      disabled: selectedItems.length === 0 || importDraft.submitting,
      onClick: async () => {
        importDraft.submitting = true;
        importDraft.manualFallback = null;
        onRefresh();
        try {
          const summary = await submitStagedImports(
            selectedItems,
            importDraft.policy,
            importDraft.collectionId || undefined,
          );
          showToast(
            m.importBatchSummary(summary.imported, summary.duplicates, summary.failed),
            summary.failed > 0 ? "warn" : "ok",
            4000,
          );
          if (summary.imported > 0) {
            void loadLibrary(true);
          }
          if (summary.manualFallback) {
            importDraft.manualFallback = summary.manualFallback;
            importDraft.submitting = false;
            onRefresh();
            return;
          }
          if (summary.failed === 0 && summary.errors.length === 0 && !selectedItems.some((i) => i.warning)) {
            resetAndClose();
          } else {
            importDraft.submitting = false;
            onRefresh();
          }
        } catch (err) {
          importDraft.submitting = false;
          showOpError(err, "danger", 4200);
          onRefresh();
        }
      },
    })}
  `;

  const subtitle = html`<span class="import-privacy-desc">
    <span>${modeConsequence ? `${modeLabel}: ${modeConsequence}` : modeLabel}</span>
    <button
      type="button"
      class="import-privacy-link"
      @click=${() => {
        resetAndClose();
        navigate({ name: "settings", section: "privacy" });
      }}
    >${m.settingsNavPrivacy()}</button>
  </span>`;

  const content = html`<div class="dlg-stack">
    ${modeSwitcher}
    ${importDraft.mode === "zotero" ? renderZoteroImportBody(onRefresh) : standardContent}
  </div>`;

  const footer =
    importDraft.mode === "zotero"
      ? renderZoteroImportFooter(onRefresh, resetAndClose)
      : standardFooter;

  return dialog({
    open: true,
    title: dlgTitle,
    description: subtitle,
    ariaLabel: dlgTitle,
    closeLabel: m.dismissBtn(),
    size: "lg",
    onClose: isBusy ? undefined : resetAndClose,
    content,
    footer,
  });
}
