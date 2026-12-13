import { html, nothing, type TemplateResult } from "lit-html";
import { unsafeHTML } from "lit-html/directives/unsafe-html.js";
import { renderSafeMarkdown } from "../engine/markdown";
import { button, iconButton, segmentedControl } from "../../../ui/controls";
import { useMessages } from "../../../i18n/i18n";
import {
  annotationsStore,
  deleteNote,
  flushNoteSave,
  getNotesByPaper,
  retryNewNoteCreate,
  saveOrCreateNewNote,
  scheduleNoteSave,
} from "./annotationsState";
import { requestDeleteReaderNoteConfirm } from "../../library";
import { showOpError } from "../../../shell/app";
import { readerIcon } from "./icons";
import { getActiveTab, readerStore } from "./readerState";

type NotesTabMode = "write" | "preview" | "split";

let notesTab: NotesTabMode = "split";
let activeNoteId: string | null = null;
let lastPaperId: string | null = null;
let draftBody = "";
let creatingBusy = false;
// True while the user has asked for a new note and not typed/created it yet; keeps
// syncPaperAndNote from reselecting the first existing note.
let composingNew = false;

export function resetNotesEditorState(): void {
  activeNoteId = null;
  lastPaperId = null;
  draftBody = "";
  creatingBusy = false;
  composingNew = false;
}

/** Starts composing a new note: no active note, empty draft. */
function beginNewNoteDraft(): void {
  activeNoteId = null;
  draftBody = "";
  composingNew = true;
}

/** Whether the "saved" label applies to a note with this save status (unknown = untouched = saved). */
function noteShowsSaved(status: string | undefined): boolean {
  return status === undefined || status === "saved";
}

function syncPaperAndNote(paperId: string | null): void {
  if (!paperId) {
    composingNew = false;
    lastPaperId = null;
    activeNoteId = null;
    draftBody = "";
    return;
  }

  const aState = annotationsStore.get();
  const paperNotes = getNotesByPaper(paperId);

  if (lastPaperId !== paperId) {
    lastPaperId = paperId;
    composingNew = false;
    if (aState.pendingNewNoteDrafts[paperId] !== undefined) {
      activeNoteId = null;
      draftBody = aState.pendingNewNoteDrafts[paperId] ?? "";
    } else if (paperNotes.length > 0) {
      activeNoteId = paperNotes[0]!.id;
      draftBody = paperNotes[0]!.bodyMd;
    } else {
      activeNoteId = null;
      draftBody = "";
    }
    return;
  }

  if (activeNoteId) {
    const found = paperNotes.find((n) => n.id === activeNoteId);
    if (!found) {
      if (paperNotes.length > 0) {
        activeNoteId = paperNotes[0]!.id;
        draftBody = paperNotes[0]!.bodyMd;
      } else {
        activeNoteId = null;
        draftBody = aState.pendingNewNoteDrafts[paperId] ?? "";
      }
    }
  } else if (!composingNew && paperNotes.length > 0 && aState.pendingNewNoteDrafts[paperId] === undefined) {
    activeNoteId = paperNotes[0]!.id;
    draftBody = paperNotes[0]!.bodyMd;
  }
}

export interface NotesEditorProps {
  onChanged: () => void;
}

