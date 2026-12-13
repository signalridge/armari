import { html, nothing, type TemplateResult } from "lit-html";
import type { AttachmentView, PaperGetOut } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  convertAttachmentToNote,
  createPaperNote,
  getAttachmentNoteSourceMap,
  isMarkdownAttachment,
  savePaperNote,
} from "../state/library";
import { badge } from "../../../ui/badge";
import { button, textarea } from "../../../ui/controls";
import { card } from "../../../ui/section";
import { truncate } from "../../../ui/truncate";
import { formatRelativeTime } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { formatPlatformPath } from "../../../ui/platform";
import { formatControlledAttachmentSummary } from "./detailAttachments";
import { renderSafeMarkdownBlocks } from "./DetailMetadataForm";
import { refreshDetailView } from "./detailShared";
import { requestDeleteNoteConfirm } from "./LibraryOrgDialogs";

let noteEditorPaperId: string | null = null;
let editingNoteId: string | null = null;
let editingNoteBody = "";
let newNoteBody = "";
let noteBusy = false;
const NOTE_COMPOSER_ID = "insp-note-composer";

export function resetDetailNotesDraft(): void {
  noteEditorPaperId = null;
  editingNoteId = null;
  editingNoteBody = "";
  newNoteBody = "";
  noteBusy = false;
}

registerLibraryScopedReset(resetDetailNotesDraft);

async function submitNewNote(paperId: string): Promise<void> {
  if (!newNoteBody.trim() || noteBusy) return;
  noteBusy = true;
  refreshDetailView();
  const ok = await createPaperNote(paperId, newNoteBody);
  noteBusy = false;
  if (ok) {
    newNoteBody = "";
  }
  refreshDetailView();
  // The button that had focus is gone after a post; keep the keyboard in the composer for the next note.
  if (ok) setTimeout(() => document.getElementById(NOTE_COMPOSER_ID)?.focus(), 0);
}

function syncNoteEditorPaper(paperId: string): void {
  if (noteEditorPaperId !== paperId) {
    noteEditorPaperId = paperId;
    editingNoteId = null;
    editingNoteBody = "";
    newNoteBody = "";
    noteBusy = false;
  }
}


