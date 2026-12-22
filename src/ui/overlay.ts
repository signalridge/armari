import { nothing } from "lit-html";
import { AsyncDirective, directive, PartType, type ElementPart } from "lit-html/async-directive.js";
import { isImeComposing } from "./keyboard";

const FOCUSABLE_SELECTOR =
  'a[href], button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

export interface FocusRestorer {
  /** Snapshot the currently focused element before opening an overlay. */
  capture(): void;
  /** Restore focus to the previously captured element (if still connected). */
  restore(): void;
  /** Inspect the captured element (mainly for diagnostics and tests). */
  current(): HTMLElement | null;
}

/**
 * Tracks the invoking trigger element across overlay open/close transitions so
 * closing a Drawer or Dialog returns keyboard focus to the exact caller.
 */
export function createFocusRestorer(): FocusRestorer {
  let saved: HTMLElement | null = null;

  return {
    capture(): void {
      if (typeof document === "undefined") return;
      const active = document.activeElement;
      const isHtmlEl =
        typeof HTMLElement !== "undefined"
          ? active instanceof HTMLElement
          : Boolean(active && typeof (active as HTMLElement).focus === "function");
      saved = isHtmlEl ? (active as HTMLElement) : null;
    },
    restore(): void {
      const target = saved;
      saved = null;
      if (!target) return;
      if (typeof document !== "undefined" && !document.contains(target)) return;
      target.focus();
    },
    current(): HTMLElement | null {
      return saved;
    },
  };
}

/**
 * Returns focusable descendants inside `container` that are currently visible
 * (excluding hidden/inert subtrees and non-rendered elements in real browsers).
 */
export function getFocusableElements(container: HTMLElement): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter((el) => {
    if (el.hasAttribute("disabled") || el.getAttribute("aria-disabled") === "true") {
      return false;
    }
    if (typeof el.closest === "function" && el.closest("[hidden], [inert]")) {
      return false;
    }
    if (el.style?.display === "none" || el.style?.visibility === "hidden") {
      return false;
    }
    if (el.offsetParent === undefined) {
      return true; // headless unit-test mock without layout engine
    }
    if (el.offsetParent !== null) {
      if (typeof getComputedStyle === "function") {
        const cs = getComputedStyle(el);
        if (cs.display === "none" || cs.visibility === "hidden") {
          return false;
        }
      }
      return true;
    }
    if (typeof getComputedStyle === "function") {
      const cs = getComputedStyle(el);
      return cs.position === "fixed" && cs.display !== "none" && cs.visibility !== "hidden";
    }
    return false;
  });
}

/**
 * Traps Tab / Shift+Tab focus cycling strictly within `panel`.
 */
export function trapFocusWithin(e: KeyboardEvent, panel: HTMLElement | null): void {
  if (e.key !== "Tab" || !panel) return;
  const nodes = getFocusableElements(panel);
  if (nodes.length === 0) {
    e.preventDefault();
    panel.focus();
    return;
  }
  const first = nodes[0]!;
  const last = nodes[nodes.length - 1]!;
  const active = (typeof document !== "undefined" ? document.activeElement : null) as HTMLElement | null;

  if (e.shiftKey) {
    if (!active || active === first || !panel.contains(active)) {
      e.preventDefault();
      last.focus();
    }
  } else if (!active || active === last || !panel.contains(active)) {
    e.preventDefault();
    first.focus();
  }
}

export function focusPanelInitialTarget(panel: HTMLElement): void {
  const preferred = panel.querySelector<HTMLElement>("[data-dialog-focus], [data-drawer-autofocus]");
  if (preferred) {
    preferred.focus();
    return;
  }
  const focusables = getFocusableElements(panel);
  if (focusables[0]) {
    focusables[0].focus();
    return;
  }
  if (typeof panel.focus === "function") {
    panel.focus();
  }
}

/**
 * Moves focus into the most recently mounted overlay matching `selector`,
 * preferring `[data-dialog-focus]` or the first focusable descendant.
 */
export function focusOverlayPanel(selector: string): void {
  if (typeof document === "undefined") return;
  queueMicrotask(() => {
    const panels = document.querySelectorAll<HTMLElement>(selector);
    const panel = panels[panels.length - 1];
    if (!panel) return;
    focusPanelInitialTarget(panel);
  });
}

interface ActiveModalEntry {
  id: symbol;
  getElement: () => HTMLElement | null;
  getOnClose: () => (() => void) | undefined;
  trapTab?: boolean;
}

const activeModalStack: ActiveModalEntry[] = [];
const registeredModalOverlays = new Map<string, () => boolean>();
let globalModalListenerAttached = false;

/**
 * Registers a named predicate reporting whether a modal dialog, confirmation prompt,
 * or drawer is currently active (covering both the frame before DOM mount and headless tests).
 */
export function registerModalOverlay(key: string, isOpen: () => boolean): () => void {
  registeredModalOverlays.set(key, isOpen);
  return () => {
    if (registeredModalOverlays.get(key) === isOpen) {
      registeredModalOverlays.delete(key);
    }
  };
}

function getTopmostConnectedModal(): ActiveModalEntry | null {
  for (let i = activeModalStack.length - 1; i >= 0; i -= 1) {
    const entry = activeModalStack[i]!;
    const el = entry.getElement();
    if (el && (el.isConnected === undefined || el.isConnected)) {
      return entry;
    }
  }
  return null;
}

