import { html, nothing, type TemplateResult } from "lit-html";
import {
  combineQueryParts,
  compareSmartFilters,
  createSmartFilterDef,
  flattenVisibleTree,
  getDescendantIds,
  libraryStore,
  moveSmartFilterDef,
  previewMoveSmartFilter,
  resolveSmartFilterInheritedInfo,
  updateSmartFilterDef,
} from "../state/library";
import { button, textInput } from "../../../ui/controls";
import { openDialogFocus } from "../../../ui/dialog";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";
import {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  setLibraryOrgDialog,
  type LibraryOrgDialogContent,
  type LibraryOrgDialogState,
} from "./LibraryOrgDialogs";

export type SmartFilterDialogState = Extract<
  LibraryOrgDialogState,
  { kind: "smartFilterCreate" | "smartFilterEdit" | "smartFilterMove" }
>;

export function openSmartFilterCreateDialog(initialQuery = "", parentId = ""): void {
  setLibraryOrgDialog({
    kind: "smartFilterCreate",
    name: "",
    query: initialQuery,
    parentId,
    busy: false,
  });
  openDialogFocus();
}

export function openSmartFilterEditDialog(params: {
  id: string;
  expectedRevision: number;
  name: string;
  query: string;
  parentId?: string;
}): void {
  setLibraryOrgDialog({
    kind: "smartFilterEdit",
    id: params.id,
    expectedRevision: params.expectedRevision,
    name: params.name,
    query: params.query,
    parentId: params.parentId ?? "",
    busy: false,
  });
  openDialogFocus();
}

async function refreshSmartFilterMovePreview(
  id: string,
  parentId: string,
  expectedRevision: number,
): Promise<void> {
  const cur = getLibraryOrgDialog();
  if (cur?.kind !== "smartFilterMove" || cur.id !== id) return;
  setLibraryOrgDialog({ ...cur, parentId, loadingPreview: true, previewError: undefined });

  const res = await previewMoveSmartFilter({ id, parentId, expectedRevision });
  const latest = getLibraryOrgDialog();
  if (latest?.kind !== "smartFilterMove" || latest.id !== id || latest.parentId !== parentId) {
    return;
  }
  setLibraryOrgDialog({
    ...latest,
    effectiveQuery: res.effectiveQuery,
    beforeCount: res.beforeCount,
    afterCount: res.afterCount,
    planToken: res.planToken,
    previewError: res.error,
    loadingPreview: false,
  });
}

export function openSmartFilterMoveDialog(params: {
  id: string;
  name: string;
  expectedRevision: number;
  parentId?: string;
}): void {
  const parentId = params.parentId ?? "";
  setLibraryOrgDialog({
    kind: "smartFilterMove",
    id: params.id,
    name: params.name,
    expectedRevision: params.expectedRevision,
    parentId,
    effectiveQuery: resolveSmartFilterInheritedInfo(libraryStore.get().smartFilters, params.id).effectiveQuery,
    beforeCount: null,
    afterCount: null,
    loadingPreview: true,
    busy: false,
  });
  openDialogFocus();
  void refreshSmartFilterMovePreview(params.id, parentId, params.expectedRevision);
}