export function renderNotesTab(paper: PaperGetOut): TemplateResult {
  syncNoteEditorPaper(paper.id);
  const app = appStore.get();
  const showDesktopPaths = app.inMyGo && app.canExposePaths;
  const { m, locale } = useMessages();
  const notes = paper.notes ?? [];
  const noteSources = getAttachmentNoteSourceMap(paper);
  const noteIdToAtt = new Map<string, AttachmentView>();
  for (const att of paper.attachments ?? []) {
    const nid = att.sha256 ? noteSources[att.sha256] : undefined;
    if (nid) {
      noteIdToAtt.set(nid, att);
    }
  }
  const mdAtts = (paper.attachments ?? []).filter((att) => isMarkdownAttachment(att));
  const pendingMdAtts = mdAtts.filter((att) => {
    const nid = att.sha256 ? noteSources[att.sha256] : undefined;
    return !(nid && notes.some((n) => n.id === nid));
  });

  const attDisplayLabel = (att: AttachmentView) =>
    showDesktopPaths && att.path
      ? formatPlatformPath(att.path, app.platform, true)
      : formatControlledAttachmentSummary(att, locale, m.detailFiles());

  return html`<div class="insp-stack">
    <div class="insp-composer">
      ${textarea({
        id: NOTE_COMPOSER_ID,
        rows: 2,
        ariaLabel: m.readerNotesNew(),
        placeholder: m.readerNotesPlaceholder(),
        value: newNoteBody,
        disabled: noteBusy,
        onKeyDown: (ev) => {
          if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
            ev.preventDefault();
            void submitNewNote(paper.id);
          }
        },
        onInput: (val) => {
          const wasEmpty = !newNoteBody.trim();
          newNoteBody = val;
          // The action appears with the first character instead of sitting under an empty box.
          if (wasEmpty !== !val.trim()) refreshDetailView();
        },
      })}
      ${newNoteBody.trim()
        ? html`<div class="insp-inline">
            <span class="grow"></span>
            ${button({
              label: m.readerNotesNew(),
              size: "sm",
              variant: "secondary",
              iconName: "plus",
              disabled: noteBusy,
              onClick: () => void submitNewNote(paper.id),
            })}
          </div>`
        : nothing}
    </div>

    ${pendingMdAtts.map((att) =>
      card({
        tone: "subtle",
        padding: "sm",
        children: html`<div class="insp-stack">
          <div class="insp-inline">
            <span
              class="${showDesktopPaths && att.path ? "mono" : "tnum"} ui-truncate ui-truncate-1 grow"
              title=${attDisplayLabel(att)}
            >
              ${attDisplayLabel(att)}
            </span>
            ${button({
              label: m.attachmentConvertToNoteBtn(),
              iconName: "sticky-note",
              size: "xs",
              variant: "secondary",
              title: m.attachmentConvertKeepSourceHint(),
              onClick: () => void convertAttachmentToNote(att.id, paper.id),
            })}
          </div>
          <div class="muted">${m.attachmentConvertKeepSourceHint()}</div>
        </div>`,
      }),
    )}

    ${notes.length === 0 && pendingMdAtts.length === 0
      ? html`<div class="muted">${m.readerNotesEmpty()}</div>`
      : notes.map((n, noteIdx) => {
          const sourceAtt = noteIdToAtt.get(n.id);
          const isEditing = editingNoteId === n.id;
          return card({
            padding: "sm",
            children: html`<div class="insp-stack">
              <div class="insp-note-head muted">
                <span class="insp-note-meta">
                  <span>${formatRelativeTime(n.updatedAt, locale)}</span>
                  ${n.revision > 1 ? html`<span>${m.revisionLabel(n.revision)}</span>` : nothing}
                </span>
                ${sourceAtt
                  ? badge({ label: m.noteSourceFromLabel(attDisplayLabel(sourceAtt)), tone: "ok" })
                  : nothing}
                <span class="insp-note-actions">
                ${!isEditing
                  ? button({
                      label: html`${m.toolbarEdit()}<span class="ui-visually-hidden"> ${m.noteOrdinalLabel(noteIdx + 1)}</span>`,
                      size: "xs",
                      variant: "ghost",
                      onClick: () => {
                        editingNoteId = n.id;
                        editingNoteBody = n.bodyMd;
                        refreshDetailView();
                      },
                    })
                  : nothing}
                ${!isEditing
                  ? button({
                      label: html`${m.readerNotesDeleteShort()}<span class="ui-visually-hidden"> ${m.noteOrdinalLabel(noteIdx + 1)}</span>`,
                      size: "xs",
                      variant: "danger",
                      disabled: noteBusy,
                      onClick: () => requestDeleteNoteConfirm(n.id, paper.id),
                    })
                  : nothing}
                </span>
              </div>
              ${isEditing
                ? html`${textarea({
                      rows: 5,
                      ariaLabel: m.detailTabNotes(),
                      value: editingNoteBody,
                      disabled: noteBusy,
                      onInput: (val) => {
                        editingNoteBody = val;
                      },
                    })}
                    <div class="insp-inline">
                      <span class="grow"></span>
                      ${button({
                        label: m.settingsCancel(),
                        size: "sm",
                        variant: "ghost",
                        disabled: noteBusy,
                        onClick: () => {
                          editingNoteId = null;
                          editingNoteBody = "";
                          refreshDetailView();
                        },
                      })}
                      ${button({
                        label: m.settingsSaveBtn(),
                        size: "sm",
                        variant: "primary",
                        disabled: noteBusy,
                        onClick: async () => {
                          if (!editingNoteBody.trim()) return;
                          noteBusy = true;
                          refreshDetailView();
                          const ok = await savePaperNote(n.id, paper.id, n.revision, editingNoteBody);
                          noteBusy = false;
                          if (ok) {
                            editingNoteId = null;
                            editingNoteBody = "";
                          }
                          refreshDetailView();
                        },
                      })}
                    </div>`
                : renderSafeMarkdownBlocks(n.bodyMd)}
            </div>`,
          });
        })}
  </div>`;
}