function getTopmostTabTrapModal(): ActiveModalEntry | null {
  for (let i = activeModalStack.length - 1; i >= 0; i -= 1) {
    const entry = activeModalStack[i]!;
    if (entry.trapTab === false) continue;
    const el = entry.getElement();
    if (el && (el.isConnected === undefined || el.isConnected)) {
      return entry;
    }
  }
  return null;
}

function handleGlobalModalKeyDown(e: KeyboardEvent): void {
  if (isImeComposing(e)) return;
  const top = getTopmostConnectedModal();
  if (!top) return;

  if (e.key === "Escape") {
    const onClose = top.getOnClose();
    if (onClose) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation?.();
      onClose();
    }
    return;
  }

  if (e.key === "Tab") {
    const trapEntry = getTopmostTabTrapModal();
    if (trapEntry) {
      trapFocusWithin(e, trapEntry.getElement());
    }
  }
}

function syncGlobalModalListener(): void {
  if (typeof window === "undefined") return;
  const want = activeModalStack.length > 0;
  if (want && !globalModalListenerAttached) {
    window.addEventListener("keydown", handleGlobalModalKeyDown, true);
    globalModalListenerAttached = true;
  } else if (!want && globalModalListenerAttached) {
    window.removeEventListener("keydown", handleGlobalModalKeyDown, true);
    globalModalListenerAttached = false;
  }
}

/** Returns true when at least one mounted `dialog()`/`drawer()` or registered modal overlay is active. */
export function hasActiveModalOverlay(): boolean {
  if (getTopmostConnectedModal() !== null) return true;
  for (const isOpen of registeredModalOverlays.values()) {
    if (isOpen()) return true;
  }
  return false;
}

/**
 * Pushes a transient popover or menu onto the shared LIFO overlay stack so Escape
 * closes the topmost popover before any underlying modal dialog or drawer.
 */
export function pushPopoverOverlay(
  getElement: () => HTMLElement | null,
  getOnClose: () => (() => void) | undefined,
): () => void {
  const id = Symbol("ui-popover-overlay");
  activeModalStack.push({ id, getElement, getOnClose, trapTab: false });
  syncGlobalModalListener();
  return () => {
    const idx = activeModalStack.findIndex((entry) => entry.id === id);
    if (idx !== -1) {
      activeModalStack.splice(idx, 1);
      syncGlobalModalListener();
    }
  };
}

/** Closes the topmost mounted `dialog()`, `drawer()`, or popover overlay in LIFO order, returning true if handled. */
export function closeTopmostModalOverlay(): boolean {
  const top = getTopmostConnectedModal();
  const onClose = top?.getOnClose();
  if (!onClose) return false;
  onClose();
  return true;
}

export interface ModalLifecycleConfig {
  onClose?: () => void;
  restorer?: FocusRestorer;
}

class ModalOverlayLifecycleDirective extends AsyncDirective {
  private readonly id = Symbol("ui-modal-overlay");
  private el: HTMLElement | null = null;
  private lastEl: HTMLElement | null = null;
  private onCloseRef?: () => void;
  private restorerRef?: FocusRestorer;
  private localSavedFocus: HTMLElement | null = null;

  render(_cfg: ModalLifecycleConfig): typeof nothing {
    return nothing;
  }

  override update(part: ElementPart, [cfg]: [ModalLifecycleConfig]): typeof nothing {
    if (part.type !== PartType.ELEMENT) return nothing;
    this.onCloseRef = cfg.onClose;
    this.restorerRef = cfg.restorer;
    const nextEl = part.element as HTMLElement;
    if (this.el !== nextEl) {
      this.detach(false);
      this.el = nextEl;
      this.lastEl = nextEl;
      this.attach(nextEl);
    }
    return nothing;
  }

  private attach(el: HTMLElement): void {
    if (typeof document !== "undefined") {
      if (this.restorerRef && !this.restorerRef.current()) {
        this.restorerRef.capture();
      }
      const active = document.activeElement;
      this.localSavedFocus =
        active && typeof (active as HTMLElement).focus === "function" && !el.contains(active)
          ? (active as HTMLElement)
          : null;
    }

    activeModalStack.push({
      id: this.id,
      getElement: () => this.el,
      getOnClose: () => this.onCloseRef,
    });
    syncGlobalModalListener();

    queueMicrotask(() => {
      if (!this.isConnected || this.el !== el) return;
      if (el.isConnected === false) return;
      if (typeof document !== "undefined" && document.activeElement && el.contains(document.activeElement)) {
        return;
      }
      focusPanelInitialTarget(el);
    });
  }

  private detach(restore: boolean): void {
    const idx = activeModalStack.findIndex((entry) => entry.id === this.id);
    if (idx !== -1) {
      activeModalStack.splice(idx, 1);
    }
    syncGlobalModalListener();
    this.el = null;

    if (restore) {
      const restorer = this.restorerRef;
      const saved = this.localSavedFocus;
      this.localSavedFocus = null;
      if (restorer?.current()) {
        queueMicrotask(() => restorer.restore());
      } else if (saved && typeof saved.focus === "function") {
        queueMicrotask(() => {
          if (typeof document === "undefined" || !document.contains || document.contains(saved)) {
            saved.focus();
          }
        });
      }
    } else {
      this.localSavedFocus = null;
    }
  }

  override disconnected(): void {
    this.detach(true);
  }

  override reconnected(): void {
    if (this.lastEl) {
      this.el = this.lastEl;
      this.attach(this.lastEl);
    }
  }
}

export const modalOverlayLifecycle = directive(ModalOverlayLifecycleDirective);
