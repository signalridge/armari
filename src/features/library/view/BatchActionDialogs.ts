import { html, nothing, type TemplateResult } from "lit-html";
import {
  applyTagsToPapers,
  batchUpdatePaperAttributes,
  compareCollections,
  flattenVisibleTree,
  libraryStore,
  setCollectionMembershipForPapers,
} from "../state/library";
import { button, segmentedControl, textInput } from "../../../ui/controls";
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

export type BatchActionDialogState = Extract<
  LibraryOrgDialogState,
  { kind: "batchTags" | "batchFolders" | "batchStatus" }
>;

export function openBatchTagsDialog(paperIds: string[]): void {
  if (paperIds.length === 0) return;
  setLibraryOrgDialog({ kind: "batchTags", paperIds: [...paperIds], addText: "", removeText: "", busy: false });
  openDialogFocus();
}

export function openBatchFoldersDialog(paperIds: string[]): void {
  if (paperIds.length === 0) return;
  const cols = libraryStore.get().collections;
  setLibraryOrgDialog({
    kind: "batchFolders",
    paperIds: [...paperIds],
    collectionId: cols[0]?.id ?? "",
    action: "add",
    busy: false,
  });
  openDialogFocus();
}

export function openBatchStatusDialog(paperIds: string[]): void {
  if (paperIds.length === 0) return;
  setLibraryOrgDialog({
    kind: "batchStatus",
    paperIds: [...paperIds],
    readStatus: "",
    flagged: "",
    privateVal: "",
    rating: "",
    busy: false,
  });
  openDialogFocus();
}

function parseCommaTags(raw: string): string[] {
  return raw
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);
}

