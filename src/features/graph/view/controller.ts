import type { Edge, Node } from "../../../api/ops.gen";
import { neighbourhood, buildIndex, cycleFocus, hitTest, neighbourInDirection, defaultFocusId, type ArrowKey, type FocusSet, type SceneIndex } from "./hit";
import {
  cachedLayout,
  layoutDiagnostics,
  computeLayout,
  computeLayoutAsync,
  aspectBucket,
  defaultWorkerFactory,
  layoutSignature,
  type LayoutInput,
  type LayoutMode,
  type LayoutResult,
  type WorkerFactory,
} from "./layout";
import {
  MAX_ZOOM,
  MIN_ZOOM,
  drawScene,
  fitView,
  screenToWorld,
  worldToScreen,
  type DrawParams,
  type Insets,
  type LabelRect,
  type ViewTransform,
} from "./renderer";
import { buildScene, layoutInputFor, type Scene, type SceneNode } from "./scene";
import { readGraphTheme, type GraphTheme } from "./theme";

export const FOCUS_FADE_MS = 150;
/** Fade strength (0..1) applied for a persistent selection without hover; hover uses 1. */
export const SELECTION_MIX = 0.4;
const HOVER_SLACK_PX = 4;
const DRAG_THRESHOLD_PX = 4;
const TOOLTIP_HIDE_DELAY_MS = 220;

export interface MapProps {
  nodes: readonly Node[];
  edges: readonly Edge[];
  seedIds: readonly string[];
  mode: LayoutMode;
  selectedId: string | null;
  pathNodeIds: ReadonlySet<string>;
  pathEdgeKeys: ReadonlySet<string>;
  /** Localised caption of the timeline's unknown-year gutter. */
  unknownYearLabel: string;
  /** Localised caption of the timeline column for years older than the first tick. */
  beforeYearLabel: string;
  /** Localised caption above the map shelf of unconnected papers. */
  shelfLabel: string;
}

export interface MapCallbacks {
  /** Single click / Enter on a node. */
  onSelect(id: string): void;
  /** Double click on a node (re-centre the graph on it). */
  onActivate(id: string): void;
  /** Escape: clear focus and selection. */
  onClear(): void;
  /** Hover or keyboard focus changed (null = none); used to mirror state in the side list. */
  onFocusChange(id: string | null): void;
  /** Fill the tooltip element for a node (the view owns the markup and i18n). */
  renderTooltip(el: HTMLElement, node: SceneNode | null): void;
  /** Screen-reader sentence announced when keyboard focus moves to a node. */
  describe(node: SceneNode): string;
  /** `o` on a focused node: open the paper (or its external page). */
  onOpen?(node: SceneNode): void;
  /** `e` on a focused node: open the online expansion seeded from it. */
  onExpandFrom?(node: SceneNode): void;
}

/** Moves `current` toward `target` by dt/duration (linear); reduced motion jumps straight there. */
export function stepToward(current: number, target: number, dtMs: number, durationMs: number, reduced: boolean): number {
  if (reduced || durationMs <= 0) return target;
  const delta = dtMs / durationMs;
  if (target > current) return Math.min(target, current + delta);
  return Math.max(target, current - delta);
}

/** Zooms `view` by `factor` keeping the screen point (sx, sy) fixed; clamps to the zoom range. */
export function zoomAbout(view: ViewTransform, factor: number, sx: number, sy: number): ViewTransform {
  const k = Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, view.k * factor));
  const [wx, wy] = screenToWorld(view, sx, sy);
  return { k, x: sx - wx * k, y: sy - wy * k };
}

/**
 * Owns the <canvas>: layout, view transform, pointer/keyboard interaction, hover fade animation and
 * the tooltip. The surrounding lit-html view only calls `attach` (once per element) and `update`.
 */
export class GraphMapController {
  private host: HTMLElement | null = null;
  private canvas: HTMLCanvasElement | null = null;
  private tip: HTMLElement | null = null;
  private ctx: CanvasRenderingContext2D | null = null;
  private resizeObserver: ResizeObserver | null = null;
  private themeObserver: MutationObserver | null = null;
  private props: MapProps | null = null;
  private callbacks: MapCallbacks | null = null;

