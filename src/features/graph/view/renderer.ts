import { citationTicks, yearTicks } from "./scales";
import type { FocusSet } from "./hit";
import { drawOrder, timelineAxisEmpty, type Scene, type SceneEdge, type SceneNode } from "./scene";
import { timelineX, timelineY } from "./layout";
import { yearColor, type GraphTheme } from "./theme";

export interface ViewTransform {
  /** Zoom factor (screen px per world unit). */
  k: number;
  /** Screen translation. */
  x: number;
  y: number;
}

export const FADED_ALPHA = 0.15;
export const MIN_ZOOM = 0.15;
export const MAX_ZOOM = 6;

export interface DrawParams {
  scene: Scene;
  view: ViewTransform;
  /** CSS-pixel viewport size. */
  width: number;
  height: number;
  dpr: number;
  theme: GraphTheme;
  /** Active hover/keyboard focus neighbourhood (the set kept at full strength). */
  focus: FocusSet | null;
  /** 0..1: how strongly non-focus items are faded (animated by the controller). */
  focusMix: number;
  hoverId: string | null;
  keyboardId: string | null;
  selectedId: string | null;
  pathNodeIds: ReadonlySet<string>;
  pathEdgeKeys: ReadonlySet<string>;
  /** Caption of the timeline's unknown-year gutter. */
  unknownYearLabel: string;
  /** Caption of the timeline column holding years older than the first tick ("Before 2002"). */
  beforeYearLabel: string;
  /** Caption above the map shelf of papers without links. */
  shelfLabel: string;
  /** Screen rectangles (legend, controls) that labels must not cover. */
  obstacles?: readonly LabelRect[];
}

/** Minimal 2D-context surface used by the renderer (lets tests pass a recording fake). */
export type Ctx2D = Pick<
  CanvasRenderingContext2D,
  | "save"
  | "restore"
  | "setTransform"
  | "clearRect"
  | "fillRect"
  | "beginPath"
  | "moveTo"
  | "lineTo"
  | "quadraticCurveTo"
  | "arc"
  | "fill"
  | "stroke"
  | "closePath"
  | "measureText"
  | "fillText"
  | "strokeText"
  | "setLineDash"
> & {
  globalAlpha: number;
  fillStyle: string | CanvasGradient | CanvasPattern;
  strokeStyle: string | CanvasGradient | CanvasPattern;
  lineWidth: number;
  lineJoin: CanvasLineJoin;
  lineCap: CanvasLineCap;
  font: string;
  textAlign: CanvasTextAlign;
  textBaseline: CanvasTextBaseline;
};

export function worldToScreen(
  view: ViewTransform,
  x: number,
  y: number,
): [number, number] {
  return [x * view.k + view.x, y * view.k + view.y];
}

export function screenToWorld(
  view: ViewTransform,
  x: number,
  y: number,
): [number, number] {
  return [(x - view.x) / view.k, (y - view.y) / view.k];
}

/** Largest zoom applied when fitting (a lone node must not fill the whole canvas). */
export const MAX_FIT_ZOOM = 2.4;

/** Screen px of the stage taken by overlays (legend, controls) that the fitted graph must avoid. */
export interface Insets {
  top: number;
  right: number;
  bottom: number;
  left: number;
}

/** View transform that fits the scene bounds inside the viewport minus overlay insets. */
export function fitView(
  scene: Scene,
  width: number,
  height: number,
  insets: Partial<Insets> = {},
  pad = Math.max(28, Math.min(width, height) * 0.07),
): ViewTransform {
  const b = scene.bounds;
  const bw = Math.max(1, b.maxX - b.minX);
  const bh = Math.max(1, b.maxY - b.minY);
  const l = pad + (insets.left ?? 0);
  const r = pad + (insets.right ?? 0);
  const t = pad + (insets.top ?? 0);
  const bt = pad + (insets.bottom ?? 0);
  const availW = Math.max(40, width - l - r);
  const availH = Math.max(40, height - t - bt);
  const k = Math.min(MAX_FIT_ZOOM, MAX_ZOOM, Math.max(MIN_ZOOM, Math.min(availW / bw, availH / bh)));
  return {
    k,
    x: l + (availW - bw * k) / 2 - b.minX * k,
    y: t + (availH - bh * k) / 2 - b.minY * k,
  };
}