export function renderSmartFilterDialog(dlg: SmartFilterDialogState): LibraryOrgDialogContent {
  const lib = libraryStore.get();
  const { m } = useMessages();

  if (dlg.kind === "smartFilterCreate" || dlg.kind === "smartFilterEdit") {
    const isCreate = dlg.kind === "smartFilterCreate";
    const title = isCreate ? m.smartFilterCreateTitle() : m.smartFilterEditTitle();
    const excluded = isCreate ? new Set<string>() : getDescendantIds(lib.smartFilters, dlg.id);
    const parentChoices = flattenVisibleTree(
      lib.smartFilters,
      lib.smartFilters.map((f) => f.id),
      compareSmartFilters,
    ).filter((r) => !excluded.has(r.item.id));
    const parentChain = dlg.parentId
      ? resolveSmartFilterInheritedInfo(lib.smartFilters, dlg.parentId).effectiveQuery
      : "";
    const combinedPreview = combineQueryParts([parentChain, dlg.query]);

    const submit = async () => {
      if (!dlg.name.trim() || !dlg.query.trim() || dlg.busy) return;
      setLibraryOrgDialog({ ...dlg, busy: true });
      const ok = isCreate
        ? await createSmartFilterDef({
            name: dlg.name,
            query: dlg.query,
            parentId: dlg.parentId || undefined,
          })
        : await updateSmartFilterDef({
            id: dlg.id,
            expectedRevision: dlg.expectedRevision,
            name: dlg.name,
            query: dlg.query,
            parentId: dlg.parentId || null,
          });
      if (ok) {
        closeLibraryOrgDialog();
      } else {
        const cur = getLibraryOrgDialog();
        if (cur) setLibraryOrgDialog({ ...cur, busy: false });
      }
    };

    const body: TemplateResult = html`<div class="dlg-stack">
      <div class="dlg-slot">
        <span class="dlg-label">${m.smartFilterNameLabel()}</span>
        ${textInput({
          value: dlg.name,
          placeholder: m.smartFilterNamePlaceholder(),
          ariaLabel: m.smartFilterNameLabel(),
          disabled: dlg.busy,
          dialogFocus: true,
          onInput: (val) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === dlg.kind) {
              setLibraryOrgDialog({ ...cur, name: val });
            }
          },
        })}
      </div>
      <div class="dlg-slot">
        <span class="dlg-label">${m.smartFilterQueryLabel()}</span>
        ${textInput({
          value: dlg.query,
          placeholder: m.smartFilterQueryPlaceholder(),
          ariaLabel: m.smartFilterQueryLabel(),
          disabled: dlg.busy,
          onInput: (val) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === dlg.kind) {
              setLibraryOrgDialog({ ...cur, query: val });
            }
          },
        })}
      </div>
      <div class="dlg-slot">
        <span class="dlg-label">${m.smartFilterParentLabel()}</span>
        ${select({
          ariaLabel: m.smartFilterParentLabel(),
          value: dlg.parentId,
          disabled: dlg.busy,
          options: [
            { value: "", label: m.folderRootOption() },
            ...parentChoices.map((row) => ({
              value: row.item.id,
              label: `${"  ".repeat(row.depth)}${row.item.name}`,
            })),
          ],
          onChange: (next) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === dlg.kind) {
              setLibraryOrgDialog({ ...cur, parentId: next });
            }
          },
        })}
      </div>
      ${parentChain
        ? html`<div class="card-callout">
            <div class="dlg-note">${m.smartFilterInheritedLabel(parentChain)}</div>
            <div class="mono dlg-note">${m.smartFilterEffectiveLabel(combinedPreview)}</div>
          </div>`
        : nothing}
    </div>`;
    const footer: TemplateResult = html`
      <span class="grow"></span>
      ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
      ${button({
        label: m.smartFilterSave(),
        variant: "primary",
        disabled: dlg.busy || !dlg.name.trim() || !dlg.query.trim(),
        onClick: () => void submit(),
      })}
    `;
    return { title, body, footer };
  }

  const title = `${m.smartFilterMoveTitle()} · ${dlg.name}`;
  const excluded = getDescendantIds(lib.smartFilters, dlg.id);
  const parentChoices = flattenVisibleTree(
    lib.smartFilters,
    lib.smartFilters.map((f) => f.id),
    compareSmartFilters,
  ).filter((r) => !excluded.has(r.item.id));
  const submit = async () => {
    if (dlg.busy || dlg.loadingPreview || dlg.previewError) return;
    setLibraryOrgDialog({ ...dlg, busy: true });
    const ok = await moveSmartFilterDef({
      id: dlg.id,
      parentId: dlg.parentId || undefined,
      expectedRevision: dlg.expectedRevision,
      planToken: dlg.planToken,
    });
    if (ok) {
      closeLibraryOrgDialog();
    } else {
      const cur = getLibraryOrgDialog();
      if (cur) setLibraryOrgDialog({ ...cur, busy: false });
    }
  };
  const body: TemplateResult = html`<div class="dlg-stack">
    <div class="dlg-slot">
      <span class="dlg-label">${m.smartFilterParentLabel()}</span>
      ${select({
        ariaLabel: m.smartFilterParentLabel(),
        dialogFocus: true,
        value: dlg.parentId,
        disabled: dlg.busy,
        options: [
          { value: "", label: m.folderRootOption() },
          ...parentChoices.map((row) => ({
            value: row.item.id,
            label: `${"  ".repeat(row.depth)}${row.item.name}`,
          })),
        ],
        onChange: (nextParent) => {
          void refreshSmartFilterMovePreview(dlg.id, nextParent, dlg.expectedRevision);
        },
      })}
    </div>
    <div class="card-callout">
      <div class="mono dlg-note">${m.smartFilterEffectiveLabel(dlg.effectiveQuery)}</div>
      ${dlg.loadingPreview
        ? html`<div class="dlg-note">${m.backendLoading()}</div>`
        : dlg.previewError
          ? html`<div class="dlg-error">${dlg.previewError}</div>`
          : dlg.beforeCount !== null && dlg.afterCount !== null
            ? html`<div>${m.smartFilterMovePreviewBeforeAfter(dlg.beforeCount, dlg.afterCount)}</div>`
            : dlg.afterCount !== null
              ? html`<div>${m.smartFilterMovePreviewCount(dlg.afterCount)}</div>`
              : nothing}
    </div>
  </div>`;
  const footer: TemplateResult = html`
    <span class="grow"></span>
    ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
    ${button({
      label: m.planConfirmBtn(),
      variant: "primary",
      disabled: dlg.busy || dlg.loadingPreview || Boolean(dlg.previewError),
      onClick: () => void submit(),
    })}
  `;
  return { title, body, footer };
}
