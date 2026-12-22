import { html, nothing, type TemplateResult } from "lit-html";
import { createTagDef, findTagNamed, updateTagDef } from "../state/library";
import { button, textInput } from "../../../ui/controls";
import { openDialogFocus } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  setLibraryOrgDialog,
  type LibraryOrgDialogContent,
  type LibraryOrgDialogState,
} from "./LibraryOrgDialogs";

const TAG_SWATCHES = [
  "var(--tag-1)",
  "var(--tag-2)",
  "var(--tag-3)",
  "var(--tag-4)",
  "var(--tag-5)",
  "var(--tag-6)",
];

export type TagDialogState = Extract<
  LibraryOrgDialogState,
  { kind: "tagCreate" | "tagEdit" }
>;

export function openTagCreateDialog(): void {
  setLibraryOrgDialog({ kind: "tagCreate", name: "", color: TAG_SWATCHES[0]!, busy: false });
  openDialogFocus();
}

export function openTagEditDialog(
  id: string,
  oldName: string,
  expectedRevision: number,
  color: string,
): void {
  setLibraryOrgDialog({
    kind: "tagEdit",
    id,
    oldName,
    expectedRevision,
    name: oldName,
    color: color || TAG_SWATCHES[0]!,
    busy: false,
  });
  openDialogFocus();
}

function renderTagSwatchPicker(
  selectedColor: string,
  onSelect: (color: string) => void,
): TemplateResult {
  const { m } = useMessages();
  return html`<div class="tag-swatch-strip">
    ${TAG_SWATCHES.map(
      (c, idx) => html`<button
        type="button"
        class="tag-swatch-btn ${selectedColor === c ? "active" : ""}"
        style="background:${c}"
        aria-label=${m.tagColorSwatchAria(idx + 1)}
        title=${m.tagColorSwatchAria(idx + 1)}
        aria-pressed=${selectedColor === c ? "true" : "false"}
        @click=${() => onSelect(c)}
      ></button>`,
    )}
  </div>`;
}

export function renderTagDialog(dlg: TagDialogState): LibraryOrgDialogContent {
  const { m } = useMessages();
  const isCreate = dlg.kind === "tagCreate";
  const title = isCreate ? m.tagCreateTitle() : m.tagEditTitle();
  const mergeTarget = dlg.kind === "tagEdit" ? findTagNamed(dlg.name, dlg.id) : undefined;
  const submit = async () => {
    if (!dlg.name.trim() || dlg.busy) return;
    setLibraryOrgDialog({ ...dlg, busy: true });
    const ok = isCreate
      ? await createTagDef({ name: dlg.name, color: dlg.color })
      : await updateTagDef({
          id: dlg.id,
          oldName: dlg.oldName,
          expectedRevision: dlg.expectedRevision,
          name: mergeTarget?.name ?? dlg.name,
          merge: Boolean(mergeTarget),
          color: dlg.color,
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
      <span class="dlg-label">${m.tagNameLabel()}</span>
      ${textInput({
        value: dlg.name,
        placeholder: m.tagNamePlaceholder(),
        ariaLabel: m.tagNameLabel(),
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
      ${mergeTarget ? html`<div class="dlg-note" role="status">${m.tagMergeHint(mergeTarget.name)}</div>` : nothing}
    </div>
    <div class="dlg-slot">
      <span class="dlg-label">${m.tagColorLabel()}</span>
      ${renderTagSwatchPicker(dlg.color, (color) => {
        const cur = getLibraryOrgDialog();
        if (cur?.kind === dlg.kind) {
          setLibraryOrgDialog({ ...cur, color });
        }
      })}
    </div>
  </div>`;
  const footer: TemplateResult = html`
    <span class="grow"></span>
    ${button({ label: m.settingsCancel(), disabled: dlg.busy, onClick: () => closeLibraryOrgDialog() })}
    ${button({
      label: mergeTarget ? m.tagMergeBtn() : m.settingsSaveBtn(),
      variant: "primary",
      disabled: dlg.busy || !dlg.name.trim(),
      onClick: () => void submit(),
    })}
  `;
  return { title, body, footer };
}
