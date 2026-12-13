import { html, nothing, type TemplateResult } from "lit-html";
import "./card.css";
import type {
  ExtractionAnnotationView,
  ExtractionEditView,
  ExtractionEvidenceView,
  ExtractionViewOut,
  PaperGetOut,
} from "../../../api/ops.gen";
import {
  addCardEdit,
  DEFAULT_EXTRACTION_SCHEMA_ID,
  discardCardEdit,
  exportCard,
  extractionErrorKey,
  extractionStore,
  keepCardEdit,
  loadExtractionSchemas,
  removeCardEdit,
  runPaperExtraction,
  selectExtractionSchema,
  setCardEdit,
} from "../state/extraction";
import { libraryStore } from "../../library/state";
import { settingsStore } from "../../settings/state";
import { navigate } from "../../../shell/app";
import { badge } from "../../../ui/badge";
import { button, emptyState, textarea, textInput } from "../../../ui/controls";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { formatRelativeTime } from "../../../ui/format";
import {
  formatExtractionMessage,
  formatExtractionSchemaName,
  useMessages,
} from "../../../i18n/i18n";
import type { Messages } from "../../../locales";
import {
  renderDatasetsSection,
  renderEvidenceBadge,
  renderEvidenceControls,
  renderKeywordsSection,
  renderMethodsSection,
  renderResultsSection,
  type CardEditorSession,
  type CardSectionHelpers,
} from "./CardTabSections";

export { renderEvidenceBadge };

const PAPER_TYPES = [
  "method",
  "empirical",
  "survey",
  "benchmark",
  "theory",
  "system",
  "position",
  "other",
] as const;

export function paperTypeLabel(value: string, m: Messages): string {
  switch (value) {
    case "method":
      return m.cardPaperTypeMethod();
    case "empirical":
      return m.cardPaperTypeEmpirical();
    case "survey":
      return m.cardPaperTypeSurvey();
    case "benchmark":
      return m.cardPaperTypeBenchmark();
    case "theory":
      return m.cardPaperTypeTheory();
    case "system":
      return m.cardPaperTypeSystem();
    case "position":
      return m.cardPaperTypePosition();
    case "other":
      return m.cardPaperTypeOther();
    default:
      return value;
  }
}

const session: CardEditorSession = {
  paperId: null,
  schemaId: DEFAULT_EXTRACTION_SCHEMA_ID,
  editingPath: null,
  draftScalar: "",
  draftObj: {},
  addingField: null,
  addDraft: {},
  newKeyword: "",
  showNoQuoteResults: false,
};

let addSeq = 0;

function nextAddKey(
  ext: ExtractionViewOut,
  dbField: string,
  items: Array<Record<string, unknown>> = [],
): string {
  const used = new Set<string>();
  for (const item of items) {
    if (typeof item.k === "string" && item.k) used.add(item.k);
  }
  const prefix = `${dbField}[k=`;
  for (const ed of ext.edits ?? []) {
    if (ed.path.startsWith(prefix)) {
      const end = ed.path.indexOf("]", prefix.length);
      if (end > prefix.length) used.add(ed.path.slice(prefix.length, end));
    }
  }
  let key = "";
  do {
    addSeq++;
    const rand = Math.floor(Math.random() * 0xffffff)
      .toString(16)
      .padStart(6, "0");
    key = `u_${addSeq.toString(36)}_${rand}`;
  } while (used.has(key));
  return key;
}

export function resetCardTabSessionForTests(): void {
  addSeq = 0;
  session.paperId = null;
  session.schemaId = DEFAULT_EXTRACTION_SCHEMA_ID;
  session.editingPath = null;
  session.draftScalar = "";
  session.draftObj = {};
  session.addingField = null;
  session.addDraft = {};
  session.newKeyword = "";
  session.showNoQuoteResults = false;
}

function syncSession(paperId: string, schemaId: string): void {
  if (session.paperId !== paperId || session.schemaId !== schemaId) {
    session.paperId = paperId;
    session.schemaId = schemaId;
    session.editingPath = null;
    session.draftScalar = "";
    session.draftObj = {};
    session.addingField = null;
    session.addDraft = {};
    session.newKeyword = "";
    session.showNoQuoteResults = false;
  }
}

function refreshView(): void {
  extractionStore.update((s) => ({ ...s }));
}

function checkRank(check: string | undefined): number {
  switch (check) {
    case "confirmed":
      return 4;
    case "value_in_quote":
      return 3;
    case "quote_found":
      return 2;
    case "no_quote":
      return 1;
    default:
      return 0;
  }
}