/** Control point of the slightly curved edge between two nodes (curvature is deterministic per edge). */
export function edgeControl(e: SceneEdge, bend = 0.1): [number, number] {
  const mx = (e.from.x + e.to.x) / 2;
  const my = (e.from.y + e.to.y) / 2;
  const dx = e.to.x - e.from.x;
  const dy = e.to.y - e.from.y;
  const sign = e.from.id < e.to.id ? 1 : -1;
  return [mx - dy * bend * sign, my + dx * bend * sign];
}

const LABEL_FONT_PX = 11;
/** Timeline arcs bow more than map edges so a focused paper's links read as arcs over the dots. */
const TIMELINE_BEND = 0.3;
/** Above this many focused links, spokes are drawn light in the neighbour's colour and without heads. */
export const DENSE_FOCUS_EDGES = 12;
/** Where along an edge (from the cited node) the direction arrow sits. */
const ARROW_AT = 0.6;

export interface LabelRect {
  x0: number;
  y0: number;
  x1: number;
  y1: number;
}

function overlaps(a: LabelRect, b: LabelRect): boolean {
  return a.x0 < b.x1 && a.x1 > b.x0 && a.y0 < b.y1 && a.y1 > b.y0;
}

/** Number of extra "most important external paper" labels revealed at a zoom level. */
export function topLabelCount(k: number): number {
  if (k < 1.1) return 0;
  return Math.min(16, Math.round(3 + (k - 1.1) * 10));
}

function nodeAlpha(p: DrawParams, id: string): number {
  if (!p.focus || p.focusMix <= 0) return 1;
  return p.focus.nodeIds.has(id) ? 1 : 1 - (1 - FADED_ALPHA) * p.focusMix;
}

function edgeAlpha(p: DrawParams, e: SceneEdge): number {
  if (p.pathEdgeKeys.has(e.key)) return 1;
  if (!p.focus || p.focusMix <= 0) return 1;
  return p.focus.edgeKeys.has(e.key) ? 1 : 1 - (1 - FADED_ALPHA) * p.focusMix;
}

/** Id whose neighbourhood is currently emphasised (hover > keyboard > selection). */
export function focusIdOf(p: Pick<DrawParams, "hoverId" | "keyboardId" | "selectedId">): string | null {
  return p.hoverId ?? p.keyboardId ?? p.selectedId;
}

function drawArrowHead(ctx: Ctx2D, tipX: number, tipY: number, ang: number, size: number): void {
  ctx.beginPath();
  ctx.moveTo(tipX, tipY);
  ctx.lineTo(tipX - size * Math.cos(ang - 0.42), tipY - size * Math.sin(ang - 0.42));
  ctx.lineTo(tipX - size * Math.cos(ang + 0.42), tipY - size * Math.sin(ang + 0.42));
  ctx.closePath();
  ctx.fill();
}

