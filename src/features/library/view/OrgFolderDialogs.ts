import { html, nothing, type TemplateResult } from "lit-html";
import {
  compareCollections,
  createCollectionFolder,
  flattenVisibleTree,
  getDescendantIds,
  libraryStore,
  moveCollectionFolder,
  renameCollectionFolder,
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

export type FolderDialogState = Extract<
  LibraryOrgDialogState,
  { kind: "folderCreate" | "folderRename" | "folderMove" }
>;

export function openFolderCreateDialog(parentId = ""): void {
  setLibraryOrgDialog({ kind: "folderCreate", name: "", parentId, busy: false });
  openDialogFocus();
}

export function openFolderRenameDialog(id: string, expectedRevision: number, name: string): void {
  setLibraryOrgDialog({ kind: "folderRename", id, expectedRevision, name, busy: false });
  openDialogFocus();
}

export function openFolderMoveDialog(
  id: string,
  name: string,
  expectedRevision: number,
  parentId = "",
): void {
  setLibraryOrgDialog({ kind: "folderMove", id, name, expectedRevision, parentId, busy: false });
  openDialogFocus();
}

export function renderFolderDialog(dlg: FolderDialogState): LibraryOrgDialogContent {
  const lib = libraryStore.get();
  const { m } = useMessages();

  if (dlg.kind === "folderCreate" || dlg.kind === "folderRename") {
    const isCreate = dlg.kind === "folderCreate";
    const title = isCreate
      ? dlg.parentId
        ? m.folderSubCreateTitle()
        : m.folderCreateTitle()
      : m.folderRenameTitle();
    const allCols = flattenVisibleTree(
      lib.collections,
      lib.collections.map((c) => c.id),
      compareCollections,
    );
    const submit = async () => {
      if (!dlg.name.trim() || dlg.busy) return;
      setLibraryOrgDialog({ ...dlg, busy: true });
      const ok = isCreate
        ? await createCollectionFolder({ name: dlg.name, parentId: dlg.parentId || undefined })
        : await renameCollectionFolder({
            id: dlg.id,
            expectedRevision: dlg.expectedRevision,
            name: dlg.name,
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
        <span class="dlg-label">${m.folderNameLabel()}</span>
        ${textInput({
          value: dlg.name,
          placeholder: m.folderNamePlaceholder(),
          ariaLabel: m.folderNameLabel(),
          disabled: dlg.busy,
          dialogFocus: true,
          onInput: (val) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === dlg.kind) {
              setLibraryOrgDialog({ ...cur, name: val });
            }
          },
          onKeyDown: (e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              void submit();
            }
          },
        })}
      </div>
      ${isCreate
        ? html`<div class="dlg-slot">
            <span class="dlg-label">${m.folderParentLabel()}</span>
            ${select({
              ariaLabel: m.folderParentLabel(),
              value: dlg.parentId,
              disabled: dlg.busy,
              options: [
                { value: "", label: m.folderRootOption() },
                ...allCols.map((row) => ({
                  value: row.item.id,
                  label: `${"  ".repeat(row.depth)}${row.item.name}`,
                })),
              ],
              onChange: (next) => {
                const cur = getLibraryOrgDialog();
                if (cur?.kind === "folderCreate") {
                  setLibraryOrgDialog({ ...cur, parentId: next });
                }
              },
            })}
          </div>`
        : nothing}
    </div>`;
    const footer: TemplateResult = html`
      <span class="grow"></span>
      ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
      ${button({
        label: m.settingsSaveBtn(),
        variant: "primary",
        disabled: dlg.busy || !dlg.name.trim(),
        onClick: () => void submit(),
      })}
    `;
    return { title, body, footer };
  }

  const title = `${m.folderMoveTitle()} · ${dlg.name}`;
  const excluded = getDescendantIds(lib.collections, dlg.id);
  const validTargets = flattenVisibleTree(
    lib.collections,
    lib.collections.map((c) => c.id),
    compareCollections,
  ).filter((r) => !excluded.has(r.item.id));
  const submit = async () => {
    if (dlg.busy) return;
    setLibraryOrgDialog({ ...dlg, busy: true });
    const ok = await moveCollectionFolder({
      id: dlg.id,
      expectedRevision: dlg.expectedRevision,
      parentId: dlg.parentId || undefined,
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
      <span class="dlg-label">${m.folderParentLabel()}</span>
      ${select({
        ariaLabel: m.folderParentLabel(),
        dialogFocus: true,
        value: dlg.parentId,
        disabled: dlg.busy,
        options: [
          { value: "", label: m.folderRootOption() },
          ...validTargets.map((row) => ({
            value: row.item.id,
            label: `${"  ".repeat(row.depth)}${row.item.name}`,
          })),
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "folderMove") {
            setLibraryOrgDialog({ ...cur, parentId: next });
          }
        },
      })}
    </div>
  </div>`;
  const footer: TemplateResult = html`
    <span class="grow"></span>
    ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
    ${button({ label: m.settingsSaveBtn(), variant: "primary", disabled: dlg.busy, onClick: () => void submit() })}
  `;
  return { title, body, footer };
}
