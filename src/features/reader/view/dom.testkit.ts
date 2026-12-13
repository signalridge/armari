import { nothing, type TemplateResult } from "lit-html";
import { patchProperties } from "../../../testGlobals";

export class FakeEvent {
  type: string;
  bubbles: boolean;
  cancelable: boolean;
  defaultPrevented = false;
  propagationStopped = false;
  target: FakeNode | null = null;
  currentTarget: FakeNode | null = null;

  constructor(type: string, init?: { bubbles?: boolean; cancelable?: boolean }) {
    this.type = type;
    this.bubbles = init?.bubbles ?? true;
    this.cancelable = init?.cancelable ?? true;
  }

  preventDefault(): void {
    if (this.cancelable) this.defaultPrevented = true;
  }

  stopPropagation(): void {
    this.propagationStopped = true;
  }
}

export class FakeKeyboardEvent extends FakeEvent {
  key: string;
  shiftKey: boolean;
  ctrlKey: boolean;
  metaKey: boolean;
  altKey: boolean;

  constructor(
    type: string,
    init?: {
      key?: string;
      shiftKey?: boolean;
      ctrlKey?: boolean;
      metaKey?: boolean;
      altKey?: boolean;
      bubbles?: boolean;
      cancelable?: boolean;
    },
  ) {
    super(type, init);
    this.key = init?.key ?? "";
    this.shiftKey = Boolean(init?.shiftKey);
    this.ctrlKey = Boolean(init?.ctrlKey);
    this.metaKey = Boolean(init?.metaKey);
    this.altKey = Boolean(init?.altKey);
  }
}

export class FakeNode {
  nodeType: number;
  parentNode: FakeNode | null = null;
  childNodes: FakeNode[] = [];
  private listeners = new Map<string, Array<(ev: FakeEvent) => void>>();

  constructor(nodeType: number) {
    this.nodeType = nodeType;
  }

  appendChild<T extends FakeNode>(child: T): T {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }

  removeChild<T extends FakeNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }

  contains(other: FakeNode | null): boolean {
    let cur: FakeNode | null = other;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }

  addEventListener(type: string, fn: (ev: FakeEvent) => void): void {
    const list = this.listeners.get(type) ?? [];
    list.push(fn);
    this.listeners.set(type, list);
  }

  removeEventListener(type: string, fn: (ev: FakeEvent) => void): void {
    const list = this.listeners.get(type);
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }

  dispatchEvent(ev: FakeEvent): boolean {
    if (!ev.target) ev.target = this;
    let cur: FakeNode | null = this;
    while (cur) {
      ev.currentTarget = cur;
      const list = cur.listeners.get(ev.type);
      if (list) {
        for (const fn of [...list]) fn(ev);
      }
      if (!ev.bubbles || ev.propagationStopped) break;
      cur = cur.parentNode;
    }
    return !ev.defaultPrevented;
  }
}

export class FakeElement extends FakeNode {
  tagName: string;
  attrs = new Map<string, string>();
  disabled = false;
  _value = "";
  focused = false;
  private docRef: FakeDocument;

  constructor(tagName: string, docRef: FakeDocument) {
    super(1);
    this.tagName = tagName.toUpperCase();
    this.docRef = docRef;
  }

  get value(): string {
    return this._value;
  }
  set value(v: string) {
    this._value = v;
  }

  setAttribute(name: string, val: string): void {
    this.attrs.set(name, String(val));
    if (name === "disabled") this.disabled = true;
  }

  removeAttribute(name: string): void {
    this.attrs.delete(name);
    if (name === "disabled") this.disabled = false;
  }

  getAttribute(name: string): string | null {
    return this.attrs.get(name) ?? null;
  }

  hasAttribute(name: string): boolean {
    return this.attrs.has(name);
  }

  focus(): void {
    this.focused = true;
    this.docRef.activeElement = this;
  }

