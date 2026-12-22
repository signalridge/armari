import { ACTION_NAMED_KEYS, type ActionScope, type ActionTableEntry } from "../api/actions.gen";
import type { UIPlatform } from "./platform";

export interface ShortcutSpec {
  mod?: boolean;
  meta?: boolean;
  ctrl?: boolean;
  shift?: boolean;
  alt?: boolean;
  key: string;
}

export type ActionCategory =
  | "navigation"
  | "paper"
  | "agent"
  | "import"
  | "settings"
  | "view";

export interface ActionDef {
  id: string;
  title: () => string;
  subtitle?: () => string;
  category: ActionCategory;
  scope?: ActionScope;
  defaultAccelerator?: string;
  accelerator?: string;
  overridden?: boolean;
  unbound?: boolean;
  inShortcuts?: boolean;
  requiresDesktopHost?: boolean;
  shortcut?: ShortcutSpec;
  /** Additional key bindings that invoke this action without creating duplicate palette rows. */
  aliases?: ShortcutSpec[];
  /** Hide internal actions (e.g. Escape overlay dismissal) from the ⌘K palette list. */
  hidden?: boolean;
  when?: () => boolean;
  run: () => void | Promise<void>;
}

export interface KeymapConflict {
  canonical: string;
  shortcut: string;
  actionIds: string[];
}

export interface ResolvedActionBinding {
  id: string;
  shortcut?: ShortcutSpec;
  accelerator: string;
  canonical: string;
  overridden: boolean;
  unbound: boolean;
}

export interface KeymapResolution {
  bindings: Record<string, ResolvedActionBinding>;
  conflicts: KeymapConflict[];
  invalid: Array<{ actionId: string; shortcut: string }>;
  unknownActions: string[];
}

const INTERACTIVE_SELECTOR =
  'button, a[href], [role="menuitem"], [role="tab"], [role="button"], summary, input, textarea, select, [contenteditable=""], [contenteditable="true"]';

/**
 * Returns true if the keyboard event is part of an active IME composition.
 * Checks both `isComposing` and `keyCode === 229` to handle the macOS WKWebView /
 * Safari quirk where `compositionend` fires before `keydown(Escape, keyCode: 229)`.
 */
export function isImeComposing(e: Pick<KeyboardEvent, "isComposing" | "keyCode">): boolean {
  return Boolean(e.isComposing || e.keyCode === 229);
}

export function isEditableTarget(target: EventTarget | null): boolean {
  if (!target || typeof target !== "object") return false;
  const el = target as {
    tagName?: unknown;
    isContentEditable?: unknown;
    closest?: (sel: string) => unknown;
  };
  if (typeof el.tagName !== "string") return false;
  const tag = el.tagName.toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
    return true;
  }
  return Boolean(el.isContentEditable);
}

/**
 * Returns true if the keyboard event originated inside a focusable/interactive
 * control that owns non-modifier keys (such as Enter or Arrow keys).
 */
export function isInteractiveTarget(target: EventTarget | null): boolean {
  if (isEditableTarget(target)) return true;
  if (!target || typeof target !== "object") return false;
  const el = target as { closest?: (sel: string) => unknown };
  return typeof el.closest === "function" && Boolean(el.closest(INTERACTIVE_SELECTOR));
}

const CANONICAL_TO_WEB_KEY: Record<string, string> = {
  Space: " ",
  Up: "ArrowUp",
  Down: "ArrowDown",
  Left: "ArrowLeft",
  Right: "ArrowRight",
};

const NAMED_WEB_KEYS: Record<string, string> = Object.fromEntries(
  Object.entries(ACTION_NAMED_KEYS).map(([alias, canonical]) => [
    alias,
    CANONICAL_TO_WEB_KEY[canonical] ?? canonical,
  ]),
);

const CANONICAL_NAMED_KEYS: Record<string, string> = {
  " ": "Space",
  arrowup: "Up",
  arrowdown: "Down",
  arrowleft: "Left",
  arrowright: "Right",
};