function findEvidenceForPath(
  evidence: ExtractionEvidenceView[] | undefined,
  path: string,
): ExtractionEvidenceView | undefined {
  if (!evidence || evidence.length === 0) return undefined;
  let best: ExtractionEvidenceView | undefined;
  const prefix = `${path}.`;
  for (const ev of evidence) {
    if (ev.path !== path && !ev.path.startsWith(prefix)) continue;
    if (!best) {
      best = ev;
      continue;
    }
    const rEv = checkRank(ev.check);
    const rBest = checkRank(best.check);
    if (rEv > rBest || (rEv === rBest && ev.locator?.attachmentId && !best.locator?.attachmentId)) {
      best = ev;
    }
  }
  return best;
}

function findAnnotationForPath(
  anns: ExtractionAnnotationView[] | undefined,
  path: string,
): ExtractionAnnotationView | undefined {
  if (!anns || anns.length === 0) return undefined;
  return anns.find((a) => a.path === path);
}

function isSafeHttpUrl(raw: string): boolean {
  try {
    const u = new URL(raw.trim());
    return u.protocol === "http:" || u.protocol === "https:";
  } catch {
    return false;
  }
}

function itemPath(dbField: string, item: Record<string, unknown>, idx: number): string {
  const k = typeof item.k === "string" && item.k ? item.k : "";
  return k ? `${dbField}[k=${k}]` : `${dbField}[${idx}]`;
}

const sectionHelpers: CardSectionHelpers = {
  session,
  refreshView,
  nextAddKey,
  itemPath,
  findEvidenceForPath,
  findAnnotationForPath,
};

function renderScalarField(params: {
  paper: PaperGetOut;
  ext: ExtractionViewOut;
  schemaId: string;
  label: string;
  dbPath: string;
  value: string;
  kind?: "textarea" | "text" | "select" | "url";
  busy: boolean;
}): TemplateResult {
  const { paper, ext, schemaId, label, dbPath, value, kind = "textarea", busy } = params;
  const { m } = useMessages();
  const schemaVersion = ext.schemaVersion || 1;
  const ev = findEvidenceForPath(ext.evidence, dbPath);
  const ann = findAnnotationForPath(ext.itemAnnotations, dbPath);
  const isEditing = session.editingPath === dbPath;

  return html`<div class="card-scalar-box" data-card-path=${dbPath}>
    <div class="insp-inline">
      <span class="card-scalar-label">${label}</span>
      <span class="grow"></span>
      ${!isEditing
        ? html`
            ${button({
              label: m.toolbarEdit(),
              size: "xs",
              variant: "ghost",
              disabled: busy,
              onClick: () => {
                session.editingPath = dbPath;
                session.draftScalar = value;
                refreshView();
              },
            })}
            ${value
              ? button({
                  label: m.readerNotesDeleteShort(),
                  size: "xs",
                  variant: "danger",
                  disabled: busy,
                  onClick: () =>
                    void removeCardEdit(paper.id, paper.revision, schemaVersion, dbPath, schemaId),
                })
              : nothing}
          `
        : nothing}
    </div>
    ${isEditing
      ? html`<div class="insp-stack">
          ${kind === "select"
            ? select({
                size: "sm",
                ariaLabel: label,
                value: session.draftScalar,
                disabled: busy,
                options: [
                  { value: "", label: m.settingsValueNotSet() },
                  ...PAPER_TYPES.map((pt) => ({ value: pt, label: paperTypeLabel(pt, m) })),
                ],
                onChange: (next) => {
                  session.draftScalar = next;
                },
              })
            : kind === "textarea"
              ? textarea({
                  ariaLabel: label,
                  rows: 3,
                  value: session.draftScalar,
                  disabled: busy,
                  onInput: (val) => {
                    session.draftScalar = val;
                  },
                })
              : textInput({
                  size: "sm",
                  ariaLabel: label,
                  value: session.draftScalar,
                  disabled: busy,
                  onInput: (val) => {
                    session.draftScalar = val;
                  },
                })}
          <div class="insp-inline">
            <span class="grow"></span>
            ${button({
              label: m.settingsCancel(),
              size: "xs",
              variant: "ghost",
              disabled: busy,
              onClick: () => {
                session.editingPath = null;
                refreshView();
              },
            })}
            ${button({
              label: m.settingsSaveBtn(),
              size: "sm",
              variant: "primary",
              disabled: busy,
              onClick: async () => {
                const ok = await setCardEdit(
                  paper.id,
                  paper.revision,
                  schemaVersion,
                  dbPath,
                  session.draftScalar.trim(),
                  null,
                  schemaId,
                );
                if (ok) {
                  session.editingPath = null;
                  refreshView();
                }
              },
            })}
          </div>
        </div>`
      : html`<div class="card-scalar-val">
          ${value
            ? kind === "url" && isSafeHttpUrl(value)
              ? html`<a class="mono card-link" href=${value} target="_blank" rel="noopener noreferrer">${sanitizePaperText(value)}</a>`
              : kind === "select"
                ? badge({ label: sanitizePaperText(paperTypeLabel(value, m)) })
                : sanitizePaperText(value)
            : html`<span class="muted">${m.settingsValueNotSet()}</span>`}
        </div>`}
    ${value || ev || ann
      ? renderEvidenceControls({
          paper,
          schemaId,
          schemaVersion,
          path: dbPath,
          ev,
          ann,
          busy,
        })
      : nothing}
  </div>`;
}