  private scene: Scene | null = null;
  private index: SceneIndex | null = null;
  private sig = "";
  private token = 0;
  private abort: AbortController | null = null;
  /** `engine:nodeCount` of the layout behind the current scene (mirrored to the canvas for e2e tests). */
  private layoutTag = "";
  /** A layout is being computed (e.g. in a Worker) for the current props. */
  private pending = false;
  private live: HTMLElement | null = null;
  private mediaCleanup: Array<() => void> = [];
  /** Injectable for tests; production uses a module Worker around `layoutWorker.ts`. */
  workerFactory: WorkerFactory = defaultWorkerFactory;
  private theme: GraphTheme | null = null;

  private view: ViewTransform = { k: 1, x: 0, y: 0 };
  private width = 0;
  private height = 0;
  private dpr = 1;

  private hoverId: string | null = null;
  private keyboardId: string | null = null;
  private externalHoverId: string | null = null;
  private focusMix = 0;
  private activeSet: FocusSet | null = null;
  private lastFrame = 0;
  private raf = 0;

  private pointers = new Map<number, { x: number; y: number }>();
  private dragStart: { x: number; y: number; vx: number; vy: number } | null = null;
  private pinchStart: { dist: number; view: ViewTransform; cx: number; cy: number } | null = null;
  private moved = false;
  private tipHideTimer: ReturnType<typeof setTimeout> | undefined;
  private overTip = false;
  private reducedMotion = false;
  private lastSelectedId: string | null = null;
  private ariaLabel = "";
  /** A fresh scene is waiting for the first real viewport size before it can be fitted. */
  private fitPending = true;
  /** True after the user manually pans or zooms; resize auto-refits until then. */
  private userAdjustedView = false;

  /** Registers the view's callbacks; safe to call on every render. */
  setCallbacks(cb: MapCallbacks): void {
    this.callbacks = cb;
  }

  /** Binds the controller to the (lit-managed, initially empty) host element. */
  attach(host: Element | undefined): void {
    if (!host || host === this.host) return;
    // Only tear down a previous element: a layout started by `update` before the first attach must survive.
    if (this.host) this.detach();
    const el = host as HTMLElement;
    this.host = el;
    const canvas = document.createElement("canvas");
    canvas.className = "graph-canvas";
    canvas.tabIndex = 0;
    canvas.setAttribute("role", "application");
    canvas.setAttribute("data-graph-canvas", "true");
    if (this.ariaLabel) canvas.setAttribute("aria-label", this.ariaLabel);
    const ctx = canvas.getContext("2d");
    this.canvas = canvas;
    this.ctx = ctx;
    const tip = document.createElement("div");
    tip.className = "graph-tip";
    tip.hidden = true;
    tip.addEventListener("pointerenter", () => {
      this.overTip = true;
      clearTimeout(this.tipHideTimer);
    });
    tip.addEventListener("pointerleave", () => {
      this.overTip = false;
      this.scheduleTipHide();
    });
    tip.addEventListener("focusin", () => {
      this.overTip = true;
      clearTimeout(this.tipHideTimer);
    });
    tip.addEventListener("focusout", () => {
      this.overTip = false;
      this.scheduleTipHide();
    });
    this.tip = tip;
    const live = document.createElement("div");
    live.className = "graph-sr-only";
    live.setAttribute("role", "status");
    live.setAttribute("aria-live", "polite");
    live.setAttribute("aria-atomic", "true");
    this.live = live;
    if (this.layoutTag) canvas.setAttribute("data-layout-engine", this.layoutTag);
    el.append(canvas, tip, live);

    canvas.addEventListener("pointerdown", this.onPointerDown);
    canvas.addEventListener("pointermove", this.onPointerMove);
    canvas.addEventListener("pointerup", this.onPointerUp);
    canvas.addEventListener("pointercancel", this.onPointerCancel);
    canvas.addEventListener("pointerleave", this.onPointerLeave);
    canvas.addEventListener("dblclick", this.onDoubleClick);
    canvas.addEventListener("wheel", this.onWheel, { passive: false });
    canvas.addEventListener("keydown", this.onKeyDown);
    canvas.addEventListener("blur", this.onBlur);

    if (typeof ResizeObserver !== "undefined") {
      this.resizeObserver = new ResizeObserver(() => this.resize());
      this.resizeObserver.observe(el);
    }
    if (typeof MutationObserver !== "undefined") {
      this.themeObserver = new MutationObserver(() => {
        this.theme = null;
        this.invalidate();
      });
      this.themeObserver.observe(document.documentElement, {
        attributes: true,
        attributeFilter: ["data-appearance", "lang", "class"],
      });
    }
    this.reducedMotion = typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;
    this.watchMedia();
    this.resize();
    // `update` normally ran first (the view renders before lit attaches the ref), so a layout is
    // usually pending or done already; only start one when there is none.
    if (this.props && !this.scene && !this.pending) {
      const input = layoutInputFor(this.props.nodes, this.props.edges, this.props.seedIds, this.props.mode, this.aspect());
      this.relayout(this.props, input, layoutSignature(input), true);
    }
    this.fitIfReady();
    this.invalidate();
  }