function splitAcceleratorParts(raw: string): string[] {
  const parts = raw.split("+");
  if (raw.endsWith("++")) {
    return [...parts.slice(0, -2), "+"];
  }
  if (raw === "+") {
    return ["+"];
  }
  return parts;
}

export function parseAccelerator(raw: string, platform: UIPlatform): ShortcutSpec | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const parts = splitAcceleratorParts(trimmed);
  const spec: ShortcutSpec = { key: "" };

  for (let i = 0; i < parts.length; i++) {
    const p = parts[i]?.trim() ?? "";
    if (!p) return null;
    const lower = p.toLowerCase();
    const isLast = i === parts.length - 1;
    if (!isLast) {
      switch (lower) {
        case "command":
        case "cmd":
        case "super":
        case "meta":
        case "win":
          spec.meta = true;
          break;
        case "control":
        case "ctrl":
          spec.ctrl = true;
          break;
        case "commandorcontrol":
        case "cmdorctrl":
        case "mod":
          spec.mod = true;
          break;
        case "alt":
        case "option":
        case "altgr":
          spec.alt = true;
          break;
        case "shift":
          spec.shift = true;
          break;
        default:
          return null;
      }
      continue;
    }

    const named = NAMED_WEB_KEYS[lower];
    if (named) {
      spec.key = named;
    } else if (Array.from(p).length === 1) {
      spec.key = p.toLowerCase();
    } else if (/^f([1-9]|1[0-9]|2[0-4])$/.test(lower)) {
      spec.key = lower.toUpperCase();
    } else if (/^num[0-9]$/.test(lower)) {
      spec.key = "Num" + lower.slice(3);
    } else {
      return null;
    }
  }

  if (!spec.key) return null;
  if (spec.mod) {
    if (platform === "mac" && spec.meta) {
      spec.mod = true;
      spec.meta = false;
    } else if (platform !== "mac" && spec.ctrl) {
      spec.mod = true;
      spec.ctrl = false;
    }
  }
  return spec;
}

export function canonicalShortcutKey(spec: ShortcutSpec, platform: UIPlatform): string {
  const wantMeta = Boolean(spec.meta) || (Boolean(spec.mod) && platform === "mac");
  const wantCtrl = Boolean(spec.ctrl) || (Boolean(spec.mod) && platform !== "mac");
  const wantAlt = Boolean(spec.alt);
  const wantShift = Boolean(spec.shift);

  const parts: string[] = [];
  if (wantMeta) parts.push("Super");
  if (wantCtrl) parts.push("Ctrl");
  if (wantAlt) parts.push("Alt");
  if (wantShift) parts.push("Shift");

  const lower = spec.key.toLowerCase();
  const namedCanon = CANONICAL_NAMED_KEYS[lower];
  if (namedCanon) {
    parts.push(namedCanon);
  } else if (Array.from(spec.key).length === 1) {
    parts.push(lower);
  } else {
    parts.push(spec.key);
  }
  return parts.join("+");
}

export function formatConfigAccelerator(spec: ShortcutSpec, platform: UIPlatform): string {
  const wantMeta = Boolean(spec.meta) || (Boolean(spec.mod) && platform === "mac");
  const wantCtrl = Boolean(spec.ctrl) || (Boolean(spec.mod) && platform !== "mac");
  const parts: string[] = [];
  if (spec.mod || (platform === "mac" && wantMeta && !wantCtrl) || (platform !== "mac" && wantCtrl && !wantMeta)) {
    if (wantMeta || wantCtrl) {
      parts.push("CmdOrCtrl");
    }
  } else {
    if (wantMeta) parts.push(platform === "mac" ? "Cmd" : platform === "win" ? "Win" : "Super");
    if (wantCtrl) parts.push("Ctrl");
  }
  if (spec.alt) parts.push("Alt");
  if (spec.shift) parts.push("Shift");

  const lower = spec.key.toLowerCase();
  if (spec.key === "+") {
    parts.push("Plus");
  } else if (spec.key === " ") {
    parts.push("Space");
  } else if (CANONICAL_NAMED_KEYS[lower]) {
    parts.push(CANONICAL_NAMED_KEYS[lower]!);
  } else if (Array.from(spec.key).length === 1) {
    parts.push(spec.key.toUpperCase());
  } else {
    parts.push(spec.key);
  }
  return parts.join("+");
}