  querySelectorAll(selector: string): FakeElement[] {
    const wantTags = selector.split(",").map((s) => s.trim().toLowerCase());
    const out: FakeElement[] = [];
    const walk = (n: FakeNode) => {
      for (const ch of n.childNodes) {
        if (ch instanceof FakeElement) {
          const tag = ch.tagName.toLowerCase();
          const matched = wantTags.some((w) => {
            if (w.startsWith("a[")) return tag === "a" && ch.hasAttribute("href");
            if (w.startsWith("[tabindex]")) {
              const ti = ch.getAttribute("tabindex");
              return ti !== null && ti !== "-1";
            }
            return tag === w;
          });
          if (matched) out.push(ch);
        }
        walk(ch);
      }
    };
    walk(this);
    return out;
  }
}

export class FakeDocument extends FakeNode {
  documentElement!: FakeElement;
  body!: FakeElement;
  activeElement: FakeElement | null = null;

  constructor() {
    super(9);
    this.reset();
  }

  reset(): void {
    this.childNodes = [];
    this.documentElement = new FakeElement("html", this);
    this.body = new FakeElement("body", this);
    this.documentElement.appendChild(this.body);
    this.activeElement = this.body;
  }

  createElement(tag: string): FakeElement {
    return new FakeElement(tag, this);
  }
}

export function installFakeDom(): { document: FakeDocument; cleanup: () => void } {
  const doc = new FakeDocument();
  const winListeners = new Map<string, Array<(ev: FakeEvent) => void>>();
  const storageMap = new Map<string, string>();

  const fakeWin = {
    document: doc,
    devicePixelRatio: 1,
    addEventListener(type: string, fn: (ev: FakeEvent) => void) {
      const list = winListeners.get(type) ?? [];
      list.push(fn);
      winListeners.set(type, list);
    },
    removeEventListener(type: string, fn: (ev: FakeEvent) => void) {
      const list = winListeners.get(type);
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
    dispatchEvent(ev: FakeEvent) {
      for (const fn of [...(winListeners.get(ev.type) ?? [])]) {
        fn(ev);
      }
      return !ev.defaultPrevented;
    },
    getSelection() {
      return null;
    },
    location: { hash: "#/library" },
  };

  const restoreGlobals = patchProperties(globalThis, {
    document: doc,
    window: fakeWin,
    HTMLElement: FakeElement,
    localStorage: {
      getItem: (k: string) => storageMap.get(k) ?? null,
      setItem: (k: string, v: string) => {
        storageMap.set(k, v);
      },
      removeItem: (k: string) => {
        storageMap.delete(k);
      },
      clear: () => {
        storageMap.clear();
      },
    },
  });

  return {
    document: doc,
    cleanup() {
      restoreGlobals();
    },
  };
}

export interface FlattenedTemplate {
  markup: string;
  values: unknown[];
}

function isTemplateResult(val: unknown): val is TemplateResult {
  return Boolean(val && typeof val === "object" && "strings" in val && "values" in val);
}

/**
 * Recursively collects raw markup + bound expression values from a lit-html `TemplateResult`
 * so unit tests can inspect rendered attributes, text, and handlers without a full HTML parser.
 */
export function flattenTemplate(input: unknown): FlattenedTemplate {
  let markup = "";
  const values: unknown[] = [];

  const visit = (v: unknown) => {
    if (v === nothing || v === null || v === undefined || v === false) return;
    if (Array.isArray(v)) {
      for (const item of v) visit(item);
      return;
    }
    if (isTemplateResult(v)) {
      const strings = v.strings;
      for (let i = 0; i < strings.length; i += 1) {
        markup += strings[i]!;
        if (i < v.values.length) {
          const inner = v.values[i];
          if (isTemplateResult(inner) || Array.isArray(inner)) {
            visit(inner);
          } else {
            values.push(inner);
            markup += typeof inner === "string" || typeof inner === "number" ? String(inner) : "";
          }
        }
      }
      return;
    }
    markup += String(v);
  };

  visit(input);
  return { markup, values };
}

export async function flushMicrotasks(rounds = 8): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve();
  }
}
