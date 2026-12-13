import { html, nothing, type TemplateResult } from "lit-html";
import { iconButton } from "./controls";
import { isImeComposing } from "./keyboard";
import {
  createFocusRestorer,
  focusOverlayPanel,
  modalOverlayLifecycle,
  trapFocusWithin,
  type FocusRestorer,
} from "./overlay";

export type DialogSize = "sm" | "md" | "lg";

export interface DialogProps {
  open: boolean;
  title: string | TemplateResult;
  description?: string | TemplateResult;
  ariaLabel?: string;
  /** Localized accessible label for the header close button (shown when `onClose` is set). */
  closeLabel: string;
  size?: DialogSize;
  /** Align near top of viewport (e.g. command palette / quick picker). */
  alignTop?: boolean;
  /** Prevent backdrop click dismissal for critical confirmations. */
  dismissOnScrim?: boolean;
  content: TemplateResult;
  footer?: TemplateResult | typeof nothing;
  focusRestorer?: FocusRestorer;
  id?: string;
  className?: string;
  onClose?: () => void;
}

const defaultDialogFocus = createFocusRestorer();

/**
 * Captures the invoking element and moves keyboard focus into the open dialog.
 */
export function openDialogFocus(restorer: FocusRestorer = defaultDialogFocus): void {
  restorer.capture();
  focusOverlayPanel(".ui-dialog-panel, .dialog-panel");
}

/**
 * Restores keyboard focus to the element that triggered the dialog.
 */
export function restoreDialogFocus(restorer: FocusRestorer = defaultDialogFocus): void {
  restorer.restore();
}

/**
 * Closes a dialog via caller-supplied state updater and restores keyboard focus.
 */
export function closeDialogWithRestore(
  onClose: () => void,
  restorer: FocusRestorer = defaultDialogFocus,
): void {
  onClose();
  restoreDialogFocus(restorer);
}

/**
 * Structured modal dialog primitive with header, optional description, scrollable
 * body, footer action bar, Escape handling, Tab focus trap, and focus restore.
 */
export function dialog(props: DialogProps): TemplateResult | typeof nothing {
  if (!props.open) return nothing;
  const size = props.size ?? "md";
  const titleId = props.id ? `${props.id}-title` : undefined;
  const descId = props.id && props.description ? `${props.id}-desc` : undefined;
  const restorer = props.focusRestorer ?? defaultDialogFocus;
  const dismissOnScrim = props.dismissOnScrim !== false;

  const handleClose = () => {
    if (!props.onClose) return;
    closeDialogWithRestore(props.onClose, restorer);
  };

  return html`<div
    class="ui-dialog-scrim ${props.alignTop ? "is-top" : ""}"
    @click=${(e: MouseEvent) => {
      if (dismissOnScrim && (e.button === undefined || e.button === 0) && e.target === e.currentTarget) {
        handleClose();
      }
    }}
  >
    <section
      id=${props.id ?? nothing}
      class="ui-dialog-panel ui-dialog-${size} ${props.className ?? ""}"
      role="dialog"
      aria-modal="true"
      aria-label=${titleId ? nothing : (props.ariaLabel ?? (typeof props.title === "string" ? props.title : nothing))}
      aria-labelledby=${titleId ?? nothing}
      aria-describedby=${descId ?? nothing}
      tabindex="-1"
      ${modalOverlayLifecycle({ onClose: props.onClose ? handleClose : undefined, restorer })}
      @keydown=${(e: KeyboardEvent) => {
        if (isImeComposing(e)) return;
        if (e.key === "Escape" && props.onClose) {
          e.preventDefault();
          e.stopPropagation();
          handleClose();
          return;
        }
        trapFocusWithin(e, e.currentTarget as HTMLElement | null);
      }}
    >
      <header class="ui-dialog-header">
        <div class="ui-dialog-header-row">
          <h2 id=${titleId ?? nothing} class="ui-dialog-title">${props.title}</h2>
          ${props.onClose && props.closeLabel
            ? html`<span data-dialog-close="true">${iconButton({
                iconName: "x",
                ariaLabel: props.closeLabel,
                title: props.closeLabel,
                size: "sm",
                className: "ui-dialog-close",
                onClick: () => handleClose(),
              })}</span>`
            : nothing}
        </div>
        ${props.description
          ? html`<p id=${descId ?? nothing} class="ui-dialog-desc">${props.description}</p>`
          : nothing}
      </header>
      <div class="ui-dialog-body">${props.content}</div>
      ${props.footer && props.footer !== nothing ? html`<footer class="ui-dialog-footer">${props.footer}</footer>` : nothing}
    </section>
  </div>`;
}