  /** Releases DOM listeners/observers (the element itself is owned by lit and removed with the view). */
  detach(): void {
    cancelAnimationFrame(this.raf);
    this.raf = 0;
    clearTimeout(this.tipHideTimer);
    this.resizeObserver?.disconnect();
    this.themeObserver?.disconnect();
    this.resizeObserver = null;
    this.themeObserver = null;
    this.abort?.abort();
    this.abort = null;
    this.pending = false;
    // A re-attached controller starts clean (the layout cache makes the rebuild instant). The theme is
    // dropped too: the observer is off while detached, so an appearance change made on another page
    // (Settings) would otherwise leave the canvas painted with the old colours.
    this.theme = null;
    this.scene = null;
    this.layoutTag = "";
    this.index = null;
    this.sig = "";
    this.fitPending = true;
    for (const stop of this.mediaCleanup) stop();
    this.mediaCleanup = [];
    this.canvas?.remove();
    this.tip?.remove();
    this.live?.remove();
    this.canvas = null;
    this.tip = null;
    this.live = null;
    this.ctx = null;
    this.host = null;
    this.token++;
  }

  /**
   * Supplies new data/selection from the view. Cheap on repeated renders: layout input is only rebuilt
   * when the graph arrays change, and zoom/pan/focus survive anything but a different layout problem.
   */
  update(props: MapProps): void {
    const prev = this.props;
    this.props = props;
    const dataChanged =
      !prev ||
      prev.nodes !== props.nodes ||
      prev.edges !== props.edges ||
      prev.seedIds !== props.seedIds ||
      prev.mode !== props.mode;
    if (dataChanged || !this.scene) {
      const input = layoutInputFor(props.nodes, props.edges, props.seedIds, props.mode, this.aspect());
      const sig = layoutSignature(input);
      // Same layout problem (e.g. only metadata changed): rebuild the scene in place, keep the view.
      this.relayout(props, input, sig, sig !== this.sig || !this.scene);
    } else {
      this.invalidate();
    }
    if (props.selectedId !== this.lastSelectedId) {
      this.lastSelectedId = props.selectedId;
      this.setActiveSetFor(this.currentFocusId());
    }
  }

  /** Sets the canvas accessible name / keyboard help text (localised by the view). */
  setAriaLabel(label: string): void {
    this.canvas?.setAttribute("aria-label", label);
    this.ariaLabel = label;
  }

  /** Scene snapshot (for tests and the side list). */
  getScene(): Scene | null {
    return this.scene;
  }

  getView(): ViewTransform {
    return this.view;
  }

