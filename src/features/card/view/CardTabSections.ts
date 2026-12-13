import { html, nothing, type TemplateResult } from "lit-html";
import type {
  ExtractionAnnotationView,
  ExtractionEvidenceView,
  ExtractionViewOut,
  PaperGetOut,
} from "../../../api/ops.gen";
import {
  addCardEdit,
  confirmCardEvidence,
  convertKeywordsToAutoTags,
  discardCardEdit,
  keepCardEdit,
  openEvidenceInReader,
  removeCardEdit,
  setCardEdit,
} from "../state/extraction";
import { badge, tag } from "../../../ui/badge";
import { button, textarea, textInput } from "../../../ui/controls";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";
import type { Messages } from "../../../locales";

export const DATASET_ROLES = ["", "train", "eval", "both"] as const;

export function datasetRoleLabel(role: string, m: Messages): string {
  switch (role) {
    case "train":
      return m.cardDatasetRoleTrain();
    case "eval":
      return m.cardDatasetRoleEval();
    case "both":
      return m.cardDatasetRoleBoth();
    default:
      return role;
  }
}

export interface CardEditorSession {
  paperId: string | null;
  schemaId: string;
  editingPath: string | null;
  draftScalar: string;
  draftObj: Record<string, unknown>;
  addingField: string | null;
  addDraft: Record<string, unknown>;
  newKeyword: string;
  showNoQuoteResults: boolean;
}

export interface CardSectionHelpers {
  session: CardEditorSession;
  refreshView: () => void;
  nextAddKey: (ext: ExtractionViewOut, dbField: string, items?: Array<Record<string, unknown>>) => string;
  itemPath: (dbField: string, item: Record<string, unknown>, idx: number) => string;
  findEvidenceForPath: (evidence: ExtractionEvidenceView[] | undefined, path: string) => ExtractionEvidenceView | undefined;
  findAnnotationForPath: (anns: ExtractionAnnotationView[] | undefined, path: string) => ExtractionAnnotationView | undefined;
}

export function renderEvidenceBadge(check: string | undefined): TemplateResult {
  const { m } = useMessages();
  switch (check) {
    case "confirmed":
      return badge({ label: m.cardEvidenceConfirmed(), tone: "ok", iconName: "check" });
    case "value_in_quote":
      return badge({ label: m.cardEvidenceValueInQuote(), tone: "warn" });
    case "quote_found":
      return badge({ label: m.cardEvidenceQuoteFound(), tone: "agent" });
    default:
      return badge({ label: m.cardEvidenceNoQuote() });
  }
}

export function renderEvidenceControls(params: {
  paper: PaperGetOut;
  schemaId: string;
  schemaVersion: number;
  path: string;
  ev?: ExtractionEvidenceView;
  ann?: ExtractionAnnotationView;
  busy: boolean;
}): TemplateResult {
  const { paper, schemaId, schemaVersion, path, ev, ann, busy } = params;
  const { m } = useMessages();
  const effectiveCheck = ev?.check ?? (ann?.confirmed ? "confirmed" : "no_quote");
  const jumpPage = ev?.locator?.attachmentId ? ev.locator.page || 1 : 0;

  return html`<div class="card-ev-block">
    <div class="insp-inline">
      ${renderEvidenceBadge(effectiveCheck)}
      ${ann?.edited ? badge({ label: m.cardUserEditedBadge(), tone: "accent" }) : nothing}
      ${ann?.fromPreviousVersion ? badge({ label: m.cardPrevVersionBadge(), tone: "warn" }) : nothing}
      ${ann?.schemaVersionMismatch
        ? badge({ label: m.cardSchemaUpgradeBadge(ann.editSchemaVersion || 1), tone: "warn" })
        : nothing}
      <span class="grow"></span>
      ${jumpPage > 0 && ev
        ? button({
            label: m.cardJumpToEvidence(String(jumpPage)),
            iconName: "external-link",
            size: "xs",
            variant: "ghost",
            className: "card-jump-btn",
            onClick: () => openEvidenceInReader(paper.id, ev),
          })
        : nothing}
      ${effectiveCheck !== "confirmed"
        ? button({
            label: m.cardConfirmAction(),
            iconName: "check",
            size: "xs",
            variant: "ghost",
            disabled: busy,
            onClick: () =>
              void confirmCardEvidence(
                paper.id,
                paper.revision,
                schemaVersion,
                path,
                ev?.locator,
                schemaId,
              ),
          })
        : nothing}
      ${ann?.schemaVersionMismatch
        ? html`
            ${button({
              label: m.cardEditKeep(),
              size: "xs",
              variant: "secondary",
              disabled: busy,
              onClick: () =>
                void keepCardEdit(paper.id, paper.revision, schemaVersion, path, schemaId),
            })}
            ${button({
              label: m.cardEditDiscard(),
              size: "xs",
              variant: "danger",
              disabled: busy,
              onClick: () => void discardCardEdit(paper.id, paper.revision, path, schemaId),
            })}
          `
        : ann?.fromPreviousVersion
          ? button({
              label: m.cardEditDiscard(),
              size: "xs",
              variant: "danger",
              disabled: busy,
              onClick: () => void discardCardEdit(paper.id, paper.revision, path, schemaId),
            })
          : nothing}
    </div>
    ${ev?.quote
      ? html`<blockquote class="card-quote">
          <span class="muted">${m.cardEvidenceQuoteLabel()}: </span>
          ${sanitizePaperText(ev.quote)}
        </blockquote>`
      : nothing}
  </div>`;
}

