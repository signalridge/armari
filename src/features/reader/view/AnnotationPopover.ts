import { html, nothing, type TemplateResult } from "lit-html";
import type { Annotation, AnnotationColor } from "../engine/types";
import { button, textarea } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import { formatOpError } from "../../../api/client";
import { showToast, showOpError } from "../../../shell/app";
import { requestDeleteAnnotationConfirm } from "../../library";
import {
  annotationsStore,
  deleteAnnotation,
  ensureAnnotationImagePreview,
  SEMANTIC_HIGHLIGHTS,
  semanticColorLabel,
  updateAnnotation,
} from "./annotationsState";
import { copyQuote } from "./copyQuote";
import { readerStore } from "./readerState";
import {
  copyDataUrlImage,
  downloadDataUrlPng,
} from "./regionCapture";

export interface AnnotationPopoverProps {
  annotation: Annotation | null;
  onClose: () => void;
  onChanged: () => void;
}

let draftAnnotationId: string | null = null;
let draftComment = "";
let draftColor: AnnotationColor = "key";
let busy = false;

/** Forgets the working copy so the next open starts from the saved annotation, never from an abandoned draft. */
export function resetAnnotationDraft(): void {
  draftAnnotationId = null;
  draftComment = "";
  draftColor = "key";
  busy = false;
}

export function renderAnnotationPopover(
  props: AnnotationPopoverProps,
): TemplateResult | typeof nothing {
  if (!props.annotation) {
    resetAnnotationDraft();
    return nothing;
  }

  const ann = props.annotation;
  if (draftAnnotationId !== ann.id) {
    draftAnnotationId = ann.id;
    draftComment = ann.comment;
    draftColor = ann.color;
  }

  const { m } = useMessages();

  // Every way out (Cancel, Escape, the close button, a successful save, delete) drops the draft first.
  const close = (): void => {
    resetAnnotationDraft();
    props.onClose();
  };

  const handleSave = async () => {
    if (busy) return;
    busy = true;
    props.onChanged();
    try {
      await updateAnnotation(ann.id, {
        color: draftColor,
        comment: draftComment,
      });
      close();
    } finally {
      busy = false;
      props.onChanged();
    }
  };

  // Deleting is final (annotations have no trash), so ask first like note delete does.
  const handleDelete = () => {
    if (busy) return;
    requestDeleteAnnotationConfirm(async () => {
      busy = true;
      props.onChanged();
      try {
        await deleteAnnotation(ann.id);
        close();
        return true;
      } catch (err) {
        showOpError(err, "danger");
        return false;
      } finally {
        busy = false;
        props.onChanged();
      }
    });
  };

  return dialog({
    open: true,
    size: "sm",
    title: `${m.readerAnnotationEdit()} · ${m.listPageLabel(String(ann.pageIndex + 1))} · ${semanticColorLabel(draftColor, m)}`,
    closeLabel: m.readerClose(),
    onClose: close,
    content: html`
      ${ann.type === "image"
        ? (() => {
            const previewUrl = annotationsStore.get().imagePreviews[ann.id];
            const viewer = readerStore.get().viewer;
            if (!previewUrl && viewer) {
              void ensureAnnotationImagePreview(ann, viewer, props.onChanged);
            }
            return previewUrl
              ? html`<div class="reader-ann-image-box">
                  <img class="reader-ann-thumb" src=${previewUrl} alt=${m.readerAnnotationImageArea()} />
                  <div class="reader-ann-image-actions">
                    ${button({
                      label: m.annotCopyImage(),
                      iconName: "copy",
                      size: "sm",
                      variant: "secondary",
                      onClick: () => void copyDataUrlImage(previewUrl),
                    })}
                    ${button({
                      label: m.annotDownloadImage(),
                      iconName: "download",
                      size: "sm",
                      variant: "secondary",
                      onClick: () =>
                        downloadDataUrlPng(previewUrl, `annotation-p${ann.pageIndex + 1}-${ann.id.slice(0, 8)}.png`),
                    })}
                  </div>
                </div>`
              : nothing;
          })()
        : ann.text
          ? html`<blockquote class="reader-ann-quote" data-paper-content>${ann.text}</blockquote>
              <div class="reader-ann-image-actions">
                ${button({
                  label: m.readerCopyQuote(),
                  iconName: "copy",
                  size: "sm",
                  variant: "secondary",
                  onClick: () => void copyQuote(ann.text, ann.pageIndex),
                })}
              </div>`
          : nothing}

      <div class="reader-swatch-row" role="group" aria-label=${m.readerSemanticAria()}>
        ${SEMANTIC_HIGHLIGHTS.map((sem) => {
          const label = semanticColorLabel(sem.id, m);
          const active = draftColor === sem.id;
          return html`
            <button
              type="button"
              class=${active ? "reader-semantic-swatch is-active" : "reader-semantic-swatch"}
              data-semantic=${sem.id}
              data-color=${sem.id}
              data-line=${sem.lineStyle}
              aria-pressed=${active ? "true" : "false"}
              aria-label=${label}
              title=${label}
              @click=${() => {
                draftColor = sem.id;
                props.onChanged();
              }}
            >
              <span
                class="reader-semantic-dot"
                style=${`background-color: ${sem.lineVar}`}
              ></span>
              <span class="reader-semantic-line" data-line=${sem.lineStyle}></span>
            </button>
          `;
        })}
      </div>

      ${textarea({
        className: "reader-popover-textarea",
        rows: 4,
        ariaLabel: m.readerAnnotationCommentPlaceholder(),
        placeholder: m.readerAnnotationCommentPlaceholder(),
        value: draftComment,
        dialogFocus: true,
        disabled: busy,
        onInput: (val) => {
          draftComment = val;
        },
        // Cmd/Ctrl+Enter saves, as in the notes composer.
        onKeyDown: (ev) => {
          if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) {
            ev.preventDefault();
            void handleSave();
          }
        },
      })}
    `,
    footer: html`
      ${button({
        label: m.readerAnnotationDelete(),
        iconName: "trash-2",
        size: "sm",
        variant: "danger",
        disabled: busy,
        onClick: handleDelete,
      })}
      <span class="reader-notes-spacer"></span>
      ${button({
        label: m.readerCancel(),
        size: "sm",
        variant: "secondary",
        onClick: close,
      })}
      ${button({
        label: m.readerAnnotationSave(),
        size: "sm",
        variant: "primary",
        disabled: busy,
        onClick: () => void handleSave(),
      })}
    `,
  });
}