  /** Hover coming from outside the canvas (side list); null clears it. */
  setExternalHover(id: string | null): void {
    if (id === this.externalHoverId) return;
    this.externalHoverId = id;
    this.setActiveSetFor(this.currentFocusId());
    this.invalidate();
  }

  zoomBy(factor: number): void {
    this.userAdjustedView = true;
    this.view = zoomAbout(this.view, factor, this.width / 2, this.height / 2);
    this.invalidate();
  }

  fit(): void {
    if (!this.scene) return;
    this.userAdjustedView = false;
    this.view = fitView(this.scene, this.width, this.height, this.insets());
    this.invalidate();
  }

  /** Screen position (CSS px, host-relative) of a node, for anchoring overlays. */
  screenPosition(id: string): { x: number; y: number; r: number } | null {
    const n = this.scene?.byId.get(id);
    if (!n) return null;
    const [x, y] = worldToScreen(this.view, n.x, n.y);
    return { x, y, r: n.r * this.view.k };
  }

  private currentFocusId(): string | null {
    return this.hoverId ?? this.externalHoverId ?? this.keyboardId ?? this.props?.selectedId ?? null;
  }

  private setActiveSetFor(id: string | null): void {
    // With no focus id the previous set is kept so the fade-out has something to fade.
    if (id) this.activeSet = this.scene?.byId.has(id) ? neighbourhood(this.scene, id) : null;
    this.invalidate();
  }

  private relayout(props: MapProps, input: LayoutInput, sig: string, refit: boolean): void {
    this.sig = sig;
    const token = ++this.token;
    this.abort?.abort();
    const abort = new AbortController();
    this.abort = abort;
    const apply = (res: LayoutResult, engine: string): void => {
      if (token !== this.token) return;
      this.pending = false;
      // How this layout was produced ("cache" on a hit), for e2e tests; always matches the graph on screen.
      this.layoutTag = `${engine}:${res.ids.length}`;
      this.canvas?.setAttribute("data-layout-engine", this.layoutTag);
      this.scene = buildScene(props.nodes, props.edges, props.seedIds, res, input.aspect);
      this.index = buildIndex(this.scene);
      if (refit) {
        this.hoverId = null;
        this.keyboardId = null;
        this.hideTip();
        this.activeSet = null;
        this.userAdjustedView = false;
        this.fitPending = true;
      } else {
        if (this.hoverId && !this.scene.byId.has(this.hoverId)) this.hoverId = null;
        if (this.keyboardId && !this.scene.byId.has(this.keyboardId)) this.keyboardId = null;
      }
      this.setActiveSetFor(this.currentFocusId());
      this.fitIfReady();
      this.invalidate();
    };
    const hit = cachedLayout(sig);
    if (hit) {
      apply(hit, "cache");
      return;
    }
    this.pending = true;
    computeLayoutAsync(input, this.workerFactory, { signal: abort.signal }).then(
      (res) => apply(res, layoutDiagnostics.engine),
      (err: unknown) => {
        if ((err as { name?: string } | null)?.name === "AbortError") return;
        // Never leave the canvas empty or surface an unhandled rejection: fall back to the main thread.
        try {
          apply(computeLayout(input), "main-recovered");
        } catch {
          if (token === this.token) this.pending = false;
        }
      },
    );
  }

  /** Repaint when the display density or the OS colour scheme changes (neither mutates the DOM). */
  private watchMedia(): void {
    if (typeof matchMedia !== "function") return;
    const listen = (query: string, onChange: () => void): void => {
      const mq = matchMedia(query);
      mq.addEventListener?.("change", onChange);
      this.mediaCleanup.push(() => mq.removeEventListener?.("change", onChange));
    };
    const watchDpr = (): void => {
      const dpr = typeof devicePixelRatio === "number" ? devicePixelRatio : 1;
      const mq = matchMedia(`(resolution: ${dpr}dppx)`);
      const onChange = (): void => {
        mq.removeEventListener?.("change", onChange);
        this.resize();
        watchDpr();
      };
      mq.addEventListener?.("change", onChange);
      this.mediaCleanup.push(() => mq.removeEventListener?.("change", onChange));
    };
    watchDpr();
    listen("(prefers-color-scheme: dark)", () => {
      this.theme = null;
      this.invalidate();
    });
  }