/** Draws the timeline grid and axes; returns the screen rects of its text so labels can avoid them. */
function drawTimelineGrid(ctx: Ctx2D, p: DrawParams): LabelRect[] {
  const { scene, view, theme, width, height } = p;
  const frame = scene.frame;
  const reserved: LabelRect[] = [];
  if (!frame) return reserved;
  ctx.save();
  ctx.font = `${LABEL_FONT_PX}px ${theme.fontFamily}`;
  ctx.textBaseline = "alphabetic";
  ctx.lineWidth = 1;
  ctx.strokeStyle = theme.line;
  ctx.fillStyle = theme.inkSecondary;
  const top = worldToScreen(view, 0, 0)[1];
  const bottom = worldToScreen(view, 0, frame.height)[1];
  const axisY = Math.min(height - 8, bottom + 18);
  const reserve = (x0: number, baseline: number, w: number): void => {
    reserved.push({ x0, y0: baseline - LABEL_FONT_PX - 1, x1: x0 + w, y1: baseline + 3 });
  };
  // The "before first tick" caption is laid out first so tick labels that would print over it are skipped.
  let beforeRect: LabelRect | null = null;
  let beforeX = 0;
  if (frame.clampedBelow) {
    ctx.textAlign = "center";
    beforeX = worldToScreen(view, frame.clampX, 0)[0];
    const bw = ctx.measureText(p.beforeYearLabel).width;
    beforeRect = { x0: beforeX - bw / 2 - 2, y0: axisY - LABEL_FONT_PX - 1, x1: beforeX + bw / 2 + 2, y1: axisY + 3 };
  }
  ctx.textAlign = "center";
  for (const year of yearTicks(frame.minYear, frame.maxYear)) {
    const sx = Math.round(worldToScreen(view, timelineX(frame, year), 0)[0]) + 0.5;
    if (sx < 0 || sx > width) continue;
    ctx.beginPath();
    ctx.moveTo(sx, top);
    ctx.lineTo(sx, bottom);
    ctx.stroke();
    const label = String(year);
    const w = ctx.measureText(label).width;
    const rect: LabelRect = { x0: sx - w / 2 - 2, y0: axisY - LABEL_FONT_PX - 1, x1: sx + w / 2 + 2, y1: axisY + 3 };
    if (beforeRect && overlaps(rect, beforeRect)) continue;
    ctx.fillText(label, sx, axisY);
    reserved.push(rect);
  }
  if (frame.clampedBelow && beforeRect) {
    // Years older than the first tick share one column; it is labelled so they are not mistaken for the first year.
    const edge = Math.round(worldToScreen(view, 0, 0)[0]) + 0.5;
    ctx.strokeStyle = theme.lineStrong;
    ctx.setLineDash([2, 4]);
    ctx.beginPath();
    ctx.moveTo(edge, top);
    ctx.lineTo(edge, bottom);
    ctx.stroke();
    ctx.setLineDash([]);
    ctx.fillStyle = theme.inkSecondary;
    ctx.fillText(p.beforeYearLabel, beforeX, axisY);
    reserved.push(beforeRect);
  }
  ctx.textAlign = "start";
  ctx.strokeStyle = theme.line;
  ctx.fillStyle = theme.inkSecondary;
  const maxValue = Math.pow(10, frame.maxLog / 1.08) - 1;
  for (const c of timelineAxisEmpty(scene) ? [] : citationTicks(maxValue)) {
    const sy = Math.round(worldToScreen(view, 0, timelineY(frame, c))[1]) + 0.5;
    if (sy < 0 || sy > height) continue;
    ctx.beginPath();
    ctx.moveTo(0, sy);
    ctx.lineTo(width, sy);
    ctx.stroke();
    const label = c >= 1000 ? `${c / 1000}k` : String(c);
    ctx.fillText(label, 8, sy - 4);
    reserve(6, sy - 4, ctx.measureText(label).width + 4);
  }
  if (frame.hasUnknown) {
    // Separate gutter for papers without a year: divider line plus a caption right above its dots.
    const gx = Math.round(worldToScreen(view, frame.gutterEdge, 0)[0]) + 0.5;
    ctx.strokeStyle = theme.lineStrong;
    ctx.setLineDash([4, 4]);
    ctx.beginPath();
    ctx.moveTo(gx, top);
    ctx.lineTo(gx, bottom);
    ctx.stroke();
    ctx.setLineDash([]);
    const dots = scene.nodes.filter((n) => typeof n.node.year !== "number");
    const dotTop = dots.length
      ? Math.min(...dots.map((n) => worldToScreen(view, n.x, n.y)[1] - Math.max(2.5, n.r * view.k)))
      : top + 40;
    const capY = Math.max(top + LABEL_FONT_PX + 4, Math.min(bottom - 6, dotTop - 14));
    ctx.fillStyle = theme.inkSecondary;
    ctx.textAlign = "right";
    ctx.fillText(p.unknownYearLabel, gx - 8, capY);
    const w = ctx.measureText(p.unknownYearLabel).width;
    reserved.push({ x0: gx - 10 - w, y0: capY - LABEL_FONT_PX - 1, x1: gx - 6, y1: capY + 3 });
  }
  ctx.restore();
  return reserved;
}

/** Caption above the map's shelf of unconnected papers. */
function drawShelfCaption(ctx: Ctx2D, p: DrawParams): LabelRect[] {
  const { scene, view, theme } = p;
  if (scene.mode !== "map" || !scene.shelf) return [];
  const [sx, sy] = worldToScreen(view, scene.shelf.x, scene.shelf.y);
  ctx.save();
  ctx.font = `${LABEL_FONT_PX}px ${theme.fontFamily}`;
  ctx.fillStyle = theme.inkSecondary;
  ctx.textAlign = "start";
  ctx.textBaseline = "alphabetic";
  ctx.fillText(p.shelfLabel, sx, sy);
  const w = ctx.measureText(p.shelfLabel).width;
  ctx.restore();
  return [{ x0: sx - 2, y0: sy - LABEL_FONT_PX - 1, x1: sx + w + 2, y1: sy + 3 }];
}