export function renderBatchActionDialog(dlg: BatchActionDialogState): LibraryOrgDialogContent {
  const lib = libraryStore.get();
  const { m } = useMessages();

  if (dlg.kind === "batchTags") {
    const title = `${m.batchTagsBtn()} (${m.tableSelectedCount(dlg.paperIds.length)})`;
    const addSet = new Set(parseCommaTags(dlg.addText));
    const submit = async () => {
      const add = parseCommaTags(dlg.addText);
      const remove = parseCommaTags(dlg.removeText);
      if ((add.length === 0 && remove.length === 0) || dlg.busy) return;
      setLibraryOrgDialog({ ...dlg, busy: true });
      const ok = await applyTagsToPapers(dlg.paperIds, add, remove);
      if (ok) {
        closeLibraryOrgDialog();
      } else {
        const cur = getLibraryOrgDialog();
        if (cur) setLibraryOrgDialog({ ...cur, busy: false });
      }
    };
    const body: TemplateResult = html`<div class="dlg-stack">
      <div class="dlg-slot">
        <span class="dlg-label">${m.batchTagsAddLabel()}</span>
        ${textInput({
          value: dlg.addText,
          placeholder: m.tagNamePlaceholder(),
          ariaLabel: m.batchTagsAddLabel(),
          disabled: dlg.busy,
          dialogFocus: true,
          onInput: (val) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === "batchTags") {
              setLibraryOrgDialog({ ...cur, addText: val });
            }
          },
        })}
      </div>
      ${lib.tags.length > 0
        ? html`<div class="dlg-inline">
            ${lib.tags.map((t) => {
              const active = addSet.has(t.name);
              return button({
                label: t.name,
                size: "xs",
                variant: "secondary",
                selected: active,
                onClick: () => {
                  const cur = getLibraryOrgDialog();
                  if (cur?.kind !== "batchTags") return;
                  const next = new Set(parseCommaTags(cur.addText));
                  if (next.has(t.name)) next.delete(t.name);
                  else next.add(t.name);
                  setLibraryOrgDialog({ ...cur, addText: Array.from(next).join(", ") });
                },
              });
            })}
          </div>`
        : nothing}
      <div class="dlg-slot">
        <span class="dlg-label">${m.batchTagsRemoveLabel()}</span>
        ${textInput({
          value: dlg.removeText,
          placeholder: m.tagNamePlaceholder(),
          ariaLabel: m.batchTagsRemoveLabel(),
          disabled: dlg.busy,
          onInput: (val) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === "batchTags") {
              setLibraryOrgDialog({ ...cur, removeText: val });
            }
          },
        })}
      </div>
    </div>`;
    const footer: TemplateResult = html`
      <span class="grow"></span>
      ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
      ${button({
        label: m.settingsSaveBtn(),
        variant: "primary",
        disabled:
          dlg.busy ||
          (parseCommaTags(dlg.addText).length === 0 && parseCommaTags(dlg.removeText).length === 0),
        onClick: () => void submit(),
      })}
    `;
    return { title, body, footer };
  }

  if (dlg.kind === "batchFolders") {
    const title = `${m.batchFoldersBtn()} (${m.tableSelectedCount(dlg.paperIds.length)})`;
    const cols = flattenVisibleTree(
      lib.collections,
      lib.collections.map((c) => c.id),
      compareCollections,
    );
    const submit = async () => {
      if (!dlg.collectionId || dlg.busy) return;
      setLibraryOrgDialog({ ...dlg, busy: true });
      const ok = await setCollectionMembershipForPapers(dlg.paperIds, dlg.collectionId, dlg.action);
      if (ok) {
        closeLibraryOrgDialog();
      } else {
        const cur = getLibraryOrgDialog();
        if (cur) setLibraryOrgDialog({ ...cur, busy: false });
      }
    };
    const body: TemplateResult = html`<div class="dlg-stack">
      ${segmentedControl({
        ariaLabel: m.batchFoldersBtn(),
        size: "sm",
        value: dlg.action,
        options: [
          { value: "add", label: m.batchFolderActionAdd() },
          { value: "remove", label: m.batchFolderActionRemove() },
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "batchFolders") {
            setLibraryOrgDialog({ ...cur, action: next });
          }
        },
      })}
      <div class="dlg-slot">
        <span class="dlg-label">${m.detailFolders()}</span>
        ${select({
          ariaLabel: m.detailFolders(),
          dialogFocus: true,
          value: dlg.collectionId,
          disabled: dlg.busy || cols.length === 0,
          options:
            cols.length === 0
              ? [{ value: "", label: m.detailNoFolders() }]
              : cols.map((row) => ({
                  value: row.item.id,
                  label: `${"  ".repeat(row.depth)}${row.item.name}`,
                })),
          onChange: (next) => {
            const cur = getLibraryOrgDialog();
            if (cur?.kind === "batchFolders") {
              setLibraryOrgDialog({ ...cur, collectionId: next });
            }
          },
        })}
      </div>
    </div>`;
    const footer: TemplateResult = html`
      <span class="grow"></span>
      ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
      ${button({
        label: m.settingsSaveBtn(),
        variant: "primary",
        disabled: dlg.busy || !dlg.collectionId,
        onClick: () => void submit(),
      })}
    `;
    return { title, body, footer };
  }

  const title = `${m.batchStatusBtn()} (${m.tableSelectedCount(dlg.paperIds.length)})`;
  const hasAnyChange =
    Boolean(dlg.readStatus) ||
    Boolean(dlg.flagged) ||
    Boolean(dlg.privateVal) ||
    Boolean(dlg.rating);
  const submit = async () => {
    if (!hasAnyChange || dlg.busy) return;
    setLibraryOrgDialog({ ...dlg, busy: true });
    const patch: {
      readStatus?: string;
      flagged?: boolean;
      private?: boolean;
      rating?: number;
    } = {};
    if (dlg.readStatus) patch.readStatus = dlg.readStatus;
    if (dlg.flagged) patch.flagged = dlg.flagged === "true";
    if (dlg.privateVal) patch.private = dlg.privateVal === "true";
    if (dlg.rating) patch.rating = Number.parseInt(dlg.rating, 10);
    await batchUpdatePaperAttributes(dlg.paperIds, patch);
    closeLibraryOrgDialog();
  };
  const body: TemplateResult = html`<div class="dlg-stack">
    <div class="dlg-slot">
      <span class="dlg-label">${m.detailReadStatus()}</span>
      ${select({
        ariaLabel: m.detailReadStatus(),
        dialogFocus: true,
        value: dlg.readStatus,
        options: [
          { value: "" as const, label: m.settingsValueNotSet() },
          { value: "unread" as const, label: m.detailStatusUnread() },
          { value: "reading" as const, label: m.detailStatusReading() },
          { value: "read" as const, label: m.detailStatusRead() },
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "batchStatus") {
            setLibraryOrgDialog({ ...cur, readStatus: next });
          }
        },
      })}
    </div>
    <div class="dlg-slot">
      <span class="dlg-label">${m.detailFlagLabel()}</span>
      ${select({
        ariaLabel: m.detailFlagLabel(),
        value: dlg.flagged,
        options: [
          { value: "" as const, label: m.settingsValueNotSet() },
          { value: "true" as const, label: m.toolbarFlag() },
          { value: "false" as const, label: m.toolbarUnflag() },
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "batchStatus") {
            setLibraryOrgDialog({ ...cur, flagged: next });
          }
        },
      })}
    </div>
    <div class="dlg-slot">
      <span class="dlg-label">${m.detailRating()}</span>
      ${select({
        ariaLabel: m.detailRating(),
        value: dlg.rating,
        options: [
          { value: "" as const, label: m.settingsValueNotSet() },
          { value: "0" as const, label: "0" },
          { value: "1" as const, label: "1" },
          { value: "2" as const, label: "2" },
          { value: "3" as const, label: "3" },
          { value: "4" as const, label: "4" },
          { value: "5" as const, label: "5" },
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "batchStatus") {
            setLibraryOrgDialog({ ...cur, rating: next });
          }
        },
      })}
    </div>
    <div class="dlg-slot">
      <span class="dlg-label">${m.detailPrivateLabel()}</span>
      ${select({
        ariaLabel: m.detailPrivateLabel(),
        value: dlg.privateVal,
        options: [
          { value: "" as const, label: m.settingsValueNotSet() },
          { value: "true" as const, label: m.valueYes() },
          { value: "false" as const, label: m.valueNo() },
        ],
        onChange: (next) => {
          const cur = getLibraryOrgDialog();
          if (cur?.kind === "batchStatus") {
            setLibraryOrgDialog({ ...cur, privateVal: next });
          }
        },
      })}
    </div>
  </div>`;
  const footer: TemplateResult = html`
    <span class="grow"></span>
    ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
    ${button({
      label: m.settingsSaveBtn(),
      variant: "primary",
      disabled: dlg.busy || !hasAnyChange,
      onClick: () => void submit(),
    })}
  `;
  return { title, body, footer };
}