  /** Canvas-relative rectangles of the legend, controls, and top pill, which labels must not cover. */
  private obstacles(): LabelRect[] {
    const stage = this.host?.parentElement;
    if (!stage || !this.host) return [];
    const host = this.host.getBoundingClientRect();
    const out: LabelRect[] = [];
    for (const sel of [".graph-legend", ".graph-controls", ".graph-context-pill"]) {
      const r = stage.querySelector(sel)?.getBoundingClientRect();
      if (r && r.width > 0 && r.height > 0) {
        out.push({ x0: r.left - host.left - 4, y0: r.top - host.top - 4, x1: r.right - host.left + 4, y1: r.bottom - host.top + 4 });
      }
    }
    return out;
  }

  /** Overlay bands (legend, zoom controls at the bottom; top pill / no-edges card at the top) the fitted graph must stay clear of. */
  private insets(): Partial<Insets> {
    const stage = this.host?.parentElement;
    if (!stage || !this.host) return {};
    const hostRect = this.host.getBoundingClientRect();
    let top = Infinity;
    for (const sel of [".graph-legend", ".graph-controls"]) {
      const el = stage.querySelector(sel);
      const r = el?.getBoundingClientRect();
      if (r && r.width > 0 && r.height > 0) top = Math.min(top, r.top);
    }
    const out: Partial<Insets> = Number.isFinite(top) ? { bottom: Math.max(0, Math.round(hostRect.bottom - top + 6)) } : {};
    let topBottom = 0;
    for (const sel of [".graph-isolated-hint", ".graph-context-pill"]) {
      const r = stage.querySelector(sel)?.getBoundingClientRect();
      if (r && r.width > 0 && r.height > 0) topBottom = Math.max(topBottom, r.bottom - hostRect.top + 6);
    }
    if (topBottom > 0) out.top = Math.round(topBottom);
    return out;
  }

  /** The timeline frame follows the viewport aspect: a different bucket is a different layout problem. */
  private relayoutForAspect(): void {
    const props = this.props;
    if (!props) return;
    const input = layoutInputFor(props.nodes, props.edges, props.seedIds, props.mode, this.aspect());
    const sig = layoutSignature(input);
    if (sig !== this.sig) this.relayout(props, input, sig, true);
  }

  /** Bucketed viewport aspect the timeline frame is sized for. */
  private aspect(): number {
    return aspectBucket(this.width, this.height);
  }

  private resize(): void {
    if (!this.host || !this.canvas) return;
    const rect = this.host.getBoundingClientRect();
    const w = Math.max(1, Math.round(rect.width));
    const h = Math.max(1, Math.round(rect.height));
    const dpr = Math.max(1, typeof devicePixelRatio === "number" ? devicePixelRatio : 1);
    const bw = Math.round(w * dpr);
    const bh = Math.round(h * dpr);
    // Compare against the canvas itself: a re-created element starts at 300x150 even when the
    // remembered CSS size is unchanged.
    if (w === this.width && h === this.height && dpr === this.dpr && this.canvas.width === bw && this.canvas.height === bh) return;
    this.width = w;
    this.height = h;
    this.dpr = dpr;
    this.canvas.width = bw;
    this.canvas.height = bh;
    this.canvas.style.width = `${w}px`;
    this.canvas.style.height = `${h}px`;
    if (this.props?.mode === "timeline") this.relayoutForAspect();
    if (!this.userAdjustedView && this.scene) this.fitPending = true;
    this.fitIfReady();
    this.invalidate();
  }

  /** Fits the scene once both a scene and a real (laid-out) viewport size exist. */
  private fitIfReady(): void {
    if (!this.fitPending || !this.scene || !this.host) return;
    const rect = this.host.getBoundingClientRect();
    if (rect.width < 2 || rect.height < 2) return;
    this.view = fitView(this.scene, this.width, this.height, this.insets());
    this.fitPending = false;
  }