function drawEdges(ctx: Ctx2D, p: DrawParams): void {
  const { scene, view, theme } = p;
  const timeline = scene.mode === "timeline";
  const bend = timeline ? TIMELINE_BEND : 0.1;
  const fid = focusIdOf(p);
  const dense = p.focus && p.focusMix > 0 ? p.focus.edgeKeys.size > DENSE_FOCUS_EDGES : false;
  ctx.lineCap = "round";
  for (const e of scene.edges) {
    const onPath = p.pathEdgeKeys.has(e.key);
    const focused = Boolean(p.focus?.edgeKeys.has(e.key)) && p.focusMix > 0;
    // The timeline only draws edges of the focused paper: all of them together are a hairball.
    if (timeline && !focused && !onPath) continue;
    const a = edgeAlpha(p, e);
    const [cx, cy] = edgeControl(e, bend);
    const [x1, y1] = worldToScreen(view, e.to.x, e.to.y);
    const [x2, y2] = worldToScreen(view, e.from.x, e.from.y);
    const [ccx, ccy] = worldToScreen(view, cx, cy);
    const neighbour = fid && e.from.id === fid ? e.to : e.from;
    const spoke = focused && dense && !onPath;
    const color = onPath ? theme.warn : spoke ? yearColorOf(p, neighbour) : focused ? theme.accent : theme.inkMuted;
    ctx.globalAlpha = (onPath ? 0.9 : spoke ? 0.34 : focused ? 0.62 : 0.13) * a;
    ctx.strokeStyle = color;
    ctx.fillStyle = color;
    ctx.lineWidth = Math.max(0.6, e.width * (spoke ? 0.9 : focused || onPath ? 1.4 : 0.9) * Math.min(1.6, Math.max(0.7, view.k)));
    ctx.beginPath();
    ctx.moveTo(x1, y1);
    ctx.quadraticCurveTo(ccx, ccy, x2, y2);
    ctx.stroke();
    // Direction (cited -> citing, "old -> new") is an arrow in the middle of the edge, never on the
    // node rims, so rings do not hide it and a hub's links do not stack their heads.
    if ((focused && !dense) || onPath) {
      const t = ARROW_AT;
      const px = (1 - t) * (1 - t) * x1 + 2 * (1 - t) * t * ccx + t * t * x2;
      const py = (1 - t) * (1 - t) * y1 + 2 * (1 - t) * t * ccy + t * t * y2;
      const dx = 2 * (1 - t) * (ccx - x1) + 2 * t * (x2 - ccx);
      const dy = 2 * (1 - t) * (ccy - y1) + 2 * t * (y2 - ccy);
      ctx.globalAlpha = Math.min(1, (onPath ? 1 : 0.85) * a);
      drawArrowHead(ctx, px, py, Math.atan2(dy, dx), 8);
    }
  }
  ctx.globalAlpha = 1;
}

function yearColorOf(p: DrawParams, n: SceneNode): string {
  return yearColor(p.theme, n.t);
}

function isLeafNode(n: SceneNode): boolean {
  return !n.node.inLibrary && !n.isSeed && n.degree <= 1 && n.citations <= 1;
}

