import { html, nothing, type TemplateResult } from "lit-html";
import { formatOpError, getOpClient } from "../../../api/client";
import { exportAttachmentHost, pickLocalFilesHost, revealAttachmentHost } from "../../../api/host";
import type { AttachmentView, PaperGetOut } from "../../../api/ops.gen";
import { appStore, showToast } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { isMarkdownAttachment, loadLibrary, loadPaperDetail } from "../state/library";
import {
  checkAttachmentFile,
  convertAttachmentToManaged,
  deleteAttachmentById,
  openAttachmentWithDefaultApp,
  renameAttachmentByTemplate,
  useNewAttachmentFile,
} from "../state/attachmentActions";
import { libraryStore } from "../state/store";
import { badge } from "../../../ui/badge";
import { button, iconButton, menuPopover, type MenuItem } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { formatFileStateLabel, useMessages } from "../../../i18n/i18n";
import type { Messages } from "../../../locales";
import { formatBytes, formatPlatformPath } from "../../../ui/platform";
import { truncate } from "../../../ui/truncate";
import { requestDeleteAttachmentConfirm } from "./LibraryOrgDialogs";

/** The attachment whose overflow menu is open (at most one at a time). */
let openMenuAttachmentId: string | null = null;

export function resetDetailAttachmentsDraft(): void {
  openMenuAttachmentId = null;
}

registerLibraryScopedReset(resetDetailAttachmentsDraft);

/** Opens (or with null closes) the overflow menu of one attachment row. */
export function setAttachmentMenu(id: string | null): void {
  openMenuAttachmentId = id;
  libraryStore.update((s) => ({ ...s }));
}

export function suggestedAttachmentName(att: AttachmentView, paper: PaperGetOut): string {
  if (att.path && att.linkMode === "managed") {
    const normalized = att.path.replace(/\\/g, "/");
    const base = normalized.split("/").pop();
    if (base) return base;
  }
  const stem = (paper.citationKey || paper.title || att.id).trim().slice(0, 80);
  if (att.contentType === "application/pdf") {
    return stem.toLowerCase().endsWith(".pdf") ? stem : `${stem}.pdf`;
  }
  return stem;
}

export async function handleRelinkAttachment(att: AttachmentView, paper: PaperGetOut): Promise<void> {
  const { m } = useMessages();
  try {
    const picked = await pickLocalFilesHost();
    if (!picked || picked.length === 0) return;
    const targetPath = picked[0]?.trim();
    if (!targetPath) return;
    await getOpClient().attachment.relink({ id: att.id, path: targetPath });
    showToast(m.detailAttachmentRelinked(), "ok");
    await loadPaperDetail(paper.id);
    void loadLibrary(true);
  } catch (err) {
    const msg = err instanceof Error ? err.message : formatOpError(err);
    showToast(msg, "danger");
  }
}

export async function handleExportAttachment(att: AttachmentView, paper: PaperGetOut): Promise<void> {
  const app = appStore.get();
  const { m } = useMessages();
  try {
    const res = await exportAttachmentHost(att.id, suggestedAttachmentName(att, paper));
    if (!res.exported) return;
    const name = res.filename || suggestedAttachmentName(att, paper);
    showToast(app.inMyGo ? m.detailExportedToast(name) : m.detailDownloadedToast(name));
  } catch (err) {
    const msg = err instanceof Error ? err.message : formatOpError(err);
    showToast(msg, "danger");
  }
}

export function formatControlledAttachmentSummary(
  att: AttachmentView,
  locale: string,
  fallbackType: string,
): string {
  const kind =
    att.contentType === "application/pdf"
      ? "PDF"
      : isMarkdownAttachment(att)
        ? "Markdown"
        : att.contentType.startsWith("text/")
          ? "TXT"
          : fallbackType;
  return att.size > 0 ? `${kind} · ${formatBytes(att.size, locale)}` : kind;
}

function canExportAttachment(att: AttachmentView): boolean {
  return att.linkMode === "managed" && att.state === "ok" && /^[0-9a-f]{64}$/i.test(att.sha256);
}

/**
 * Overflow-menu entries of an attachment row. Mutating entries are hidden for a trashed paper;
 * every entry except download needs the desktop shell (the attachment ops are not exposed remotely).
 */