  private invalidate(): void {
    if (this.raf || !this.canvas) return;
    this.raf = requestAnimationFrame((t) => this.frame(t));
  }

  private frame(now: number): void {
    this.raf = 0;
    const dt = this.lastFrame ? Math.min(64, now - this.lastFrame) : 16;
    this.lastFrame = now;
    const target = this.targetMix();
    const prev = this.focusMix;
    this.focusMix = stepToward(this.focusMix, target, dt, FOCUS_FADE_MS, this.reducedMotion);
    this.paint();
    if (this.focusMix !== target || prev !== this.focusMix) {
      this.invalidate();
    } else {
      this.lastFrame = 0;
    }
  }

  /** Hover/keyboard focus fades the rest hard; a persistent selection alone only softly. */
  private targetMix(): number {
    if (this.hoverId || this.externalHoverId || this.keyboardId) return 1;
    return this.props?.selectedId ? SELECTION_MIX : 0;
  }

  private paint(): void {
    if (!this.ctx || !this.canvas || !this.scene || !this.props) return;
    if (!this.theme) this.theme = readGraphTheme(this.canvas);
    const params: DrawParams = {
      scene: this.scene,
      view: this.view,
      width: this.width,
      height: this.height,
      dpr: this.dpr,
      theme: this.theme,
      focus: this.currentFocusId() || this.focusMix > 0 ? this.activeSet : null,
      focusMix: this.focusMix,
      hoverId: this.hoverId ?? this.externalHoverId,
      keyboardId: this.keyboardId,
      selectedId: this.props.selectedId,
      pathNodeIds: this.props.pathNodeIds,
      pathEdgeKeys: this.props.pathEdgeKeys,
      unknownYearLabel: this.props.unknownYearLabel,
      beforeYearLabel: this.props.beforeYearLabel,
      shelfLabel: this.props.shelfLabel,
      obstacles: this.obstacles(),
    };
    drawScene(this.ctx, params);
  }

  // ── Pointer interaction ──────────────────────────────────────────────

  private local(e: { clientX: number; clientY: number }): { x: number; y: number } {
    const r = this.canvas!.getBoundingClientRect();
    return { x: e.clientX - r.left, y: e.clientY - r.top };
  }

  private nodeAt(x: number, y: number): SceneNode | null {
    if (!this.index) return null;
    const [wx, wy] = screenToWorld(this.view, x, y);
    return hitTest(this.index, wx, wy, HOVER_SLACK_PX / this.view.k);
  }

  private onPointerDown = (e: PointerEvent): void => {
    const p = this.local(e);
    this.canvas!.setPointerCapture?.(e.pointerId);
    this.pointers.set(e.pointerId, p);
    this.moved = false;
    if (this.pointers.size === 1) {
      this.dragStart = { x: p.x, y: p.y, vx: this.view.x, vy: this.view.y };
    } else if (this.pointers.size === 2) {
      const [a, b] = [...this.pointers.values()] as [{ x: number; y: number }, { x: number; y: number }];
      this.pinchStart = {
        dist: Math.hypot(a.x - b.x, a.y - b.y) || 1,
        view: { ...this.view },
        cx: (a.x + b.x) / 2,
        cy: (a.y + b.y) / 2,
      };
      this.dragStart = null;
      this.moved = true;
    }
  };

  private onPointerMove = (e: PointerEvent): void => {
    const p = this.local(e);
    if (this.pointers.has(e.pointerId)) this.pointers.set(e.pointerId, p);
    if (this.pinchStart && this.pointers.size >= 2) {
      const [a, b] = [...this.pointers.values()] as [{ x: number; y: number }, { x: number; y: number }];
      const dist = Math.hypot(a.x - b.x, a.y - b.y) || 1;
      this.userAdjustedView = true;
      this.view = zoomAbout(this.pinchStart.view, dist / this.pinchStart.dist, this.pinchStart.cx, this.pinchStart.cy);
      this.invalidate();
      return;
    }
    if (this.dragStart && this.pointers.has(e.pointerId)) {
      const dx = p.x - this.dragStart.x;
      const dy = p.y - this.dragStart.y;
      if (!this.moved && Math.hypot(dx, dy) > DRAG_THRESHOLD_PX) {
        this.moved = true;
        this.hideTip();
      }
      if (this.moved) {
        this.userAdjustedView = true;
        this.view = { ...this.view, x: this.dragStart.vx + dx, y: this.dragStart.vy + dy };
        this.canvas!.classList.add("is-panning");
        this.invalidate();
        return;
      }
    }
    this.setHover(this.nodeAt(p.x, p.y)?.id ?? null);
  };