function renderKeyedTextSection(params: {
  paper: PaperGetOut;
  ext: ExtractionViewOut;
  schemaId: string;
  heading: string;
  dbField: "contributions" | "limitations" | "future_work";
  items: Array<Record<string, unknown>>;
  addLabel: string;
  busy: boolean;
}): TemplateResult {
  const { paper, ext, schemaId, heading, dbField, items, addLabel, busy } = params;
  const { m } = useMessages();
  const schemaVersion = ext.schemaVersion || 1;
  const isAdding = session.addingField === dbField;

  return html`<section class="card-section">
    <div class="card-section-hd">
      <span>${heading}</span>
      ${items.length > 0 ? html`<span class="tnum muted">${items.length}</span>` : nothing}
      <span class="grow"></span>
      ${button({
        label: addLabel,
        iconName: "plus",
        size: "xs",
        variant: "ghost",
        disabled: busy,
        onClick: () => {
          session.addingField = isAdding ? null : dbField;
          session.addDraft = { text: "" };
          refreshView();
        },
      })}
    </div>
    ${isAdding
      ? html`<div class="card-inline-form">
          ${textarea({
            rows: 2,
            ariaLabel: heading,
            placeholder: heading,
            value: String(session.addDraft.text ?? ""),
            disabled: busy,
            onInput: (val) => {
              session.addDraft = { ...session.addDraft, text: val };
            },
          })}
          <div class="insp-inline">
            <span class="grow"></span>
            ${button({
              label: m.settingsCancel(),
              size: "xs",
              variant: "ghost",
              disabled: busy,
              onClick: () => {
                session.addingField = null;
                refreshView();
              },
            })}
            ${button({
              label: m.settingsSaveBtn(),
              size: "sm",
              variant: "primary",
              disabled: busy,
              onClick: async () => {
                const text = String(session.addDraft.text ?? "").trim();
                if (!text) return;
                const k = nextAddKey(ext, dbField, items);
                const ok = await addCardEdit(
                  paper.id,
                  paper.revision,
                  schemaVersion,
                  `${dbField}[k=${k}]`,
                  { k, text },
                  null,
                  schemaId,
                );
                if (ok) {
                  session.addingField = null;
                  refreshView();
                }
              },
            })}
          </div>
        </div>`
      : nothing}
    ${items.length === 0
      ? html`<div class="muted">${m.settingsValueNotSet()}</div>`
      : items.map((item, idx) => {
          const path = itemPath(dbField, item, idx);
          const text = typeof item.text === "string" ? item.text : "";
          const ev = findEvidenceForPath(ext.evidence, path);
          const ann = findAnnotationForPath(ext.itemAnnotations, path);
          const isEditing = session.editingPath === path;

          return html`<div class="card-entry-box" data-card-path=${path}>
            <div class="insp-inline-nowrap">
              <div class="grow">
                ${isEditing
                  ? html`<div class="insp-stack">
                      ${textarea({
                        rows: 2,
                        ariaLabel: heading,
                        value: String(session.draftObj.text ?? ""),
                        disabled: busy,
                        onInput: (val) => {
                          session.draftObj = { ...session.draftObj, text: val };
                        },
                      })}
                      <div class="insp-inline">
                        <span class="grow"></span>
                        ${button({
                          label: m.settingsCancel(),
                          size: "xs",
                          variant: "ghost",
                          disabled: busy,
                          onClick: () => {
                            session.editingPath = null;
                            refreshView();
                          },
                        })}
                        ${button({
                          label: m.settingsSaveBtn(),
                          size: "sm",
                          variant: "primary",
                          disabled: busy,
                          onClick: async () => {
                            const nextText = String(session.draftObj.text ?? "").trim();
                            if (!nextText) return;
                            const ok = await setCardEdit(
                              paper.id,
                              paper.revision,
                              schemaVersion,
                              `${path}.text`,
                              nextText,
                              null,
                              schemaId,
                            );
                            if (ok) {
                              session.editingPath = null;
                              refreshView();
                            }
                          },
                        })}
                      </div>
                    </div>`
                  : sanitizePaperText(text)}
              </div>
              ${!isEditing
                ? html`<div class="insp-inline">
                    ${button({
                      label: m.toolbarEdit(),
                      size: "xs",
                      variant: "ghost",
                      disabled: busy,
                      onClick: () => {
                        session.editingPath = path;
                        session.draftObj = { text };
                        refreshView();
                      },
                    })}
                    ${button({
                      label: m.readerNotesDeleteShort(),
                      size: "xs",
                      variant: "danger",
                      disabled: busy,
                      onClick: () =>
                        void removeCardEdit(paper.id, paper.revision, schemaVersion, path, schemaId),
                    })}
                  </div>`
                : nothing}
            </div>
            ${renderEvidenceControls({ paper, schemaId, schemaVersion, path, ev, ann, busy })}
          </div>`;
        })}
  </section>`;
}