export function resolveActionKeymap(
  entries: readonly ActionTableEntry[],
  overrides: Record<string, string> | undefined,
  platform: UIPlatform,
): KeymapResolution {
  const bindings: Record<string, ResolvedActionBinding> = {};
  const invalid: Array<{ actionId: string; shortcut: string }> = [];
  const unknownActions: string[] = [];
  const knownIds = new Set(entries.map((e) => e.id));

  if (overrides) {
    for (const id of Object.keys(overrides).sort()) {
      if (!knownIds.has(id)) {
        unknownActions.push(id);
      }
    }
  }

  const claims = new Map<string, Array<{ actionId: string; display: string }>>();

  for (const entry of entries) {
    const hasOverride = overrides !== undefined && Object.prototype.hasOwnProperty.call(overrides, entry.id);
    const rawOverride = hasOverride ? (overrides![entry.id] ?? "").trim() : "";
    const isUnbound =
      hasOverride &&
      (rawOverride === "" || rawOverride.toLowerCase() === "none" || rawOverride.toLowerCase() === "unbound");

    let raw = isUnbound ? "" : hasOverride ? rawOverride : entry.defaultShortcut;
    let spec: ShortcutSpec | undefined;
    let canonical = "";
    let accelerator = "";

    if (raw) {
      const parsed = parseAccelerator(raw, platform);
      if (!parsed) {
        invalid.push({ actionId: entry.id, shortcut: raw });
        if (hasOverride && entry.defaultShortcut) {
          const fallback = parseAccelerator(entry.defaultShortcut, platform);
          if (fallback) {
            spec = fallback;
            accelerator = entry.defaultShortcut;
            canonical = canonicalShortcutKey(fallback, platform);
          }
        }
      } else {
        spec = parsed;
        accelerator = hasOverride ? formatConfigAccelerator(parsed, platform) : raw;
        canonical = canonicalShortcutKey(parsed, platform);
      }
    }

    if (canonical) {
      const list = claims.get(canonical) ?? [];
      list.push({ actionId: entry.id, display: accelerator });
      claims.set(canonical, list);
    }

    for (const alias of entry.aliases ?? []) {
      const aliasSpec = parseAccelerator(alias, platform);
      if (!aliasSpec) continue;
      const aliasCanon = canonicalShortcutKey(aliasSpec, platform);
      const list = claims.get(aliasCanon) ?? [];
      list.push({ actionId: entry.id, display: alias });
      claims.set(aliasCanon, list);
    }

    bindings[entry.id] = {
      id: entry.id,
      shortcut: spec,
      accelerator,
      canonical,
      overridden: hasOverride,
      unbound: !spec,
    };
  }

  const conflicts: KeymapConflict[] = [];
  for (const [canonical, list] of [...claims.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    const uniqIds = Array.from(new Set(list.map((c) => c.actionId)));
    if (uniqIds.length > 1) {
      conflicts.push({
        canonical,
        shortcut: list[0]!.display,
        actionIds: uniqIds,
      });
    }
  }

  return { bindings, conflicts, invalid, unknownActions };
}

function resolveEventKeyName(e: KeyboardEvent): string {
  const code = e.code;
  const numpad = /^Numpad([0-9])$/.exec(code);
  if (numpad?.[1]) return `Num${numpad[1]}`;
  switch (code) {
    case "NumpadDecimal":
      return "NumDec";
    case "NumpadAdd":
      return "NumAdd";
    case "NumpadSubtract":
      return "NumSub";
    case "NumpadMultiply":
      return "NumMult";
    case "NumpadDivide":
      return "NumDiv";
    default:
      break;
  }
  // Hybrid Latin / non-Latin matching (P60):
  // - Single ASCII Latin letters respect the active layout (e.g. German QWERTZ Z/Y).
  // - Non-Latin IME keys (e.g. Japanese Kana "つ") or macOS Option dead/special chars ("π")
  //   fall back to physical `e.code` so modifier shortcuts stay usable across layouts.
  if (/^[a-z]$/i.test(e.key)) {
    return e.key.toLowerCase();
  }
  if (/^[0-9]$/.test(e.key) && !e.altKey) {
    return e.key;
  }
  if (e.altKey || e.shiftKey || e.metaKey || e.ctrlKey) {
    const letter = /^Key([A-Z])$/.exec(code);
    if (letter?.[1]) return letter[1].toLowerCase();
    const digit = /^Digit([0-9])$/.exec(code);
    if (digit?.[1]) return digit[1];
  }
  return e.key === " " ? " " : e.key;
}

export function eventToAcceleratorString(e: KeyboardEvent, platform: UIPlatform): string | null {
  if (isImeComposing(e)) return null;
  const key = e.key;
  if (
    key === "Meta" ||
    key === "Control" ||
    key === "Shift" ||
    key === "Alt" ||
    key === "AltGraph" ||
    key === "CapsLock"
  ) {
    return null;
  }
  const spec: ShortcutSpec = {
    meta: e.metaKey,
    ctrl: e.ctrlKey,
    alt: e.altKey,
    shift: e.shiftKey,
    key: resolveEventKeyName(e),
  };
  const formatted = formatConfigAccelerator(spec, platform);
  if (!parseAccelerator(formatted, platform)) {
    return null;
  }
  return formatted;
}

export function matchesShortcut(
  e: KeyboardEvent,
  spec: ShortcutSpec,
  platform: UIPlatform,
): boolean {
  const wantMeta = Boolean(spec.meta) || (Boolean(spec.mod) && platform === "mac");
  const wantCtrl = Boolean(spec.ctrl) || (Boolean(spec.mod) && platform !== "mac");
  const wantShift = Boolean(spec.shift);
  const wantAlt = Boolean(spec.alt);
  if (e.metaKey !== wantMeta) return false;
  if (e.ctrlKey !== wantCtrl) return false;
  if (e.shiftKey !== wantShift) return false;
  if (e.altKey !== wantAlt) return false;
  if (/^Num[0-9]$/.test(spec.key)) {
    const d = spec.key.slice(3);
    return e.code === `Numpad${d}` || e.key === d;
  }
  const actual = e.code ? resolveEventKeyName(e) : e.key;
  return actual.toLowerCase() === spec.key.toLowerCase();
}

function formatKeyLabel(
  rawKey: string,
  m?: { keyUp: () => string; keyDown: () => string; keyEnter: () => string; keyEscape: () => string },
): string {
  switch (rawKey) {
    case "ArrowUp":
      return m ? m.keyUp() : "↑";
    case "ArrowDown":
      return m ? m.keyDown() : "↓";
    case "ArrowLeft":
      return "←";
    case "ArrowRight":
      return "→";
    case "Enter":
      return m ? m.keyEnter() : "↵";
    case "Escape":
      return m ? m.keyEscape() : "Esc";
    case " ":
      return "Space";
    default:
      return rawKey.length === 1 ? rawKey.toUpperCase() : rawKey;
  }
}

export function formatShortcut(
  spec: ShortcutSpec,
  platform: UIPlatform,
  m?: { keyUp: () => string; keyDown: () => string; keyEnter: () => string; keyEscape: () => string },
): string {
  const isMac = platform === "mac";
  const wantMeta = Boolean(spec.meta) || (Boolean(spec.mod) && isMac);
  const wantCtrl = Boolean(spec.ctrl) || (Boolean(spec.mod) && !isMac);
  const parts: string[] = [];
  if (wantMeta) parts.push(isMac ? "⌘" : platform === "win" ? "Win+" : "Super+");
  if (wantCtrl) parts.push(isMac ? "⌃" : "Ctrl+");
  if (spec.alt) parts.push(isMac ? "⌥" : "Alt+");
  if (spec.shift) parts.push(isMac ? "⇧" : "Shift+");
  parts.push(formatKeyLabel(spec.key, m));
  return parts.join("");
}

export interface ActionRegistry {
  register(def: ActionDef): () => void;
  list(): ActionDef[];
  get(id: string): ActionDef | undefined;
  run(id: string): Promise<boolean>;
  applyKeymap(
    entries: readonly ActionTableEntry[],
    overrides: Record<string, string> | undefined,
    platform: UIPlatform,
  ): KeymapResolution;
  conflicts(): KeymapConflict[];
  handleKeyDown(e: KeyboardEvent, platform: UIPlatform, hasOpenOverlay: boolean): boolean;
}

export function createActionRegistry(): ActionRegistry {
  const actions = new Map<string, ActionDef>();
  let activeConflicts: KeymapConflict[] = [];

  function register(def: ActionDef): () => void {
    actions.set(def.id, def);
    return () => {
      actions.delete(def.id);
    };
  }

  function list(): ActionDef[] {
    return Array.from(actions.values());
  }

  function get(id: string): ActionDef | undefined {
    return actions.get(id);
  }

  async function run(id: string): Promise<boolean> {
    const def = actions.get(id);
    if (!def) return false;
    if (def.when && !def.when()) return false;
    await def.run();
    return true;
  }

  function applyKeymap(
    entries: readonly ActionTableEntry[],
    overrides: Record<string, string> | undefined,
    platform: UIPlatform,
  ): KeymapResolution {
    const res = resolveActionKeymap(entries, overrides, platform);
    activeConflicts = res.conflicts;
    for (const entry of entries) {
      const def = actions.get(entry.id);
      const b = res.bindings[entry.id];
      if (!def || !b) continue;
      def.shortcut = b.shortcut;
      def.accelerator = b.accelerator;
      def.overridden = b.overridden;
      def.unbound = b.unbound;
      def.defaultAccelerator = entry.defaultShortcut;
      def.scope = entry.scope;
      def.inShortcuts = entry.inShortcuts;
      def.requiresDesktopHost = entry.requiresDesktopHost;
      def.aliases = (entry.aliases ?? [])
        .map((a) => parseAccelerator(a, platform))
        .filter((s): s is ShortcutSpec => Boolean(s));
    }
    return res;
  }

  function conflicts(): KeymapConflict[] {
    return activeConflicts;
  }

  function handleKeyDown(
    e: KeyboardEvent,
    platform: UIPlatform,
    hasOpenOverlay: boolean,
  ): boolean {
    if (e.isComposing || e.keyCode === 229) return false;
    const interactive = isInteractiveTarget(e.target);

    for (const def of actions.values()) {
      const specs = [def.shortcut, ...(def.aliases ?? [])].filter(
        (s): s is ShortcutSpec => Boolean(s),
      );
      if (specs.length === 0) continue;

      const matchedSpec = specs.find((spec) => matchesShortcut(e, spec, platform));
      if (!matchedSpec) continue;

      if (def.scope === "library" && isEditableTarget(e.target)) {
        continue;
      }
      // Single-key / non-mod shortcuts never hijack typing or focused buttons/links.
      const isGlobalMod = Boolean(matchedSpec.mod || matchedSpec.meta || matchedSpec.ctrl);
      if (interactive && !isGlobalMod && matchedSpec.key !== "Escape") {
        continue;
      }
      if (hasOpenOverlay && def.id !== "palette.toggle" && matchedSpec.key !== "Escape") {
        continue;
      }
      if (def.when && !def.when()) {
        continue;
      }
      e.preventDefault();
      void def.run();
      return true;
    }
    return false;
  }

  return { register, list, get, run, applyKeymap, conflicts, handleKeyDown };
}
