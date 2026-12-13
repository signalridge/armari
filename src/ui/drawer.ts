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

export type DrawerSide = "end" | "start";
export type DrawerSize = "sm" | "md" | "lg";

export interface DrawerProps {
  open: boolean;
  /** Visible drawer heading (also sets `aria-labelledby`). */
  title: string | TemplateResult;
  subtitle?: string | TemplateResult;
  /** Accessible name fallback when `title` is a complex TemplateResult. */
  ariaLabel?: string;
  /** Localized accessible label for the required header close button. */
  closeLabel: string;
  /** Logical edge where the drawer docks (RTL-safe: "end" = right in LTR, left in RTL). */
  side?: DrawerSide;
  size?: DrawerSize;
  /** Optional header action controls rendered beside the close button. */
  headerActions?: TemplateResult | typeof nothing;
  content: TemplateResult;
  footer?: TemplateResult | typeof nothing;
  /** Optional focus restorer; a default drawer focus restorer is used if omitted. */
  focusRestorer?: FocusRestorer;
  /** Optional stable ID prefix for ARIA heading linkage. */
  id?: string;
  className?: string;
  onClose: () => void;
}

const defaultDrawerFocus = createFocusRestorer();

/**
 * Captures the invoking element and moves keyboard focus into the open drawer.
 */
export function openDrawerFocus(restorer: FocusRestorer = defaultDrawerFocus): void {
  restorer.capture();
  focusOverlayPanel(".ui-drawer-panel");
}

/**
 * Restores keyboard focus to the element that triggered the drawer.
 */
export function restoreDrawerFocus(restorer: FocusRestorer = defaultDrawerFocus): void {
  restorer.restore();
}

/**
 * Closes a drawer via caller-supplied state updater and restores keyboard focus.
 */
export function closeDrawerWithRestore(
  onClose: () => void,
  restorer: FocusRestorer = defaultDrawerFocus,
): void {
  onClose();
  restoreDrawerFocus(restorer);
}

/**
 * Slide-over modal drawer primitive with guaranteed visible close (`×`) button,
 * Escape key handling, scrim click dismissal, Tab focus trapping, focus restore,
 * and RTL-safe logical docking (`start` / `end`).
 */
export function drawer(props: DrawerProps): TemplateResult | typeof nothing {
  if (!props.open) return nothing;
  const side = props.side ?? "end";
  const size = props.size ?? "md";
  const titleId = props.id ? `${props.id}-title` : undefined;
  const restorer = props.focusRestorer ?? defaultDrawerFocus;

  const handleClose = () => {
    closeDrawerWithRestore(props.onClose, restorer);
  };

  return html`<div
    class="ui-drawer-scrim ui-drawer-side-${side}"
    @click=${(e: MouseEvent) => {
      if ((e.button === undefined || e.button === 0) && e.target === e.currentTarget) {
        handleClose();
      }
    }}
  >
    <aside
      id=${props.id ?? nothing}
      class="ui-drawer-panel ui-drawer-${size} ${props.className ?? ""}"
      role="dialog"
      aria-modal="true"
      aria-label=${titleId ? nothing : (props.ariaLabel ?? (typeof props.title === "string" ? props.title : nothing))}
      aria-labelledby=${titleId ?? nothing}
      tabindex="-1"
      ${modalOverlayLifecycle({ onClose: handleClose, restorer })}
      @keydown=${(e: KeyboardEvent) => {
        if (isImeComposing(e)) return;
        if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          handleClose();
          return;
        }
        trapFocusWithin(e, e.currentTarget as HTMLElement | null);
      }}
    >
      <header class="ui-drawer-header">
        <div class="ui-drawer-heading">
          <h2 id=${titleId ?? nothing} class="ui-drawer-title">${props.title}</h2>
          ${props.subtitle ? html`<div class="ui-drawer-subtitle">${props.subtitle}</div>` : nothing}
        </div>
        <div class="ui-drawer-header-actions">
          ${props.headerActions ?? nothing}
          <span data-dialog-close="true">${iconButton({
            iconName: "x",
            ariaLabel: props.closeLabel,
            title: props.closeLabel,
            size: "sm",
            className: "ui-drawer-close",
            onClick: () => handleClose(),
          })}</span>
        </div>
      </header>
      <div class="ui-drawer-body">${props.content}</div>
      ${props.footer && props.footer !== nothing ? html`<footer class="ui-drawer-footer">${props.footer}</footer>` : nothing}
    </aside>
  </div>`;
}