function collectPendingVersionEdits(
  ext: ExtractionViewOut | null,
  renderedPaths: Set<string>,
): Array<{
  path: string;
  op: string;
  editSchemaVersion: number;
  schemaVersionMismatch: boolean;
  fromPreviousVersion: boolean;
  valuePreview: string;
}> {
  if (!ext) return [];
  const currentVer = ext.schemaVersion || 0;
  const byPath = new Map<
    string,
    {
      path: string;
      op: string;
      editSchemaVersion: number;
      schemaVersionMismatch: boolean;
      fromPreviousVersion: boolean;
      valuePreview: string;
    }
  >();

  for (const ed of ext.edits ?? []) {
    const mismatch = currentVer > 0 && ed.schemaVersion > 0 && ed.schemaVersion !== currentVer;
    if (!mismatch && renderedPaths.has(ed.path)) continue;
    if (!mismatch) continue;
    byPath.set(ed.path, {
      path: ed.path,
      op: ed.op,
      editSchemaVersion: ed.schemaVersion,
      schemaVersionMismatch: true,
      fromPreviousVersion: false,
      valuePreview: ed.value !== undefined ? (typeof ed.value === "string" ? ed.value : JSON.stringify(ed.value)) : "",
    });
  }

  for (const ann of ext.itemAnnotations ?? []) {
    if (!ann.schemaVersionMismatch && !ann.fromPreviousVersion) continue;
    if (renderedPaths.has(ann.path)) continue;
    const ed: ExtractionEditView | undefined = (ext.edits ?? []).find((e) => e.path === ann.path);
    byPath.set(ann.path, {
      path: ann.path,
      op: ed?.op ?? "set",
      editSchemaVersion: ann.editSchemaVersion || ed?.schemaVersion || 1,
      schemaVersionMismatch: Boolean(ann.schemaVersionMismatch),
      fromPreviousVersion: Boolean(ann.fromPreviousVersion),
      valuePreview:
        ed?.value !== undefined ? (typeof ed.value === "string" ? ed.value : JSON.stringify(ed.value)) : "",
    });
  }

  return Array.from(byPath.values());
}

function renderGenericSchemaData(
  paper: PaperGetOut,
  ext: ExtractionViewOut,
  schemaId: string,
  data: Record<string, unknown>,
  renderedPaths: Set<string>,
  busy: boolean,
): TemplateResult {
  const entries = Object.entries(data);
  if (entries.length === 0) return html``;
  return html`<div class="insp-stack">
    ${entries.map(([k, v]) => {
      renderedPaths.add(k);
      const valStr = typeof v === "string" ? v : JSON.stringify(v);
      return renderScalarField({
        paper,
        ext,
        schemaId,
        label: k,
        dbPath: k,
        value: valStr,
        kind: typeof v === "string" ? "textarea" : "text",
        busy,
      });
    })}
  </div>`;
}