export function renderMethodsSection(
  paper: PaperGetOut,
  ext: ExtractionViewOut,
  schemaId: string,
  items: Array<Record<string, unknown>>,
  busy: boolean,
  h: CardSectionHelpers,
): TemplateResult {
  const { m } = useMessages();
  const { session, refreshView, nextAddKey, itemPath, findEvidenceForPath, findAnnotationForPath } = h;
  const schemaVersion = ext.schemaVersion || 1;
  const isAdding = session.addingField === "methods";

  return html`<section class="card-section">
    <div class="card-section-hd">
      <span>${m.cardMethods()}</span>
      ${items.length > 0 ? html`<span class="tnum muted">${items.length}</span>` : nothing}
      <span class="grow"></span>
      ${button({
        label: m.cardAddMethod(),
        iconName: "plus",
        size: "xs",
        variant: "ghost",
        disabled: busy,
        onClick: () => {
          session.addingField = isAdding ? null : "methods";
          session.addDraft = { name: "", description: "" };
          refreshView();
        },
      })}
    </div>
    ${isAdding
      ? html`<div class="card-inline-form">
          <input
            type="text"
            class="ui-input ui-control-sm"
            aria-label=${m.cardMethodName()}
            placeholder=${m.cardMethodName()}
            .value=${String(session.addDraft.name ?? "")}
            ?disabled=${busy}
            @input=${(e: Event) => {
              session.addDraft = { ...session.addDraft, name: (e.target as HTMLInputElement).value };
            }}
          />
          ${textarea({
            rows: 2,
            ariaLabel: m.cardMethodDescription(),
            placeholder: m.cardMethodDescription(),
            value: String(session.addDraft.description ?? ""),
            disabled: busy,
            onInput: (val) => {
              session.addDraft = { ...session.addDraft, description: val };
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
                const name = String(session.addDraft.name ?? "").trim();
                const description = String(session.addDraft.description ?? "").trim();
                if (!name) return;
                const k = nextAddKey(ext, "methods", items);
                const ok = await addCardEdit(
                  paper.id,
                  paper.revision,
                  schemaVersion,
                  `methods[k=${k}]`,
                  description ? { k, name, description } : { k, name },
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
          const path = itemPath("methods", item, idx);
          const name = typeof item.name === "string" ? item.name : "";
          const desc = typeof item.description === "string" ? item.description : "";
          const ev = findEvidenceForPath(ext.evidence, path);
          const ann = findAnnotationForPath(ext.itemAnnotations, path);
          const isEditing = session.editingPath === path;

          return html`<div class="card-entry-box" data-card-path=${path}>
            <div class="insp-inline-nowrap">
              <div class="grow">
                ${isEditing
                  ? html`<div class="insp-stack">
                      <input
                        type="text"
                        class="ui-input ui-control-sm"
                        aria-label=${m.cardMethodName()}
                        placeholder=${m.cardMethodName()}
                        .value=${String(session.draftObj.name ?? "")}
                        ?disabled=${busy}
                        @input=${(e: Event) => {
                          session.draftObj = { ...session.draftObj, name: (e.target as HTMLInputElement).value };
                        }}
                      />
                      ${textarea({
                        rows: 2,
                        ariaLabel: m.cardMethodDescription(),
                        placeholder: m.cardMethodDescription(),
                        value: String(session.draftObj.description ?? ""),
                        disabled: busy,
                        onInput: (val) => {
                          session.draftObj = { ...session.draftObj, description: val };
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
                            const nextName = String(session.draftObj.name ?? "").trim();
                            const nextDesc = String(session.draftObj.description ?? "").trim();
                            if (!nextName) return;
                            const ok = await setCardEdit(
                              paper.id,
                              paper.revision,
                              schemaVersion,
                              path,
                              nextDesc ? { name: nextName, description: nextDesc } : { name: nextName },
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
                  : html`<strong>${sanitizePaperText(name)}</strong>${desc ? html`: ${sanitizePaperText(desc)}` : nothing}`}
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
                        session.draftObj = { name, description: desc };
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

export function renderDatasetsSection(
  paper: PaperGetOut,
  ext: ExtractionViewOut,
  schemaId: string,
  items: Array<Record<string, unknown>>,
  busy: boolean,
  h: CardSectionHelpers,
): TemplateResult {
  const { m } = useMessages();
  const { session, refreshView, nextAddKey, itemPath, findEvidenceForPath, findAnnotationForPath } = h;
  const schemaVersion = ext.schemaVersion || 1;
  const isAdding = session.addingField === "datasets";

  return html`<section class="card-section">
    <div class="card-section-hd">
      <span>${m.cardDatasets()}</span>
      ${items.length > 0 ? html`<span class="tnum muted">${items.length}</span>` : nothing}
      <span class="grow"></span>
      ${button({
        label: m.cardAddDataset(),
        iconName: "plus",
        size: "xs",
        variant: "ghost",
        disabled: busy,
        onClick: () => {
          session.addingField = isAdding ? null : "datasets";
          session.addDraft = { name: "", role: "" };
          refreshView();
        },
      })}
    </div>
    ${isAdding
      ? html`<div class="card-inline-form">
          <div class="insp-inline-nowrap">
            <div class="grow">
              ${textInput({
                size: "sm",
                ariaLabel: m.cardResultDataset(),
                placeholder: m.cardResultDataset(),
                value: String(session.addDraft.name ?? ""),
                disabled: busy,
                onInput: (val) => {
                  session.addDraft = { ...session.addDraft, name: val };
                },
              })}
            </div>
            ${select({
              size: "sm",
              ariaLabel: m.cardDatasetRole(),
              value: String(session.addDraft.role ?? ""),
              disabled: busy,
              options: DATASET_ROLES.map((r) => ({ value: r, label: r ? datasetRoleLabel(r, m) : m.settingsValueNotSet() })),
              onChange: (next) => {
                session.addDraft = { ...session.addDraft, role: next };
              },
            })}
          </div>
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
                const name = String(session.addDraft.name ?? "").trim();
                const role = String(session.addDraft.role ?? "").trim();
                if (!name) return;
                const k = nextAddKey(ext, "datasets", items);
                const ok = await addCardEdit(
                  paper.id,
                  paper.revision,
                  schemaVersion,
                  `datasets[k=${k}]`,
                  role ? { k, name, role } : { k, name },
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
          const path = itemPath("datasets", item, idx);
          const name = typeof item.name === "string" ? item.name : "";
          const role = typeof item.role === "string" ? item.role : "";
          const ev = findEvidenceForPath(ext.evidence, path);
          const ann = findAnnotationForPath(ext.itemAnnotations, path);
          const isEditing = session.editingPath === path;

          return html`<div class="card-entry-box" data-card-path=${path}>
            <div class="insp-inline-nowrap">
              <div class="grow">
                ${isEditing
                  ? html`<div class="insp-stack">
                      <div class="insp-inline-nowrap">
                        <div class="grow">
                          ${textInput({
                            size: "sm",
                            ariaLabel: m.cardResultDataset(),
                            placeholder: m.cardResultDataset(),
                            value: String(session.draftObj.name ?? ""),
                            disabled: busy,
                            onInput: (val) => {
                              session.draftObj = { ...session.draftObj, name: val };
                            },
                          })}
                        </div>
                        ${select({
                          size: "sm",
                          ariaLabel: m.cardDatasetRole(),
                          value: String(session.draftObj.role ?? ""),
                          disabled: busy,
                          options: DATASET_ROLES.map((r) => ({ value: r, label: r ? datasetRoleLabel(r, m) : m.settingsValueNotSet() })),
                          onChange: (next) => {
                            session.draftObj = { ...session.draftObj, role: next };
                          },
                        })}
                      </div>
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
                            const nextName = String(session.draftObj.name ?? "").trim();
                            const nextRole = String(session.draftObj.role ?? "").trim();
                            if (!nextName) return;
                            const ok = await setCardEdit(
                              paper.id,
                              paper.revision,
                              schemaVersion,
                              path,
                              nextRole ? { name: nextName, role: nextRole } : { name: nextName },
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
                  : html`<div class="insp-inline">
                      <strong>${sanitizePaperText(name)}</strong>
                      ${role ? badge({ label: datasetRoleLabel(role, m) }) : nothing}
                    </div>`}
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
                        session.draftObj = { name, role };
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

function renderResultForm(params: {
  draft: Record<string, unknown>;
  busy: boolean;
  onChange: (next: Record<string, unknown>) => void;
  onCancel: () => void;
  onSave: () => Promise<void>;
}): TemplateResult {
  const { draft, busy, onChange, onCancel, onSave } = params;
  const { m } = useMessages();
  return html`<div class="card-inline-form">
    <div class="card-result-grid">
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultTask(),
        placeholder: m.cardResultTask(),
        value: String(draft.task ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, task: val }),
      })}
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultDataset(),
        placeholder: m.cardResultDataset(),
        value: String(draft.dataset ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, dataset: val }),
      })}
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultMetric(),
        placeholder: m.cardResultMetric(),
        value: String(draft.metric ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, metric: val }),
      })}
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultSystem(),
        placeholder: m.cardResultSystem(),
        value: String(draft.system ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, system: val }),
      })}
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultValue(),
        placeholder: m.cardResultValue(),
        value: String(draft.value ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, value: val }),
      })}
      ${textInput({
        size: "sm",
        ariaLabel: m.cardResultUnit(),
        placeholder: m.cardResultUnit(),
        value: String(draft.unit ?? ""),
        disabled: busy,
        onInput: (val) => onChange({ ...draft, unit: val }),
      })}
    </div>
    <div class="insp-inline">
      <label class="insp-inline">
        <input
          type="checkbox"
          .checked=${Boolean(draft.is_proposed)}
          ?disabled=${busy}
          @change=${(e: Event) =>
            onChange({ ...draft, is_proposed: (e.target as HTMLInputElement).checked })}
        />
        <span>${m.cardResultProposed()}</span>
      </label>
      <span class="grow"></span>
      ${button({
        label: m.settingsCancel(),
        size: "xs",
        variant: "ghost",
        disabled: busy,
        onClick: onCancel,
      })}
      ${button({
        label: m.settingsSaveBtn(),
        size: "sm",
        variant: "primary",
        disabled: busy,
        onClick: () => void onSave(),
      })}
    </div>
  </div>`;
}

function buildResultPayload(draft: Record<string, unknown>): Record<string, unknown> | null {
  const dataset = String(draft.dataset ?? "").trim();
  const metric = String(draft.metric ?? "").trim();
  const system = String(draft.system ?? "").trim();
  const value = String(draft.value ?? "").trim();
  const task = String(draft.task ?? "").trim();
  const unit = String(draft.unit ?? "").trim();
  if (!dataset && !metric && !system && !value) return null;
  const payload: Record<string, unknown> = {
    dataset,
    metric,
    system,
    value,
    is_proposed: Boolean(draft.is_proposed),
  };
  if (task) payload.task = task;
  if (unit) payload.unit = unit;
  return payload;
}

export function renderResultsSection(
  paper: PaperGetOut,
  ext: ExtractionViewOut,
  schemaId: string,
  items: Array<Record<string, unknown>>,
  busy: boolean,
  h: CardSectionHelpers,
): TemplateResult {
  const { m } = useMessages();
  const { session, refreshView, nextAddKey, itemPath, findEvidenceForPath, findAnnotationForPath } = h;
  const schemaVersion = ext.schemaVersion || 1;
  const isAdding = session.addingField === "results";

  const enriched = items.map((item, idx) => {
    const path = itemPath("results", item, idx);
    const ev = findEvidenceForPath(ext.evidence, path);
    const ann = findAnnotationForPath(ext.itemAnnotations, path);
    const check = ev?.check ?? (ann?.confirmed ? "confirmed" : "no_quote");
    return { item, idx, path, ev, ann, check };
  });

  const grounded = enriched.filter((r) => r.check !== "no_quote");
  const ungrounded = enriched.filter((r) => r.check === "no_quote");

  const renderRow = (entry: (typeof enriched)[number]): TemplateResult => {
    const { item, path, ev, ann } = entry;
    const isProposed = Boolean(item.isProposed);
    const task = typeof item.task === "string" ? item.task : "";
    const dataset = typeof item.dataset === "string" ? item.dataset : "";
    const metric = typeof item.metric === "string" ? item.metric : "";
    const system = typeof item.system === "string" ? item.system : "";
    const value = typeof item.value === "string" ? item.value : "";
    const unit = typeof item.unit === "string" ? item.unit : "";
    const displayVal = unit && value && !value.endsWith(unit) ? `${value} ${unit}` : value;
    const isEditing = session.editingPath === path;

    return html`<div class="card-entry-box" data-card-path=${path} data-evidence-check=${entry.check}>
      ${isEditing
        ? renderResultForm({
            draft: session.draftObj,
            busy,
            onChange: (next) => {
              session.draftObj = next;
            },
            onCancel: () => {
              session.editingPath = null;
              refreshView();
            },
            onSave: async () => {
              const payload = buildResultPayload(session.draftObj);
              if (!payload) return;
              const ok = await setCardEdit(
                paper.id,
                paper.revision,
                schemaVersion,
                path,
                payload,
                null,
                schemaId,
              );
              if (ok) {
                session.editingPath = null;
                refreshView();
              }
            },
          })
        : html`
            <div class="insp-inline">
              ${badge({
                label: isProposed ? m.cardProposedBadge() : m.cardBaselineBadge(),
                tone: isProposed ? "accent" : "default",
              })}
              <strong>${sanitizePaperText(system || m.settingsValueNotSet())}</strong>
              <span class="mono">${sanitizePaperText(displayVal || m.settingsValueNotSet())}</span>
              <span class="grow"></span>
              ${button({
                label: m.toolbarEdit(),
                size: "xs",
                variant: "ghost",
                disabled: busy,
                onClick: () => {
                  session.editingPath = path;
                  session.draftObj = {
                    task,
                    dataset,
                    metric,
                    system,
                    value,
                    unit,
                    is_proposed: isProposed,
                  };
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
            </div>
            <div class="muted">
              ${[metric, dataset, task].filter(Boolean).map((s) => sanitizePaperText(s)).join(" · ")}
            </div>
            ${renderEvidenceControls({ paper, schemaId, schemaVersion, path, ev, ann, busy })}
          `}
    </div>`;
  };

  return html`<section class="card-section">
    <div class="card-section-hd">
      <span>${m.cardResults()}</span>
      ${items.length > 0 ? html`<span class="tnum muted">${items.length}</span>` : nothing}
      <span class="grow"></span>
      ${button({
        label: m.cardAddResult(),
        iconName: "plus",
        size: "xs",
        variant: "ghost",
        disabled: busy,
        onClick: () => {
          session.addingField = isAdding ? null : "results";
          session.addDraft = {
            task: "",
            dataset: "",
            metric: "",
            system: "",
            value: "",
            unit: "",
            is_proposed: true,
          };
          refreshView();
        },
      })}
    </div>
    ${isAdding
      ? renderResultForm({
          draft: session.addDraft,
          busy,
          onChange: (next) => {
            session.addDraft = next;
          },
          onCancel: () => {
            session.addingField = null;
            refreshView();
          },
          onSave: async () => {
            const payload = buildResultPayload(session.addDraft);
            if (!payload) return;
            const k = nextAddKey(ext, "results", items);
            const ok = await addCardEdit(
              paper.id,
              paper.revision,
              schemaVersion,
              `results[k=${k}]`,
              { ...payload, k },
              null,
              schemaId,
            );
            if (ok) {
              session.addingField = null;
              refreshView();
            }
          },
        })
      : nothing}
    ${items.length === 0
      ? html`<div class="muted">${m.settingsValueNotSet()}</div>`
      : html`
          ${grounded.map(renderRow)}
          ${ungrounded.length > 0
            ? html`<div class="card-ungrounded-wrap">
                ${button({
                  label: session.showNoQuoteResults
                    ? m.cardHideNoQuoteResults()
                    : m.cardShowNoQuoteResults(ungrounded.length),
                  iconName: session.showNoQuoteResults ? "chevron-up" : "chevron-down",
                  size: "xs",
                  variant: "ghost",
                  ariaExpanded: session.showNoQuoteResults,
                  className: "card-noquote-toggle",
                  onClick: () => {
                    session.showNoQuoteResults = !session.showNoQuoteResults;
                    refreshView();
                  },
                })}
                ${session.showNoQuoteResults ? ungrounded.map(renderRow) : nothing}
              </div>`
            : nothing}
        `}
  </section>`;
}

export function renderKeywordsSection(
  paper: PaperGetOut,
  ext: ExtractionViewOut,
  schemaId: string,
  keywords: string[],
  busy: boolean,
  h: CardSectionHelpers,
): TemplateResult {
  const { m } = useMessages();
  const { session, refreshView, nextAddKey } = h;
  const schemaVersion = ext.schemaVersion || 1;
  const existingTagNames = new Set((paper.tags ?? []).map((t) => t.name.trim().toLowerCase()));
  const allConverted =
    keywords.length > 0 && keywords.every((kw) => existingTagNames.has(kw.trim().toLowerCase()));

  const submitAddKeyword = async (): Promise<void> => {
    const kw = session.newKeyword.trim();
    if (!kw) return;
    const norm = kw.toLowerCase();
    if (keywords.some((existing) => existing.trim().toLowerCase() === norm)) {
      session.newKeyword = "";
      refreshView();
      return;
    }
    const removedEdit = (ext.edits ?? []).find(
      (ed) =>
        ed.op === "remove" &&
        ed.path.startsWith("keywords[") &&
        typeof ed.value === "string" &&
        ed.value.trim().toLowerCase() === norm,
    );
    const ok = removedEdit
      ? await discardCardEdit(paper.id, paper.revision, removedEdit.path, schemaId)
      : await addCardEdit(
          paper.id,
          paper.revision,
          schemaVersion,
          `keywords[k=${nextAddKey(ext, "keywords")}]`,
          kw,
          null,
          schemaId,
        );
    if (ok) {
      session.newKeyword = "";
      refreshView();
    }
  };

  return html`<section class="card-section">
    <div class="card-section-hd">
      <span>${m.cardKeywords()}</span>
      ${keywords.length > 0 ? html`<span class="tnum muted">${keywords.length}</span>` : nothing}
      <span class="grow"></span>
      ${keywords.length > 0
        ? allConverted
          ? badge({ label: m.cardConvertedTags(), tone: "ok" })
          : button({
              label: m.cardConvertTags(),
              iconName: "tag",
              size: "xs",
              variant: "ghost",
              disabled: busy,
              onClick: () => void convertKeywordsToAutoTags(paper.id, paper.revision, schemaId),
            })
        : nothing}
    </div>
    ${keywords.length > 0
      ? html`<div class="insp-inline">
          ${keywords.map((kw) =>
            tag({
              label: sanitizePaperText(kw),
              removable: true,
              disabled: busy,
              removeLabel: `${m.readerNotesDeleteShort()} ${kw}`,
              onRemove: () => {
                const norm = kw.trim().toLowerCase();
                const addedEdit = (ext.edits ?? []).find(
                  (ed) =>
                    ed.op === "add" &&
                    ed.path.startsWith("keywords[") &&
                    typeof ed.value === "string" &&
                    ed.value.trim().toLowerCase() === norm,
                );
                if (addedEdit) {
                  void discardCardEdit(paper.id, paper.revision, addedEdit.path, schemaId);
                  return;
                }
                void removeCardEdit(paper.id, paper.revision, schemaVersion, "keywords", schemaId, kw);
              },
            }),
          )}
        </div>`
      : html`<div class="muted">${m.settingsValueNotSet()}</div>`}
    <div class="insp-inline-nowrap">
      <div class="grow">
        ${textInput({
          size: "sm",
          ariaLabel: m.cardAddKeyword(),
          placeholder: m.cardAddKeyword(),
          value: session.newKeyword,
          disabled: busy,
          onInput: (val) => {
            session.newKeyword = val;
          },
          onKeyDown: (e: KeyboardEvent) => {
            if (e.key === "Enter" && session.newKeyword.trim()) {
              e.preventDefault();
              void submitAddKeyword();
            }
          },
        })}
      </div>
      ${button({
        label: m.cardAddKeyword(),
        size: "sm",
        variant: "secondary",
        iconName: "plus",
        disabled: busy,
        onClick: () => void submitAddKeyword(),
      })}
    </div>
  </section>`;
}