function drawNode(ctx: Ctx2D, p: DrawParams, n: SceneNode): void {
  const { view, theme } = p;
  const [sx, sy] = worldToScreen(view, n.x, n.y);
  const r = Math.max(2.5, n.r * view.k);
  const color = yearColorOf(p, n);
  const onPath = p.pathNodeIds.has(n.id);
  const alpha = onPath ? 1 : nodeAlpha(p, n.id);
  ctx.globalAlpha = alpha;

  ctx.beginPath();
  ctx.arc(sx, sy, r, 0, Math.PI * 2);
  if (n.node.inLibrary) {
    // In library: solid fill, thin background-coloured separator ring.
    ctx.fillStyle = color;
    ctx.fill();
    ctx.lineWidth = 1.5;
    ctx.strokeStyle = theme.bg;
    ctx.stroke();
  } else if (p.scene.mode === "timeline" && isLeafNode(n)) {
    // Tiny outlined leaves stacked in a year column read as chain links: fill them lightly instead.
    ctx.globalAlpha = alpha * 0.6;
    ctx.fillStyle = color;
    ctx.fill();
    ctx.globalAlpha = alpha;
  } else {
    // External (cached) paper: light tint of the year colour inside a 1px outline.
    ctx.fillStyle = theme.bg;
    ctx.fill();
    ctx.globalAlpha = alpha * 0.22;
    ctx.fillStyle = color;
    ctx.fill();
    ctx.globalAlpha = alpha;
    ctx.lineWidth = 1;
    ctx.strokeStyle = color;
    ctx.stroke();
  }

  const isSelected = p.selectedId === n.id;
  const isHover = p.hoverId === n.id || p.keyboardId === n.id;
  // At most two rings: the seed ring is folded into the selection halo, and hover only rings
  // a node that is not already selected.
  if (n.isSeed && !isSelected) {
    ctx.beginPath();
    ctx.arc(sx, sy, r + 3.5, 0, Math.PI * 2);
    ctx.lineWidth = 1.5;
    ctx.strokeStyle = theme.ink;
    ctx.stroke();
  }
  if (onPath) {
    ctx.beginPath();
    ctx.arc(sx, sy, r + 3.5, 0, Math.PI * 2);
    ctx.lineWidth = 2.2;
    ctx.strokeStyle = theme.warn;
    ctx.stroke();
  }
  if (isSelected) {
    ctx.beginPath();
    ctx.arc(sx, sy, r + 4, 0, Math.PI * 2);
    ctx.fillStyle = theme.accentSoft;
    ctx.fill();
    ctx.lineWidth = n.isSeed ? 3 : 2.5;
    ctx.strokeStyle = theme.accent;
    ctx.stroke();
    if (n.isSeed) {
      // Seed marker inside the halo (a thin ink ring just outside the node).
      ctx.beginPath();
      ctx.arc(sx, sy, r + 1.5, 0, Math.PI * 2);
      ctx.lineWidth = 1.2;
      ctx.strokeStyle = theme.ink;
      ctx.stroke();
    }
  } else if (isHover) {
    ctx.beginPath();
    ctx.arc(sx, sy, r + (n.isSeed ? 7.5 : 4), 0, Math.PI * 2);
    ctx.lineWidth = 1.5;
    ctx.strokeStyle = theme.inkSecondary;
    ctx.stroke();
  }
  ctx.globalAlpha = 1;
}