  private onPointerUp = (e: PointerEvent): void => {
    const p = this.local(e);
    const wasMoved = this.moved;
    this.pointers.delete(e.pointerId);
    this.canvas!.releasePointerCapture?.(e.pointerId);
    if (this.pointers.size < 2) this.pinchStart = null;
    if (this.pointers.size === 0) {
      this.dragStart = null;
      this.canvas!.classList.remove("is-panning");
      if (!wasMoved) {
        const hit = this.nodeAt(p.x, p.y);
        if (hit) {
          this.keyboardId = hit.id;
          this.callbacks?.onSelect(hit.id);
        }
      }
      this.moved = false;
    }
  };

  private onPointerCancel = (e: PointerEvent): void => {
    this.pointers.delete(e.pointerId);
    this.pinchStart = null;
    this.dragStart = null;
    this.moved = false;
    this.canvas?.classList.remove("is-panning");
  };

  private onPointerLeave = (): void => {
    if (this.pointers.size === 0) this.setHover(null);
  };

  private onDoubleClick = (e: MouseEvent): void => {
    const p = this.local(e);
    const hit = this.nodeAt(p.x, p.y);
    if (hit) this.callbacks?.onActivate(hit.id);
  };

  private onWheel = (e: WheelEvent): void => {
    e.preventDefault();
    const p = this.local(e);
    const unit = e.deltaMode === 1 ? 16 : 1;
    const speed = e.ctrlKey ? 0.01 : 0.0018;
    this.userAdjustedView = true;
    this.view = zoomAbout(this.view, Math.exp(-e.deltaY * unit * speed), p.x, p.y);
    this.hideTip();
    this.invalidate();
  };

  private setHover(id: string | null): void {
    if (id === this.hoverId) {
      if (id) clearTimeout(this.tipHideTimer);
      return;
    }
    this.hoverId = id;
    this.canvas!.classList.toggle("is-hovering-node", id !== null);
    this.setActiveSetFor(id ?? this.currentFocusId());
    this.callbacks?.onFocusChange(id ?? this.keyboardId);
    if (id) this.showTip(id);
    else this.scheduleTipHide();
    this.invalidate();
  }

  // ── Keyboard ─────────────────────────────────────────────────────────

  private onKeyDown = (e: KeyboardEvent): void => {
    if (!this.scene) return;
    if (e.key === "ArrowUp" || e.key === "ArrowDown" || e.key === "ArrowLeft" || e.key === "ArrowRight") {
      e.preventDefault();
      const from = this.keyboardId ?? this.props?.selectedId ?? defaultFocusId(this.scene);
      let next: string | null = null;
      if (!this.keyboardId && from) next = from;
      else if (from) next = neighbourInDirection(this.scene, from, e.key as ArrowKey) ?? from;
      this.setKeyboardFocus(next);
    } else if (e.key === "Enter" || e.key === " ") {
      const id = this.keyboardId ?? this.props?.selectedId ?? null;
      if (id) {
        e.preventDefault();
        this.callbacks?.onSelect(id);
      }
    } else if (e.key === "PageDown" || e.key === "PageUp") {
      // Reaches every paper (including unconnected ones) in order of importance.
      e.preventDefault();
      e.stopPropagation();
      this.setKeyboardFocus(cycleFocus(this.scene, this.keyboardId ?? this.props?.selectedId ?? null, e.key === "PageDown" ? 1 : -1));
    } else if (/^[oOeE]$/.test(e.key) && !e.ctrlKey && !e.metaKey && !e.altKey) {
      const n = this.scene.byId.get(this.keyboardId ?? this.props?.selectedId ?? "");
      if (n) {
        e.preventDefault();
        e.stopPropagation();
        if (e.key === "o" || e.key === "O") this.callbacks?.onOpen?.(n);
        else this.callbacks?.onExpandFrom?.(n);
      }
    } else if (e.key === "Escape") {
      e.preventDefault();
      this.keyboardId = null;
      this.hoverId = null;
      this.hideTip();
      this.callbacks?.onFocusChange(null);
      this.callbacks?.onClear();
      this.setActiveSetFor(null);
    } else if (e.key === "+" || e.key === "=") {
      this.zoomBy(1.25);
    } else if (e.key === "-" || e.key === "_") {
      this.zoomBy(0.8);
    } else if (e.key === "0") {
      this.fit();
    }
  };