export function renderCardTab(paper: PaperGetOut): TemplateResult {
  const lib = libraryStore.get();
  const extState = extractionStore.get();
  const { m, locale } = useMessages();
  const ext = lib.detailExtraction;
  const schemaId = extState.activeSchemaId || ext?.schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  syncSession(paper.id, schemaId);

  if (!extState.schemasLoaded) {
    void loadExtractionSchemas();
  }

  const running = Boolean(extState.runningPaperIds[paper.id]);
  const busy = running || Boolean(extState.busyPaperIds[paper.id]);
  const schemaVersion = ext?.schemaVersion || 1;
  const renderedPaths = new Set<string>();

  let body: TemplateResult = html``;
  if (ext?.extracted && ext.data) {
    const data = ext.data as Record<string, unknown>;
    if (schemaId === DEFAULT_EXTRACTION_SCHEMA_ID) {
      const scalarFields = ["tldr", "paper_type", "research_problem", "code_url"];
      for (const f of scalarFields) renderedPaths.add(f);

      const asObjList = (raw: unknown, field: string): Array<Record<string, unknown>> => {
        if (!Array.isArray(raw)) return [];
        return raw
          .filter((x): x is Record<string, unknown> => Boolean(x && typeof x === "object"))
          .map((item, idx) => {
            renderedPaths.add(itemPath(field, item, idx));
            return item;
          });
      };
      const contributions = asObjList(data.contributions, "contributions");
      const methods = asObjList(data.methods, "methods");
      const datasets = asObjList(data.datasets, "datasets");
      const results = asObjList(data.results, "results");
      const limitations = asObjList(data.limitations, "limitations");
      const futureWork = asObjList(data.futureWork, "future_work");
      const keywords = Array.isArray(data.keywords)
        ? data.keywords.filter((x): x is string => typeof x === "string" && x.trim().length > 0)
        : [];
      renderedPaths.add("keywords");

      body = html`<div class="insp-stack">
        ${renderScalarField({
          paper,
          ext,
          schemaId,
          label: m.cardTldr(),
          dbPath: "tldr",
          value: typeof data.tldr === "string" ? data.tldr : "",
          kind: "textarea",
          busy,
        })}
        ${renderScalarField({
          paper,
          ext,
          schemaId,
          label: m.cardPaperType(),
          dbPath: "paper_type",
          value: typeof data.paperType === "string" ? data.paperType : "",
          kind: "select",
          busy,
        })}
        ${renderScalarField({
          paper,
          ext,
          schemaId,
          label: m.cardResearchProblem(),
          dbPath: "research_problem",
          value: typeof data.researchProblem === "string" ? data.researchProblem : "",
          kind: "textarea",
          busy,
        })}
        ${renderKeyedTextSection({
          paper,
          ext,
          schemaId,
          heading: m.cardContributions(),
          dbField: "contributions",
          items: contributions,
          addLabel: m.cardAddContribution(),
          busy,
        })}
        ${renderMethodsSection(paper, ext, schemaId, methods, busy, sectionHelpers)}
        ${renderDatasetsSection(paper, ext, schemaId, datasets, busy, sectionHelpers)}
        ${renderResultsSection(paper, ext, schemaId, results, busy, sectionHelpers)}
        ${renderKeyedTextSection({
          paper,
          ext,
          schemaId,
          heading: m.cardLimitations(),
          dbField: "limitations",
          items: limitations,
          addLabel: m.cardAddLimitation(),
          busy,
        })}
        ${renderKeyedTextSection({
          paper,
          ext,
          schemaId,
          heading: m.cardFutureWork(),
          dbField: "future_work",
          items: futureWork,
          addLabel: m.cardAddFutureWork(),
          busy,
        })}
        ${renderScalarField({
          paper,
          ext,
          schemaId,
          label: m.cardCodeUrl(),
          dbPath: "code_url",
          value: typeof data.codeUrl === "string" ? data.codeUrl : "",
          kind: "url",
          busy,
        })}
        ${renderKeywordsSection(paper, ext, schemaId, keywords, busy, sectionHelpers)}
      </div>`;
    } else {
      body = renderGenericSchemaData(paper, ext, schemaId, data, renderedPaths, busy);
    }
  }

  const pendingEdits = collectPendingVersionEdits(ext, renderedPaths);
  const resolvedSchemaName = formatExtractionSchemaName(ext?.schemaId || schemaId, ext?.schemaName, m);
  const schemaLabel = ext
    ? m.cardSchemaLabel(resolvedSchemaName, ext.schemaVersion || 1)
    : "";

  const extractError = extState.errorByPaperId[extractionErrorKey(paper.id, schemaId)] ?? "";
  // Without a configured LLM provider extraction can only be skipped: lead the user to the setting.
  const llmSvc = settingsStore.get().services.find((svc) => svc.kind === "llm");
  const llmMissing = llmSvc !== undefined && !llmSvc.enabled;
  const extractButton = llmMissing
    ? button({
        label: m.cardConfigureLlm(),
        variant: "primary",
        size: "sm",
        iconName: "settings",
        onClick: () => navigate({ name: "settings", section: "parsers" }),
      })
    : button({
        label: running ? m.cardExtractRunning() : ext?.extracted ? m.cardReextract() : m.cardExtractNow(),
        variant: ext?.extracted ? "secondary" : "primary",
        size: "sm",
        iconName: "sparkles",
        loading: running,
        disabled: busy,
        onClick: () => void runPaperExtraction(paper.id, Boolean(ext?.extracted), schemaId),
      });

  return html`<div class="card-pane-root">
    <div class="insp-inline">
      ${extState.schemas.length > 1
        ? select({
            size: "xs",
            className: "lib-sort-select",
            ariaLabel: m.cardSchemaSelectAria(),
            value: schemaId,
            disabled: busy,
            options: extState.schemas.map((sc) => ({
              value: sc.id,
              label: m.cardSchemaLabel(formatExtractionSchemaName(sc.id, sc.name, m), sc.version),
            })),
            onChange: (next) => void selectExtractionSchema(paper.id, next),
          })
        : schemaLabel
          ? html`<span class="muted">${schemaLabel}</span>`
          : nothing}
      ${ext?.model ? html`<span class="mono muted">${ext.model}</span>` : nothing}
      ${ext?.createdAt
        ? html`<span class="muted">${formatRelativeTime(ext.createdAt, locale)}</span>`
        : nothing}
      <span class="grow"></span>
    </div>

    ${extractError && !running
      ? html`<div class="danger-box" role="status">
          <strong>${m.cardExtractFailed()}</strong>
          <div>${extractError}</div>
        </div>`
      : nothing}

    ${ext?.extracted
      ? html`<div class="insp-inline">
          ${extractButton}
          ${button({
            label: m.cardExportMd(),
            iconName: "download",
            size: "xs",
            variant: "ghost",
            disabled: busy,
            onClick: () =>
              void exportCard(paper.id, "markdown", schemaId, paper.citationKey || paper.title),
          })}
          ${button({
            label: m.cardExportJson(),
            iconName: "download",
            size: "xs",
            variant: "ghost",
            disabled: busy,
            onClick: () =>
              void exportCard(paper.id, "json", schemaId, paper.citationKey || paper.title),
          })}
        </div>`
      : nothing}

    ${pendingEdits.length > 0
      ? html`<div class="warn-box">
          <strong>${m.cardPendingEditsHeading()}</strong>
          ${pendingEdits.map(
            (ed) => html`<div class="card-entry-box">
              <div class="insp-inline">
                <span class="mono">${ed.path}</span>
                ${ed.fromPreviousVersion ? badge({ label: m.cardPrevVersionBadge(), tone: "warn" }) : nothing}
                ${ed.schemaVersionMismatch ? badge({ label: m.cardSchemaUpgradeBadge(ed.editSchemaVersion), tone: "warn" }) : nothing}
              </div>
              ${ed.valuePreview
                ? html`<div class="muted">${sanitizePaperText(ed.valuePreview)}</div>`
                : nothing}
              <div class="insp-inline">
                ${ed.schemaVersionMismatch && ext?.schemaVersion
                  ? button({
                      label: m.cardEditKeep(),
                      size: "xs",
                      variant: "secondary",
                      disabled: busy,
                      onClick: () =>
                        void keepCardEdit(paper.id, paper.revision, schemaVersion, ed.path, schemaId),
                    })
                  : nothing}
                ${button({
                  label: m.cardEditDiscard(),
                  size: "xs",
                  variant: "danger",
                  disabled: busy,
                  onClick: () => void discardCardEdit(paper.id, paper.revision, ed.path, schemaId),
                })}
              </div>
            </div>`,
          )}
        </div>`
      : nothing}

    ${ext?.extracted && ext.data
      ? body
      : emptyState({
          iconName: "sparkles",
          title: formatExtractionMessage(ext?.message, m),
          description: paper.hasFulltext ? m.cardEmptyHint() : m.cardNoFulltextHint(),
          actions: ext?.extracted ? nothing : extractButton,
          compact: true,
        })}
  </div>`;
}