function drawLabels(ctx: Ctx2D, p: DrawParams, reserved: readonly LabelRect[]): void {
  const { scene, view, theme } = p;
  ctx.font = `${LABEL_FONT_PX}px ${theme.fontFamily}`;
  ctx.textAlign = "center";
  ctx.textBaseline = "top";
  ctx.lineJoin = "round";

  interface Candidate {
    n: SceneNode;
    text: string;
    priority: number;
    forced: boolean;
  }
  const candidates: Candidate[] = [];
  const seen = new Set<string>();
  const add = (n: SceneNode | undefined, priority: number, forced: boolean): void => {
    if (!n || seen.has(n.id)) return;
    seen.add(n.id);
    candidates.push({ n, text: n.label, priority, forced });
  };
  // Leaves are labelled only on hover/focus; hubs (in-library papers) and seeds are always labelled.
  add(p.hoverId ? scene.byId.get(p.hoverId) : undefined, 0, true);
  add(p.keyboardId ? scene.byId.get(p.keyboardId) : undefined, 0, true);
  add(p.selectedId ? scene.byId.get(p.selectedId) : undefined, 1, true);
  for (const n of scene.nodes) if (n.isSeed) add(n, 2, true);
  const byImportance = [...scene.nodes].sort((a, b) => b.importance - a.importance || (a.id < b.id ? -1 : 1));
  byImportance.forEach((n, i) => {
    if (n.node.inLibrary) add(n, 10 + i, false);
  });
  const limit = topLabelCount(view.k);
  let extra = 0;
  for (const n of byImportance) {
    if (extra >= limit) break;
    if (n.node.inLibrary || n.r <= 5) continue;
    add(n, 200 + extra, false);
    extra++;
  }

  // Labels avoid other labels, axis text and every drawn node disc (except the node they name).
  const discs: Array<{ id: string; rect: LabelRect }> = [];
  for (const n of scene.nodes) {
    const [sx, sy] = worldToScreen(view, n.x, n.y);
    const r = Math.max(2.5, n.r * view.k);
    if (sx < -r || sx > p.width + r || sy < -r || sy > p.height + r || r < 3) continue;
    discs.push({ id: n.id, rect: { x0: sx - r, y0: sy - r, x1: sx + r, y1: sy + r } });
  }
  const placed: LabelRect[] = [...reserved];
  candidates.sort((a, b) => a.priority - b.priority);
  for (const c of candidates) {
    const [sx, sy] = worldToScreen(view, c.n.x, c.n.y);
    const r = Math.max(2.5, c.n.r * view.k) + (c.n.isSeed ? 3.5 : 0);
    const alpha = c.forced ? 1 : nodeAlpha(p, c.n.id);
    if (alpha < 0.5) continue;
    if (sx < -80 || sx > p.width + 80 || sy < -40 || sy > p.height + 40) continue;
    ctx.font = `${c.forced ? "600 " : ""}${LABEL_FONT_PX}px ${theme.fontFamily}`;
    const w = ctx.measureText(c.text).width;
    const h = LABEL_FONT_PX + 4;
    const below: LabelRect = { x0: sx - w / 2 - 2, y0: sy + r + 3, x1: sx + w / 2 + 2, y1: sy + r + 3 + h };
    const above: LabelRect = { ...below, y0: sy - r - 3 - h, y1: sy - r - 3 };
    const right: LabelRect = { x0: sx + r + 4, y0: sy - h / 2, x1: sx + r + 4 + w + 4, y1: sy + h / 2 };
    const left: LabelRect = { x0: sx - r - 4 - w - 4, y0: sy - h / 2, x1: sx - r - 4, y1: sy + h / 2 };
    const clearOfDiscs = (rect: LabelRect): boolean => !discs.some((d) => d.id !== c.n.id && overlaps(d.rect, rect));
    const inside = (rect: LabelRect): boolean => rect.x0 >= 2 && rect.x1 <= p.width - 2 && rect.y0 >= 2 && rect.y1 <= p.height - 2;
    const free = (rect: LabelRect): boolean => inside(rect) && clearOfDiscs(rect) && !placed.some((o) => overlaps(o, rect));
    const clearOfAxis = (rect: LabelRect): boolean => !reserved.some((o) => overlaps(o, rect));
    let rect: LabelRect | null = null;
    for (const cand of [below, above, right, left]) {
      if (free(cand)) {
        rect = cand;
        break;
      }
    }
    // Forced labels (hover/selection/seed) always show, but still step around axis text.
    if (!rect && c.forced) rect = [below, above, right, left].find(clearOfAxis) ?? below;
    if (!rect) continue;
    // Forced labels may straddle the canvas edge: shift the text fully into view and use the shifted box
    // for collision, so later labels test against what is actually drawn.
    const tx0 = rect === right ? rect.x0 + (w + 4) / 2 : rect === left ? rect.x1 - (w + 4) / 2 : sx;
    const tx = Math.min(p.width - w / 2 - 3, Math.max(w / 2 + 3, tx0));
    const dy = rect.y0 < 2 ? 2 - rect.y0 : rect.y1 > p.height - 2 ? p.height - 2 - rect.y1 : 0;
    const shifted: LabelRect = { x0: tx - w / 2 - 2, y0: rect.y0 + dy, x1: tx + w / 2 + 2, y1: rect.y1 + dy };
    placed.push(shifted);
    rect = shifted;
    ctx.globalAlpha = alpha;
    ctx.lineWidth = 3.5;
    ctx.strokeStyle = theme.bg;
    ctx.strokeText(c.text, tx, rect.y0 + 1);
    ctx.fillStyle = theme.ink;
    ctx.fillText(c.text, tx, rect.y0 + 1);
  }
  ctx.globalAlpha = 1;
  ctx.textAlign = "start";
}

/** Paints one full frame. Pure with respect to everything but the context. */
export function drawScene(ctx: Ctx2D, p: DrawParams): void {
  ctx.setTransform(p.dpr, 0, 0, p.dpr, 0, 0);
  ctx.clearRect(0, 0, p.width, p.height);
  ctx.globalAlpha = 1;
  const reserved = [
    ...(p.scene.mode === "timeline" ? drawTimelineGrid(ctx, p) : drawShelfCaption(ctx, p)),
    ...(p.obstacles ?? []),
  ];
  drawEdges(ctx, p);
  const ordered = drawOrder(p.scene.nodes);
  for (const n of ordered) drawNode(ctx, p, n);
  drawLabels(ctx, p, reserved);
}
