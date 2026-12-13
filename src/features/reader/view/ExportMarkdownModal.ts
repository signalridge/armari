import { html, nothing, type TemplateResult } from "lit-html";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard, triggerBlobDownload } from "../../../ui/platform";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  annotationsStore,
  exportAnnotationsMarkdown,
  getAnnotationsByAttachment,
  getExportTemplate,
  setExportTemplate,
} from "./annotationsState";
import { getActiveTab, readerStore } from "./readerState";

export interface ExportMarkdownModalProps {
  open: boolean;
  onClose: () => void;
  onChanged: () => void;
}

let copiedBanner = false;
let copiedTimer: ReturnType<typeof setTimeout> | null = null;
let draftTemplate: string | null = null;
let includeImages = false;
let templateSaving = false;
let previewMarkdown = "";
let previewKey = "";
let previewSeq = 0;

export function resetExportMarkdownModalState(): void {
  if (copiedTimer) {
    clearTimeout(copiedTimer);
    copiedTimer = null;
  }
  copiedBanner = false;
  draftTemplate = null;
  includeImages = false;
  templateSaving = false;
  previewMarkdown = "";
  previewKey = "";
  previewSeq += 1;
}

registerLibraryScopedReset(resetExportMarkdownModalState);

export function downloadMarkdownFile(markdown: string, rawBaseName: string): void {
  const baseName = rawBaseName
    .replace(/[^a-zA-Z0-9_-]+/g, "-")
    .replace(/^-|-$/g, "")
    .toLowerCase();
  triggerBlobDownload(
    new Blob([markdown], { type: "text/markdown;charset=utf-8" }),
    `${baseName || "annotations"}.md`,
  );
}

export function renderExportMarkdownModal(
  props: ExportMarkdownModalProps,
): TemplateResult | typeof nothing {
  if (!props.open) {
    draftTemplate = null;
    previewMarkdown = "";
    previewKey = "";
    previewSeq += 1;
    return nothing;
  }

  const { m } = useMessages();
  const aState = annotationsStore.get();
  const tab = getActiveTab();

  if (draftTemplate === null) {
    draftTemplate = aState.exportTemplate;
    void getExportTemplate().then((tpl) => {
      if (draftTemplate === "") draftTemplate = tpl;
      props.onChanged();
    });
  }

  const attachmentId = tab?.attachmentId ?? "";
  const activeViewer = readerStore.get().viewer;
  const anns = attachmentId ? getAnnotationsByAttachment(attachmentId) : [];
  const tpl = draftTemplate ?? aState.exportTemplate;
  const annsSig = anns.map((a) => `${a.id}:${a.revision}`).join(",");
  const nextPreviewKey = `${attachmentId}|${annsSig}|${tpl}|${includeImages}|${Boolean(activeViewer)}|${tab?.title ?? ""}|${tab?.citationKey ?? ""}`;
  if (attachmentId && previewKey !== nextPreviewKey) {
    previewKey = nextPreviewKey;
    const seq = ++previewSeq;
    void exportAnnotationsMarkdown(attachmentId, {
      template: tpl,
      title: tab?.title,
      citationKey: tab?.citationKey ?? undefined,
      includeImages,
      viewer: activeViewer,
    })
      .then((md) => {
        if (seq !== previewSeq) return;
        previewMarkdown = md;
        props.onChanged();
      })
      .catch((err) => {
        if (seq !== previewSeq) return;
        previewMarkdown = err instanceof Error ? err.message : String(err);
        props.onChanged();
      });
  }
  const markdown = previewMarkdown;

  const handleCopy = async () => {
    const ok = await copyToClipboard(markdown);
    if (ok) {
      copiedBanner = true;
      props.onChanged();
      if (copiedTimer) clearTimeout(copiedTimer);
      copiedTimer = setTimeout(() => {
        copiedBanner = false;
        props.onChanged();
      }, 2000);
    }
  };

  const handleDownload = () => {
    downloadMarkdownFile(markdown, tab?.citationKey || tab?.title || "annotations");
  };

  const handleSaveTemplate = async () => {
    templateSaving = true;
    props.onChanged();
    try {
      await setExportTemplate(draftTemplate ?? "");
    } finally {
      templateSaving = false;
      props.onChanged();
    }
  };

  return dialog({
    open: props.open,
    size: "md",
    title: m.readerExportModalTitle(),
    closeLabel: m.readerClose(),
    onClose: props.onClose,
    content: html`
      <div class="reader-export-bar">
        <span class="reader-export-label">
          ${m.readerExportTemplateLabel()}
        </span>
        <div class="reader-export-input-box">
          ${textInput({
            size: "sm",
            placeholder: m.readerExportTemplatePlaceholder(),
            ariaLabel: m.readerExportTemplateLabel(),
            value: draftTemplate ?? "",
            onInput: (val) => {
              draftTemplate = val;
              props.onChanged();
            },
          })}
        </div>
        ${button({
          label: m.readerExportTemplateSave(),
          size: "sm",
          variant: "secondary",
          disabled: templateSaving,
          onClick: () => void handleSaveTemplate(),
        })}
      </div>

      ${toggle({
        checked: includeImages,
        label: m.exportIncludeImages(),
        ariaLabel: m.exportIncludeImages(),
        onToggle: (next) => {
          includeImages = next;
          props.onChanged();
        },
      })}

      <textarea
        class="reader-export-preview"
        readonly
        aria-label=${m.readerExportModalTitle()}
        .value=${markdown}
      ></textarea>
    `,
    footer: html`
      ${copiedBanner
        ? html`<span class="reader-export-copied">${m.readerExportCopied()}</span>`
        : nothing}
      ${button({
        label: m.readerExportDownload(),
        iconName: "download",
        variant: "secondary",
        onClick: handleDownload,
      })}
      ${button({
        label: m.readerExportCopy(),
        iconName: "copy",
        variant: "primary",
        onClick: () => void handleCopy(),
      })}
    `,
  });
}