export function attachmentMenuItems(
  att: AttachmentView,
  paper: PaperGetOut,
  m: Messages,
  opts: { inMyGo: boolean; revealText: string },
): MenuItem[] {
  const items: MenuItem[] = [];
  const writable = opts.inMyGo && paper.deletedAt == null;
  if (opts.inMyGo) {
    items.push({
      id: "reveal",
      label: opts.revealText,
      onSelect: () => void revealAttachmentHost(att.id),
    });
  }
  const canExport = canExportAttachment(att);
  items.push({
    id: "export",
    label: opts.inMyGo ? m.detailExportFile() : m.detailDownloadFile(),
    unavailable: !canExport,
    title: canExport ? undefined : m.detailAttachmentExportDisabled(),
    onSelect: () => void handleExportAttachment(att, paper),
  });
  if (writable) {
    if (att.linkMode === "managed" && att.state === "ok") {
      items.push({
        id: "rename",
        label: m.detailAttachmentRename(),
        onSelect: () => void renameAttachmentByTemplate(att, paper.id),
      });
    }
    if (att.linkMode === "linked" && att.state === "ok") {
      items.push({
        id: "convert",
        label: m.detailAttachmentConvert(),
        onSelect: () => void convertAttachmentToManaged(att, paper.id),
      });
    }
    items.push({
      id: "check",
      label: m.detailAttachmentCheck(),
      onSelect: () => void checkAttachmentFile(att, paper.id),
    });
    items.push({
      id: "delete",
      label: m.detailAttachmentDelete(),
      danger: true,
      separatorBefore: true,
      onSelect: () =>
        requestDeleteAttachmentConfirm(att.linkMode, () => deleteAttachmentById(att, paper.id)),
    });
  }
  return items;
}

/** The one action shown next to the file name, chosen by the file state; the rest live in the menu. */
function primaryAttachmentAction(
  att: AttachmentView,
  paper: PaperGetOut,
  m: Messages,
  inMyGo: boolean,
): TemplateResult | typeof nothing {
  if (!inMyGo) return nothing;
  const writable = paper.deletedAt == null;
  if (att.state === "missing" && writable) {
    return button({
      label: m.detailRelinkAttachment(),
      size: "xs",
      variant: "secondary",
      onClick: () => void handleRelinkAttachment(att, paper),
    });
  }
  if (att.state === "changed" && att.linkMode === "linked" && writable) {
    return button({
      label: m.detailAttachmentUseNewFile(),
      size: "xs",
      variant: "secondary",
      onClick: () => void useNewAttachmentFile(att, paper.id),
    });
  }
  if (att.state === "ok" || att.state === "changed") {
    return button({
      label: m.detailAttachmentOpen(),
      iconName: "external-link",
      size: "xs",
      variant: "ghost",
      onClick: () => void openAttachmentWithDefaultApp(att),
    });
  }
  return nothing;
}

export function renderAttachmentRowActions(
  att: AttachmentView,
  paper: PaperGetOut,
  revealText: string,
  showDesktopPath: boolean,
): TemplateResult {
  const app = appStore.get();
  const { m, locale } = useMessages();
  const isPathDisplay = Boolean(showDesktopPath && att.path);
  const displayLabel = isPathDisplay
    ? formatPlatformPath(att.path!, app.platform, true)
    : formatControlledAttachmentSummary(att, locale, m.detailFiles());
  const menuOpen = openMenuAttachmentId === att.id;
  const menuId = `att-menu-${att.id}`;

  return html`<div class="insp-stack">
    <div class="insp-inline insp-path-line" data-allow-hash=${isPathDisplay ? "true" : nothing}>
      ${isPathDisplay
        ? truncate({ text: displayLabel, mode: "middle", maxChars: 34, mono: true, className: "insp-path" })
        : html`<span class="tnum ui-truncate ui-truncate-1" title=${displayLabel}>${displayLabel}</span>`}
      ${att.state !== "ok"
        ? badge({
            label: formatFileStateLabel(att.state, m),
            tone: att.state === "missing" ? "danger" : "warn",
          })
        : nothing}
    </div>
    ${att.state === "changed" ? html`<div class="insp-hint muted">${m.detailAttachmentChangedHint()}</div>` : nothing}
    <div class="insp-inline insp-path-actions">
      ${primaryAttachmentAction(att, paper, m, app.inMyGo)}
      ${app.inMyGo
        ? nothing
        : button({
            label: m.detailDownloadFile(),
            iconName: "download",
            size: "xs",
            variant: "ghost",
            disabled: !canExportAttachment(att),
            title: canExportAttachment(att) ? undefined : m.detailAttachmentExportDisabled(),
            onClick: () => void handleExportAttachment(att, paper),
          })}
      ${app.inMyGo
        ? html`<div class="popover-anchor">
        ${iconButton({
          iconName: "more-horizontal",
          size: "xs",
          ariaLabel: m.detailAttachmentMoreAria(),
          ariaExpanded: menuOpen,
          ariaHasPopup: "menu",
          onClick: (e: MouseEvent) => {
            e.stopPropagation();
            setAttachmentMenu(menuOpen ? null : att.id);
          },
        })}
        ${menuPopover({
          open: menuOpen,
          ariaLabel: m.detailAttachmentMoreAria(),
          menuId,
          onClose: () => {
            if (openMenuAttachmentId === att.id) setAttachmentMenu(null);
          },
          items: attachmentMenuItems(att, paper, m, { inMyGo: app.inMyGo, revealText }),
        })}
      </div>`
        : nothing}
    </div>
  </div>`;
}