  private onBlur = (): void => {
    this.keyboardId = null;
    this.callbacks?.onFocusChange(this.hoverId);
    this.setActiveSetFor(this.hoverId ?? this.props?.selectedId ?? null);
  };

  private setKeyboardFocus(id: string | null): void {
    this.keyboardId = id;
    this.setActiveSetFor(id);
    const focused = id ? this.scene?.byId.get(id) : undefined;
    if (this.live) this.live.textContent = focused && this.callbacks ? this.callbacks.describe(focused) : "";
    this.callbacks?.onFocusChange(id);
    if (id) {
      this.ensureVisible(id);
      this.showTip(id);
    }
    this.invalidate();
  }

  /** Pans (without zooming) so a keyboard-focused node stays inside the viewport. */
  private ensureVisible(id: string): void {
    const pos = this.screenPosition(id);
    if (!pos) return;
    const margin = 48;
    let dx = 0;
    let dy = 0;
    if (pos.x < margin) dx = margin - pos.x;
    else if (pos.x > this.width - margin) dx = this.width - margin - pos.x;
    if (pos.y < margin) dy = margin - pos.y;
    else if (pos.y > this.height - margin) dy = this.height - margin - pos.y;
    if (dx || dy) this.view = { ...this.view, x: this.view.x + dx, y: this.view.y + dy };
  }

  // ── Tooltip ──────────────────────────────────────────────────────────

  private showTip(id: string): void {
    const tip = this.tip;
    const n = this.scene?.byId.get(id);
    if (!tip || !n || !this.callbacks) return;
    clearTimeout(this.tipHideTimer);
    this.callbacks.renderTooltip(tip, n);
    tip.hidden = false;
    const pos = this.screenPosition(id);
    if (!pos) return;
    const tw = tip.offsetWidth || 280;
    const th = tip.offsetHeight || 150;
    let left = pos.x + pos.r + 12;
    if (left + tw > this.width - 8) left = Math.max(8, pos.x - pos.r - 12 - tw);
    let top = pos.y - th / 2;
    top = Math.min(Math.max(8, top), Math.max(8, this.height - th - 8));
    tip.style.left = `${Math.round(left)}px`;
    tip.style.top = `${Math.round(top)}px`;
  }

  private scheduleTipHide(): void {
    clearTimeout(this.tipHideTimer);
    this.tipHideTimer = setTimeout(() => {
      if (!this.overTip && !this.hoverId && !this.keyboardId) this.hideTip();
    }, TOOLTIP_HIDE_DELAY_MS);
  }

  private hideTip(): void {
    clearTimeout(this.tipHideTimer);
    this.overTip = false;
    if (this.tip) this.tip.hidden = true;
  }
}

/** Stable DOM id used to tie canvas nodes to their accessible list mirror (list option ids). */
export function graphNodeDomId(nodeId: string): string {
  return `graph-node-${nodeId.replace(/[^A-Za-z0-9_-]/g, "_")}`;
}

/** The singleton controller behind the citation graph view. */
export const graphMap = new GraphMapController();