export function renderNotesEditor(props: NotesEditorProps): TemplateResult | typeof nothing {
  const rState = readerStore.get();
  if (!rState.notesPanelOpen) return nothing;

  const { m } = useMessages();
  const tab = getActiveTab();
  const paperId = tab?.paperId ?? null;

  const aState = annotationsStore.get();
  syncPaperAndNote(paperId);

  const paperNotes = paperId ? getNotesByPaper(paperId) : [];
  const createError = paperId ? aState.newNoteCreateError[paperId] ?? null : null;
  const saveError = activeNoteId ? aState.noteSaveError[activeNoteId] ?? null : null;
  const activeNote = activeNoteId ? paperNotes.find((n) => n.id === activeNoteId) ?? null : null;

  const handleSelectNote = async (noteId: string) => {
    if (activeNoteId && activeNoteId !== noteId) {
      await flushNoteSave(activeNoteId);
    }
    activeNoteId = noteId;
    composingNew = false;
    const found = paperNotes.find((n) => n.id === noteId);
    draftBody = found?.bodyMd ?? "";
    props.onChanged();
  };

  const handleNewNote = async () => {
    if (!paperId || creatingBusy) return;
    creatingBusy = true;
    try {
      if (activeNoteId) {
        await flushNoteSave(activeNoteId);
        beginNewNoteDraft();
      } else if (draftBody.trim()) {
        const created = await saveOrCreateNewNote(paperId, draftBody);
        if (created) {
          composingNew = false;
          activeNoteId = created.id;
          draftBody = created.bodyMd;
        }
      } else {
        const created = await saveOrCreateNewNote(paperId, "# Notes\n\n");
        if (created) {
          composingNew = false;
          activeNoteId = created.id;
          draftBody = created.bodyMd;
        }
      }
      props.onChanged();
    } finally {
      creatingBusy = false;
    }
  };

  // Notes have no trash, so the delete is final: ask first (same dialog as the library note delete).
  const handleDeleteNote = () => {
    if (!activeNoteId) return;
    const targetId = activeNoteId;
    requestDeleteReaderNoteConfirm(async () => {
      try {
        await deleteNote(targetId);
      } catch (err) {
        showOpError(err, "danger");
        return false;
      }
      if (activeNoteId === targetId) activeNoteId = null;
      syncPaperAndNote(paperId);
      props.onChanged();
      return true;
    });
  };

  const handleBodyInput = (ev: Event) => {
    const val = (ev.target as HTMLTextAreaElement).value;
    draftBody = val;
    if (!paperId) return;
    if (activeNoteId) {
      scheduleNoteSave(activeNoteId, val);
    } else {
      annotationsStore.update((s) => ({
        ...s,
        pendingNewNoteDrafts: { ...s.pendingNewNoteDrafts, [paperId]: val },
      }));
    }
    if (notesTab !== "write") {
      props.onChanged();
    }
  };

  const handleBlur = async () => {
    if (activeNoteId) {
      await flushNoteSave(activeNoteId);
    } else if (paperId && draftBody.trim() && !creatingBusy) {
      creatingBusy = true;
      try {
        const created = await saveOrCreateNewNote(paperId, draftBody);
        if (created) {
          composingNew = false;
          activeNoteId = created.id;
          draftBody = created.bodyMd;
          props.onChanged();
        }
      } finally {
        creatingBusy = false;
      }
    }
  };

  const previewHtml = renderSafeMarkdown(draftBody);

  return html`
    <aside class="reader-notes-panel" aria-label=${m.readerNotesTitle()}>
      <div class="reader-notes-header">
        <span>${m.readerNotesTitle()}</span>
        <div class="reader-notes-actions">
          ${button({
            label: m.readerNotesNew(),
            iconName: "plus",
            size: "sm",
            variant: "secondary",
            disabled: !paperId || creatingBusy,
            onClick: () => void handleNewNote(),
          })}
          ${iconButton({
            iconName: "x",
            size: "xs",
            ariaLabel: m.readerClose(),
            title: m.readerClose(),
            onClick: () => readerStore.update((s) => ({ ...s, notesPanelOpen: false })),
          })}
        </div>
      </div>

      ${paperNotes.length > 0
        ? html`
            <div class="reader-notes-chips">
              ${paperNotes.map((note, idx) =>
                button({
                  label: `#${idx + 1}`,
                  size: "sm",
                  variant: "ghost",
                  selected: note.id === activeNoteId,
                  onClick: () => void handleSelectNote(note.id),
                }),
              )}
              ${activeNote
                ? html`<span class="reader-notes-spacer"></span>
                    ${button({
                      label: m.readerNotesDeleteShort(),
                      iconName: "trash-2",
                      size: "xs",
                      variant: "danger",
                      title: m.readerNotesDelete(),
                      ariaLabel: m.readerNotesDelete(),
                      onClick: () => handleDeleteNote(),
                    })}`
                : nothing}
            </div>
          `
        : nothing}

      <div class="reader-notes-mode">
        ${segmentedControl<NotesTabMode>({
          ariaLabel: m.readerNotesTitle(),
          size: "sm",
          value: notesTab,
          options: [
            { value: "write", label: m.readerNotesWrite() },
            { value: "preview", label: m.readerNotesPreview() },
            { value: "split", label: m.readerNotesSplit() },
          ],
          onChange: (next) => {
            notesTab = next;
            props.onChanged();
          },
        })}
        <span class="reader-notes-status">
          ${activeNote && noteShowsSaved(aState.noteSaveStatus[activeNote.id]) ? m.readerNotesSaved() : ""}
        </span>
      </div>

      ${createError
        ? html`
            <div class="reader-notes-error" role="alert">
              <span class="reader-banner-msg">
                ${readerIcon("circle-x", 14)}
                <span>${createError}</span>
              </span>
              ${button({
                label: m.readerNotesRetry(),
                size: "xs",
                variant: "secondary",
                onClick: () => {
                  if (paperId) void retryNewNoteCreate(paperId);
                },
              })}
            </div>
          `
        : nothing}

      ${saveError
        ? html`
            <div class="reader-notes-error" role="alert">
              <span class="reader-banner-msg">
                ${readerIcon("circle-x", 14)}
                <span>${saveError}</span>
              </span>
            </div>
          `
        : nothing}

      <div class="reader-notes-body" data-mode=${notesTab}>
        ${notesTab === "write" || notesTab === "split"
          ? html`
              <textarea
                class="reader-notes-textarea"
                ?disabled=${!paperId}
                placeholder=${paperId ? m.readerNotesPlaceholder() : m.readerNotesEmpty()}
                .value=${draftBody}
                @input=${handleBodyInput}
                @blur=${() => void handleBlur()}
              ></textarea>
            `
          : nothing}
        ${notesTab === "preview" || (notesTab === "split" && Boolean(draftBody.trim()))
          ? html`
              <div class="reader-notes-preview">
                ${draftBody.trim()
                  ? unsafeHTML(previewHtml)
                  : html`<span class="reader-notes-empty">${m.readerNotesEmpty()}</span>`}
              </div>
            `
          : nothing}
      </div>
    </aside>
  `;
}
