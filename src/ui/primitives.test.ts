import { describe, expect, test } from "bun:test";
import { html, nothing, type TemplateResult } from "lit-html";
import { patchProperties } from "../testGlobals";
import { formatRoute, parseRoute } from "../shell/router";
import {
  badge,
  button,
  card,
  closeDialogWithRestore,
  closeDrawerWithRestore,
  computeToolbarLayout,
  computeToolbarOverflow,
  countBadge,
  createFocusRestorer,
  dialog,
  drawer,
  emptyState,
  fieldGrid,
  fieldRow,
  formatMiddleEllipsis,
  getFocusableElements,
  handleListKeyDown,
  skeletonList,
  handleSegmentedKeyDown,
  handleTabsKeyDown,
  icon,
  iconButton,
  isImeComposing,
  keycap,
  list,
  listItem,
  menuPopover,
  navItem,
  navList,
  propertyList,
  section,
  segmentedControl,
  select,
  tabs,
  tag,
  textInput,
  toggle,
  toolbar,
  trapFocusWithin,
  truncate,
} from "./index";
import { matchesShortcut, parseAccelerator } from "./keyboard";
import { renderGalleryView } from "./gallery/GalleryView";

/** Flattens a lit-html TemplateResult tree to a deterministic HTML string for render assertions. */
function renderToHtml(node: unknown): string {
  if (node == null || node === nothing || typeof node === "symbol") return "";
  if (typeof node === "string" || typeof node === "number" || typeof node === "boolean") {
    return String(node);
  }
  if (Array.isArray(node)) return node.map(renderToHtml).join("");
  if (typeof node === "object") {
    const tpl = node as Partial<TemplateResult> & {
      strings?: readonly string[];
      values?: unknown[];
      _$litDirective$?: new (part: unknown) => { render: (...args: unknown[]) => unknown };
    };
    if (typeof tpl._$litDirective$ === "function" && Array.isArray(tpl.values)) {
      const instance = new tpl._$litDirective$({});
      return renderToHtml(instance.render(...tpl.values));
    }
    if (Array.isArray(tpl.strings)) {
      let out = "";
      for (let i = 0; i < tpl.strings.length; i++) {
        out += tpl.strings[i] ?? "";
        if (tpl.values && i < tpl.values.length) {
          out += renderToHtml(tpl.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

/** Collects all event listener functions embedded in a lit-html TemplateResult tree. */
function collectHandlers(node: unknown, out: Array<(...args: unknown[]) => unknown> = []): Array<(...args: unknown[]) => unknown> {
  if (!node || typeof node !== "object") return out;
  if (Array.isArray(node)) {
    for (const item of node) collectHandlers(item, out);
    return out;
  }
  const tpl = node as { values?: unknown[] };
  if (Array.isArray(tpl.values)) {
    for (const v of tpl.values) {
      if (typeof v === "function") {
        out.push(v as (...args: unknown[]) => unknown);
      } else {
        collectHandlers(v, out);
      }
    }
  }
  return out;
}

const LONG_ARXIV_TITLE =
  "Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks with Cross-Document Citation Grounding (arXiv:2005.11401)";
const LONG_GERMAN_WORD = "Wissenschaftsdatenbank-Synchronisationskonfigurationseinstellungen";
const LONG_CJK_TEXT =
  "面向本地优先学术文献管理系统的混合全文与稠密向量检索框架及逐句坐标溯源评测基准";

describe("UI Kit primitives render, a11y, truncation, and keyboard behavior", () => {
  test("Truncate renders single-line and multi-line clamps with full-text title tooltip", () => {
    const oneLine = renderToHtml(truncate({ text: LONG_ARXIV_TITLE }));
    expect(oneLine).toContain("ui-truncate-1");
    expect(oneLine).toContain(`title=${LONG_ARXIV_TITLE}`);
    expect(oneLine).toContain(LONG_ARXIV_TITLE);

    const twoLine = renderToHtml(truncate({ text: LONG_CJK_TEXT, lines: 2, as: "p" }));
    expect(twoLine).toContain("<p ");
    expect(twoLine).toContain("ui-truncate-2");
    expect(twoLine).toContain(`title=${LONG_CJK_TEXT}`);

    const threeLine = renderToHtml(truncate({ text: LONG_GERMAN_WORD, lines: 3, as: "div", mono: true }));
    expect(threeLine).toContain("<div ");
    expect(threeLine).toContain("ui-truncate-3");
    expect(threeLine).toContain("mono");
    expect(threeLine).toContain(`title=${LONG_GERMAN_WORD}`);

    // Middle ellipsis preserves both head and tail without RTL BiDi hacks (P23).
    const fullPath = "/Users/researcher/Documents/armari/libraries/default/2020/lewis2020retrieval/main.pdf";
    const midText = formatMiddleEllipsis(fullPath, 28);
    expect(midText.length).toBeLessThanOrEqual(28);
    expect(midText).toContain("…");
    expect(midText.endsWith("main.pdf")).toBe(true);
    const midHtml = renderToHtml(truncate({ text: fullPath, mode: "middle", maxChars: 28, mono: true }));
    expect(midHtml).toContain(midText);
    expect(midHtml).toContain(`title=${fullPath}`);
  });

  test("List and ListItem render slots, fixed unread gutter, truncation tooltips, and keyboard nav", () => {
    const tpl = list({
      ariaLabel: "Library papers",
      density: "comfortable",
      divided: true,
      activeId: "p1",
      navItems: [
        { id: "p1" },
        { id: "p2", disabled: true },
        { id: "p3" },
      ],
      onNavigate: () => {},
      items: [
        listItem({
          id: "p1",
          title: LONG_ARXIV_TITLE,
          subtitle: LONG_CJK_TEXT,
          showGutter: true,
          unread: true,
          unreadLabel: "Unread",
          leading: icon("file-text", 14),
          trailing: countBadge({ count: 3 }),
          selected: true,
        }),
        listItem({
          id: "p2",
          title: LONG_GERMAN_WORD,
          showGutter: true,
          unread: false,
          disabled: true,
        }),
      ],
    });
    const out = renderToHtml(tpl);
    expect(out).toContain("role=listbox");
    expect(out).toContain("ui-list-comfortable");
    // Roving tabindex: no dual aria-activedescendant + tabindex="0" conflict.
    expect(out).not.toContain("aria-activedescendant=");
    expect(out).toContain("role=option");
    expect(out).toContain("aria-selected=true");
    expect(out).toContain("ui-list-gutter");
    expect(out).toContain("ui-list-unread-dot");
    expect(out).toContain("role=img");
    expect(out).toContain(`title=${LONG_ARXIV_TITLE}`);
    expect(out).toContain(`title=${LONG_CJK_TEXT}`);
    expect(out).toContain(`title=${LONG_GERMAN_WORD}`);
    expect(out).toContain("aria-disabled=true");

    // Keyboard navigation skips disabled items, moves DOM focus, and supports ArrowDown, ArrowUp, Home, End, Enter.
    const navigated: string[] = [];
    const activated: string[] = [];
    const focusedRows: string[] = [];
    const navItems = [{ id: "p1" }, { id: "p2", disabled: true }, { id: "p3" }];
    const mockRows = [
      { getAttribute: (k: string) => (k === "data-item-id" ? "p1" : null), focus: () => focusedRows.push("p1") },
      { getAttribute: (k: string) => (k === "data-item-id" ? "p2" : k === "aria-disabled" ? "true" : null), focus: () => focusedRows.push("p2") },
      { getAttribute: (k: string) => (k === "data-item-id" ? "p3" : null), focus: () => focusedRows.push("p3") },
    ];
    const mockListEl = { querySelectorAll: () => mockRows } as unknown as HTMLElement;
    const makeKey = (key: string) =>
      ({ key, isComposing: false, currentTarget: mockListEl, preventDefault: () => {} }) as unknown as KeyboardEvent;

    expect(
      handleListKeyDown(makeKey("ArrowDown"), {
        items: navItems,
        activeId: "p1",
        onNavigate: (id) => navigated.push(id),
      }),
    ).toBe(true);
    expect(navigated).toEqual(["p3"]);
    expect(focusedRows).toEqual(["p3"]);

    expect(
      handleListKeyDown(makeKey("Home"), {
        items: navItems,
        activeId: "p3",
        onNavigate: (id) => navigated.push(id),
      }),
    ).toBe(true);
    expect(navigated).toEqual(["p3", "p1"]);
    expect(focusedRows).toEqual(["p3", "p1"]);

    expect(
      handleListKeyDown(makeKey("End"), {
        items: navItems,
        activeId: "p1",
        onNavigate: (id) => navigated.push(id),
      }),
    ).toBe(true);
    expect(navigated).toEqual(["p3", "p1", "p3"]);
    expect(focusedRows).toEqual(["p3", "p1", "p3"]);

    expect(
      handleListKeyDown(makeKey("Enter"), {
        items: navItems,
        activeId: "p3",
        onNavigate: () => {},
        onActivate: (id) => activated.push(id),
      }),
    ).toBe(true);
    expect(activated).toEqual(["p3"]);
  });

  test("NavList and NavItem render full-width vertical primary nav for DE/JA, hide zero counts, and expose tooltips", () => {
    const out = renderToHtml(
      navList({
        ariaLabel: "Primary navigation",
        variant: "primary",
        heading: "Arbeitsbereiche",
        items: [
          navItem({ id: "lib", label: "Bibliothek", iconName: "library", active: true, count: 0 }),
          navItem({ id: "sub", label: "Abonnements", iconName: "rss", unreadDot: true, unreadLabel: "Ungelesen", count: 5, countTone: "unread" }),
          navItem({ id: "ja-sub", label: "サブスクリプション", iconName: "rss", indent: 1 }),
          navItem({ id: "long", label: LONG_GERMAN_WORD, iconName: "folder", count: 0 }),
        ],
      }),
    );
    expect(out).toContain("ui-nav-primary");
    expect(out).toContain("aria-current=page");
    expect(out).toContain("title=Abonnements");
    expect(out).toContain("title=サブスクリプション");
    expect(out).toContain(`title=${LONG_GERMAN_WORD}`);
    expect(out).toContain("ui-nav-dot");
    expect(out).toContain("ui-nav-indent-1");
    expect(out).toContain(">5<");
    // Zero counts are hidden automatically on nav items (E1 / DE3).
    expect(out).not.toContain(">0<");
  });

  test("PropertyList and FieldRow render top-aligned semantic <dl> rows with counts and wrapping values", () => {
    const out = renderToHtml(
      propertyList({
        ariaLabel: "Metadata",
        divided: true,
        rows: [
          fieldRow({
            label: "Anhänge",
            labelIcon: "file-text",
            labelCount: 2,
            value: "/Users/researcher/armari/2020/lewis2020retrieval/main.pdf",
            mono: true,
            description: "SHA-256 verified",
          }),
          fieldRow({
            label: "添付ファイル",
            labelCount: 0,
            value: LONG_CJK_TEXT,
          }),
        ],
      }),
    );
    expect(out).toContain("<dl");
    expect(out).toContain("ui-prop-list");
    expect(out).toContain('data-ui="field-row"');
    expect(out).toContain('class="ui-field-label is-wrap"');
    expect(out).toContain("title=Anhänge");
    expect(out).toContain('data-ui="count-badge"');
    expect(out).toContain(">2<");
    expect(out).toContain("title=添付ファイル");
    // Zero labelCount is hidden automatically.
    expect(out).not.toContain(">0<");
    expect(fieldGrid).toBe(propertyList);
  });

  test("Section and Card render headings, actions, tones, and divided rows", () => {
    const out = renderToHtml(
      section({
        id: "sec-privacy",
        title: "Outbound Privacy",
        subtitle: "Controls external metadata enrichment.",
        actions: button({ label: "Reload", size: "sm" }),
        children: card({
          tone: "chrome",
          divided: true,
          header: html`<span>Header</span>`,
          footer: html`<span>Footer</span>`,
          children: html`<div>Row A</div><div>Row B</div>`,
        }),
      }),
    );
    expect(out).toContain("aria-labelledby=sec-privacy-heading");
    expect(out).toContain("id=sec-privacy-heading");
    expect(out).toContain("ui-card-chrome");
    expect(out).toContain("is-divided");
    expect(out).toContain("ui-card-header");
    expect(out).toContain("ui-card-footer");
  });

  test("Toolbar partitions overflow items cleanly and renders overflow menu without horizontal scroll", () => {
    const items = [
      { id: "a", label: "Alpha", iconName: "copy" as const, priority: 1, dividerBefore: true, onSelect: () => {} },
      { id: "b", label: "Beta", iconName: "quote" as const, priority: 3, onSelect: () => {} },
      { id: "c", label: "Gamma", iconName: "sparkles" as const, priority: 2, dividerBefore: true, onSelect: () => {} },
      { id: "d", label: "Delta", iconName: "trash-2" as const, priority: 0, active: true, danger: true, onSelect: () => {} },
    ];
    const part = computeToolbarOverflow(items, 2);
    expect(part.visible.map((i) => i.id)).toEqual(["b", "c"]);
    expect(part.overflow.map((i) => i.id)).toEqual(["a", "d"]);

    // 3-stage deterministic layout solver with hysteresis & divider width accounting.
    const fullWidths = [90, 90, 90, 90];
    expect(computeToolbarLayout(items, { availableWidth: 420, itemWidths: fullWidths }).stage).toBe(0);
    const stage1 = computeToolbarLayout(items, { availableWidth: 200, itemWidths: fullWidths });
    expect(stage1.stage).toBe(1);
    expect(stage1.compact).toBe(true);
    expect(stage1.overflow).toHaveLength(0);
    const stage2 = computeToolbarLayout(items, { availableWidth: 110, itemWidths: fullWidths });
    expect(stage2.stage).toBe(2);
    expect(stage2.overflow.length).toBeGreaterThan(0);

    // Responsive auto-layout mode (no maxVisible passed) still renders cleanly via AsyncDirective.
    const autoOut = renderToHtml(
      toolbar({
        ariaLabel: "Auto toolbar",
        overflowLabel: "More",
        items,
      }),
    );
    expect(autoOut).toContain('role="toolbar"');
    expect(autoOut).toContain("Alpha");
    expect(autoOut).toContain("Delta");

    const out = renderToHtml(
      toolbar({
        ariaLabel: "Paper actions",
        overflowLabel: "More actions",
        items,
        maxVisible: 2,
        compact: true,
        overflowOpen: true,
      }),
    );
    expect(out).toContain('role="toolbar"');
    expect(out).toContain("aria-label=More actions");
    expect(out).toContain("ui-toolbar-divider");
    expect(out).toContain("ui-toolbar-overflow-dot");
    expect(out).toContain('role="menu"');
    expect(out).toContain('popover="manual"');
    expect(out).toContain("Alpha");
    expect(out).toContain("Delta");
    expect(out).toContain("is-danger");
  });

  test("Button, BareButton, IconButton, SegmentedControl, Toggle, Select, TextInput, and SearchField render states and a11y roles", () => {
    const btnOut = renderToHtml(
      button({ label: "Read", variant: "primary", size: "lg", loading: true, iconName: "book-open" }),
    );
    expect(btnOut).toContain("ui-btn-lg");
    expect(btnOut).toContain("ui-btn-primary");
    expect(btnOut).not.toMatch(/(?<![-\w])btn-primary(?![-\w])/);
    expect(btnOut).not.toMatch(/class="btn\s/);
    expect(btnOut).toContain("aria-busy=true");
    expect(btnOut).toContain("ui-spinner");

    const xsBtnOut = renderToHtml(button({ label: "XS", variant: "secondary", size: "xs" }));
    expect(xsBtnOut).toContain("ui-btn-xs");

    // `selected` makes the button a toggle: it is exposed through aria-pressed, never left implicit.
    const toggleOn = renderToHtml(button({ label: "On", variant: "ghost", selected: true }));
    expect(toggleOn).toContain("is-selected");
    expect(toggleOn).toContain("aria-pressed=true");
    const toggleOff = renderToHtml(button({ label: "Off", variant: "ghost", selected: false }));
    expect(toggleOff).not.toContain("is-selected");
    expect(toggleOff).toContain("aria-pressed=false");
    // Without `selected` the attribute renders empty (the template shim prints `nothing` as a blank value).
    expect(xsBtnOut).toMatch(/aria-pressed=\s/);

    const icBtnOut = renderToHtml(
      iconButton({ iconName: "x", ariaLabel: "Close panel", size: "md", variant: "secondary" }),
    );
    expect(icBtnOut).toContain("ui-icon-btn-md");
    expect(icBtnOut).toContain("ui-icon-btn-secondary");
    expect(icBtnOut).not.toMatch(/class="icon-btn\s/);
    expect(icBtnOut).toContain("title=Close panel");

    const segOut = renderToHtml(
      segmentedControl({
        ariaLabel: "View",
        value: "table",
        options: [
          { value: "list", label: "List", iconName: "list" },
          { value: "table", label: "Table", iconName: "table" },
        ],
        onChange: () => {},
      }),
    );
    expect(segOut).toContain('role="radiogroup"');
    expect(segOut).toContain('role="radio"');
    expect(segOut).toContain("aria-checked=true");
    expect(segOut).not.toMatch(/class="seg\s/);

    // SegmentedControl arrow/Home/End keys move DOM focus to the target enabled radio.
    const segFocused: string[] = [];
    const segChanged: string[] = [];
    const segRadios = [
      { hasAttribute: () => false, getAttribute: (k: string) => (k === "data-seg-value" ? "list" : null), focus: () => segFocused.push("list") },
      { hasAttribute: () => false, getAttribute: (k: string) => (k === "data-seg-value" ? "table" : null), focus: () => segFocused.push("table") },
    ];
    const segGroup = { querySelectorAll: () => segRadios } as unknown as HTMLElement;
    expect(
      handleSegmentedKeyDown(
        { key: "ArrowRight", isComposing: false, currentTarget: segGroup, preventDefault: () => {} } as unknown as KeyboardEvent,
        [{ value: "list" }, { value: "disabled", disabled: true }, { value: "table" }],
        "list",
        (v) => segChanged.push(v),
      ),
    ).toBe(true);
    expect(segChanged).toEqual(["table"]);
    expect(segFocused).toEqual(["table"]);

    const togOut = renderToHtml(
      toggle({
        checked: false,
        ariaLabel: "Pause on battery",
        label: "Pause on battery",
        description: "Save power when unplugged.",
        onToggle: () => {},
      }),
    );
    expect(togOut).toContain('role="switch"');
    expect(togOut).toContain("aria-checked=false");
    expect(togOut).toContain("ui-toggle");

    const selOut = renderToHtml(
      select({
        ariaLabel: "Language",
        size: "lg",
        value: "de",
        error: "Required",
        options: [
          { value: "en", label: "English" },
          { value: "de", label: "Deutsch" },
        ],
      }),
    );
    expect(selOut).toContain("ui-control-lg");
    expect(selOut).toContain("aria-invalid=true");
    expect(selOut).toContain("Deutsch");

    const inpOut = renderToHtml(textInput({ value: "2025", ariaLabel: "Year", size: "sm", error: "Bad" }));
    expect(inpOut).toContain("ui-control-sm");
    expect(inpOut).toContain("aria-invalid=true");

    // IME keyCode 229 (macOS WKWebView post-compositionend Escape) and QWERTZ / Kana shortcut matching (P32 / P60).
    expect(isImeComposing({ isComposing: false, keyCode: 229 })).toBe(true);
    expect(isImeComposing({ isComposing: false, keyCode: 27 })).toBe(false);
    const modZ = parseAccelerator("Mod+Z", "mac")!;
    expect(
      matchesShortcut(
        { key: "z", code: "KeyY", metaKey: true, ctrlKey: false, altKey: false, shiftKey: false } as KeyboardEvent,
        modZ,
        "mac",
      ),
    ).toBe(true);
    expect(
      matchesShortcut(
        { key: "つ", code: "KeyZ", metaKey: true, ctrlKey: false, altKey: false, shiftKey: false } as KeyboardEvent,
        modZ,
        "mac",
      ),
    ).toBe(true);
  });

  test("Badge, CountBadge (hides zero), Tag/Chip, Keycap, and EmptyState render properly", () => {
    // Danger badge includes circle-x path automatically; truncated badge sets title tooltip.
    const dangerBadge = renderToHtml(badge({ label: LONG_GERMAN_WORD, tone: "danger", truncate: true }));
    expect(dangerBadge).toContain("ui-badge-danger");
    expect(dangerBadge).toContain("ui-badge-truncate");
    expect(dangerBadge).toContain(`title=${LONG_GERMAN_WORD}`);
    expect(dangerBadge).toContain("<svg");

    // CountBadge hides zero by default and caps max.
    expect(countBadge({ count: 0 })).toBe(nothing);
    expect(countBadge({ count: -3 })).toBe(nothing);
    expect(renderToHtml(countBadge({ count: 0, showZero: true }))).toContain(">0<");
    expect(renderToHtml(countBadge({ count: 150, max: 99 }))).toContain(">99+<");

    const tagOut = renderToHtml(
      tag({
        label: LONG_GERMAN_WORD,
        colorIndex: 2,
        removable: true,
        removeLabel: "Remove tag",
      }),
    );
    expect(tagOut).toContain("ui-tag-dot-2");
    expect(tagOut).toContain(`title=${LONG_GERMAN_WORD}`);
    expect(tagOut).toContain("aria-label=Remove tag");

    const kcapOut = renderToHtml(keycap({ keys: ["⌘", "⇧", "P"] }));
    expect(kcapOut).toContain("<kbd class=\"ui-keycap\">⌘</kbd>");
    expect(kcapOut).toContain("<kbd class=\"ui-keycap\">P</kbd>");

    const emptyOut = renderToHtml(
      emptyState({
        iconName: "library",
        title: "No papers",
        description: "Import a PDF to begin.",
        tone: "error",
        compact: true,
        hint: "Press ⌘I",
      }),
    );
    expect(emptyOut).toContain("role=alert");
    expect(emptyOut).toContain("ui-empty");
    expect(emptyOut).not.toContain("empty-stage");
    expect(emptyOut).toContain("is-compact");
    expect(emptyOut).toContain("Press ⌘I");
  });

  test("Tabs render ARIA tablist/tab, hide zero counts, and support arrow/Home/End keys", () => {
    const tabItems = [
      { id: "a", label: "Overview", count: 0 },
      { id: "b", label: "Card", count: 5 },
      { id: "c", label: "Disabled", disabled: true },
      { id: "d", label: "Notes" },
    ];
    const out = renderToHtml(
      tabs({
        ariaLabel: "Paper sections",
        activeId: "a",
        items: tabItems,
        onChange: () => {},
      }),
    );
    expect(out).toContain('role="tablist"');
    expect(out).toContain('role="tab"');
    expect(out).toContain("aria-selected=true");
    expect(out).toContain("data-label=Overview");
    expect(out).toContain(">5<");
    expect(out).not.toContain(">0<");

    // Tabs Arrow/Home/End move DOM focus to the target enabled tab button.
    const picked: string[] = [];
    const focusedTabs: string[] = [];
    const mockTabButtons = [
      { hasAttribute: () => false, getAttribute: (k: string) => (k === "data-tab-id" ? "a" : null), focus: () => focusedTabs.push("a") },
      { hasAttribute: () => false, getAttribute: (k: string) => (k === "data-tab-id" ? "b" : null), focus: () => focusedTabs.push("b") },
      { hasAttribute: (k: string) => k === "disabled", getAttribute: (k: string) => (k === "data-tab-id" ? "c" : null), focus: () => focusedTabs.push("c") },
      { hasAttribute: () => false, getAttribute: (k: string) => (k === "data-tab-id" ? "d" : null), focus: () => focusedTabs.push("d") },
    ];
    const mockTablist = { querySelectorAll: () => mockTabButtons } as unknown as HTMLElement;
    const key = (k: string) =>
      ({ key: k, isComposing: false, currentTarget: mockTablist, preventDefault: () => {} }) as unknown as KeyboardEvent;
    expect(handleTabsKeyDown(key("ArrowRight"), tabItems, "a", (id) => picked.push(id))).toBe(true);
    expect(handleTabsKeyDown(key("ArrowRight"), tabItems, "b", (id) => picked.push(id))).toBe(true);
    expect(handleTabsKeyDown(key("End"), tabItems, "a", (id) => picked.push(id))).toBe(true);
    expect(handleTabsKeyDown(key("Home"), tabItems, "d", (id) => picked.push(id))).toBe(true);
    expect(picked).toEqual(["b", "d", "d", "a"]);
    expect(focusedTabs).toEqual(["b", "d", "d", "a"]);
  });

  test("Drawer and Dialog render close button, Esc handler, focus trap, and focus restore", () => {
    expect(
      drawer({ open: false, title: "Hidden", closeLabel: "Close", content: html``, onClose: () => {} }),
    ).toBe(nothing);

    let closedDrawer = 0;
    let triggerFocused = 0;
    const mockTrigger = { focus: () => { triggerFocused += 1; } } as unknown as HTMLElement;
    const restorer = createFocusRestorer();
    // Simulate capture & restore using a minimal document stub.
    const restoreDrawerGlobals = patchProperties(globalThis, {
      document: {
        activeElement: mockTrigger,
        contains: (el: unknown) => el === mockTrigger,
      },
    });
    try {
      // Make instanceof HTMLElement pass by testing restore directly via mock HTMLElement when present.
      const restoreHTMLEl = patchProperties(globalThis, { HTMLElement: Object });
      try {
        restorer.capture();
      } finally {
        restoreHTMLEl();
      }

      const drw = drawer({
        open: true,
        id: "detail-drawer",
        title: "Detail Drawer",
        closeLabel: "Close detail drawer",
        focusRestorer: restorer,
        content: html`<p>Body</p>`,
        onClose: () => {
          closedDrawer += 1;
        },
      });
      const drwOut = renderToHtml(drw);
      expect(drwOut).toContain('role="dialog"');
      expect(drwOut).toContain('aria-modal="true"');
      expect(drwOut).toContain("aria-label=Close detail drawer");
      expect(drwOut).toContain("ui-drawer-close");

      // Trigger Escape keydown handler inside Drawer (with distinct target/currentTarget so scrim click does not match).
      const handlers = collectHandlers(drw);
      // handlers[0] = scrim @click, handlers[1] = aside @keydown, handlers[2] = close button @click
      handlers[1]!({
        key: "Escape",
        preventDefault: () => {},
        stopPropagation: () => {},
        currentTarget: null,
      });
      expect(closedDrawer).toBe(1);
      expect(triggerFocused).toBe(1);

      // Clicking the visible close button also invokes onClose.
      handlers[2]!({});
      expect(closedDrawer).toBe(2);
    } finally {
      restoreDrawerGlobals();
    }

    // Dialog render check + trapFocusWithin wrapping from last to first focusable.
    const dlgOut = renderToHtml(
      dialog({
        open: true,
        id: "confirm-dlg",
        title: "Merge Papers",
        description: "Single atomic transaction.",
        closeLabel: "Close dialog",
        size: "sm",
        content: html`<div>Preview</div>`,
        footer: button({ label: "Confirm", variant: "primary" }),
        onClose: () => {},
      }),
    );
    expect(dlgOut).toContain('role="dialog"');
    expect(dlgOut).toContain('aria-modal="true"');
    expect(dlgOut).toContain("ui-dialog-header-row");
    expect(dlgOut).toContain('data-dialog-close="true"');
    expect(dlgOut).toContain("aria-labelledby=confirm-dlg-title");
    expect(dlgOut).toContain("aria-describedby=confirm-dlg-desc");
    expect(dlgOut).toContain("aria-label=Close dialog");
    expect(dlgOut).not.toContain("ui-dialog-panel dialog-panel");

    // closeDialogWithRestore & closeDrawerWithRestore restore focus on footer button close.
    let helperClosed = 0;
    let helperFocused = 0;
    const helperTrigger = { focus: () => { helperFocused += 1; } } as unknown as HTMLElement;
    const helperRestorer = createFocusRestorer();
    const restoreHelperGlobals = patchProperties(globalThis, {
      document: {
        activeElement: helperTrigger,
        contains: (el: unknown) => el === helperTrigger,
      },
      HTMLElement: Object,
    });
    try {
      helperRestorer.capture();
      closeDialogWithRestore(() => { helperClosed += 1; }, helperRestorer);
      helperRestorer.capture();
      closeDrawerWithRestore(() => { helperClosed += 1; }, helperRestorer);
    } finally {
      restoreHelperGlobals();
    }
    expect(helperClosed).toBe(2);
    expect(helperFocused).toBe(2);

    // getFocusableElements rejects hidden elements where offsetParent === null && style.display === "".
    const visibleBtn = {
      id: "visible",
      hasAttribute: () => false,
      getAttribute: () => null,
      closest: () => null,
      style: { display: "" },
      offsetParent: {},
    } as unknown as HTMLElement;
    const cssHiddenBtn = {
      id: "css-hidden",
      hasAttribute: () => false,
      getAttribute: () => null,
      closest: () => null,
      style: { display: "" },
      offsetParent: null,
    } as unknown as HTMLElement;
    const hiddenAttrBtn = {
      id: "attr-hidden",
      hasAttribute: () => false,
      getAttribute: () => null,
      closest: (sel: string) => (sel.includes("[hidden]") ? {} : null),
      style: { display: "" },
      offsetParent: {},
    } as unknown as HTMLElement;
    const mockHeadlessBtn = {
      id: "headless-mock",
      hasAttribute: () => false,
      getAttribute: () => null,
      closest: () => null,
      style: { display: "" },
      offsetParent: undefined,
    } as unknown as HTMLElement;
    const fixedBtn = {
      id: "fixed-visible",
      hasAttribute: () => false,
      getAttribute: () => null,
      closest: () => null,
      style: { display: "" },
      offsetParent: null,
    } as unknown as HTMLElement;
    const restoreGCS = patchProperties(globalThis, {
      getComputedStyle: (el: { id?: string }) => ({
        position: el.id === "fixed-visible" ? "fixed" : "static",
        display: "block",
        visibility: "visible",
      }),
    });
    try {
      const focusable = getFocusableElements({
        querySelectorAll: () => [visibleBtn, cssHiddenBtn, hiddenAttrBtn, mockHeadlessBtn, fixedBtn],
      } as unknown as HTMLElement);
      expect(focusable.map((el) => el.id)).toEqual(["visible", "headless-mock", "fixed-visible"]);
    } finally {
      restoreGCS();
    }

    let firstFocused = 0;
    const firstBtn = {
      hasAttribute: () => false,
      getAttribute: () => null,
      offsetParent: {},
      focus: () => { firstFocused += 1; },
    } as unknown as HTMLElement;
    const lastBtn = {
      hasAttribute: () => false,
      getAttribute: () => null,
      offsetParent: {},
      focus: () => {},
    } as unknown as HTMLElement;
    const mockPanel = {
      querySelectorAll: () => [firstBtn, lastBtn],
      contains: () => true,
      focus: () => {},
    } as unknown as HTMLElement;
    const restoreDoc2 = patchProperties(globalThis, {
      document: { activeElement: lastBtn },
    });
    try {
      let prevented = false;
      trapFocusWithin(
        { key: "Tab", shiftKey: false, preventDefault: () => { prevented = true; } } as unknown as KeyboardEvent,
        mockPanel,
      );
      expect(prevented).toBe(true);
      expect(firstFocused).toBe(1);
    } finally {
      restoreDoc2();
    }

    // Menu popover Escape closes cleanly.
    let menuClosed = 0;
    const pop = menuPopover({
      open: true,
      ariaLabel: "Actions",
      items: [{ id: "1", label: "Copy", onSelect: () => {} }],
      onClose: () => { menuClosed += 1; },
    });
    expect(renderToHtml(pop)).toContain('role="menu"');
    const popHandlers = collectHandlers(pop);
    popHandlers[0]!({ key: "Escape", preventDefault: () => {}, stopPropagation: () => {} });
    expect(menuClosed).toBe(1);
    popHandlers[1]!({});
    expect(menuClosed).toBe(2);
  });

  test("Dev-only gallery route gates on dev mode and renders all primitive sections with CJK & German stress tests", () => {
    expect(parseRoute("#/ui-gallery", { dev: true })).toEqual({ name: "ui-gallery" });
    expect(parseRoute("#/ui-gallery", { dev: false })).toEqual({ name: "library" });
    expect(formatRoute({ name: "ui-gallery" })).toBe("#/ui-gallery");

    const out = renderToHtml(renderGalleryView(() => {}));
    expect(out).toContain("armari UI Kit Gallery");
    expect(out).toContain("DEV ONLY");
    expect(out).toContain("Primary Disabled");
    expect(out).toContain("Danger Disabled");
    expect(out).toContain("Auto-Measured 232px Toolbar");
    expect(out).toContain("arXiv:1706.03762");
    expect(out).toContain("arXiv:2005.11401");
    expect(out).toContain("Wissenschaftsdatenbank-Synchronisationskonfiguration");
    expect(out).toContain("添付ファイル");
    expect(out).toContain("混合检索");
    expect(out).toContain("gal-force-hover");
    expect(out).toContain("gal-force-focus");
  });

  test("modalOverlayLifecycle auto-captures focus, traps Tab, intercepts Escape in LIFO order, and restores focus", async () => {
    const { PartType } = await import("lit-html/async-directive.js");
    const { hasActiveModalOverlay, modalOverlayLifecycle } = await import("./overlay");

    interface MockNode {
      id: string;
      isConnected: boolean;
      style: { display: string };
      offsetParent: undefined;
      children: MockNode[];
      hasAttribute: (k: string) => boolean;
      getAttribute: (k: string) => string | null;
      closest: () => null;
      contains: (other: unknown) => boolean;
      querySelector: (sel: string) => MockNode | null;
      querySelectorAll: () => MockNode[];
      focus: () => void;
    }

    let activeEl: MockNode | null = null;
    const windowCaptureListeners = new Set<(e: KeyboardEvent) => void>();
    const makeNode = (id: string, attrs: Record<string, string> = {}): MockNode => {
      const children: MockNode[] = [];
      const node: MockNode = {
        id,
        isConnected: true,
        style: { display: "" },
        offsetParent: undefined,
        children,
        hasAttribute: (k: string) => k in attrs,
        getAttribute: (k: string) => attrs[k] ?? null,
        closest: () => null,
        contains: (other: unknown): boolean =>
          other === node || children.some((ch) => ch.contains(other)),
        querySelector: (sel: string): MockNode | null => {
          if (sel.includes("[data-dialog-focus]")) {
            return children.find((ch) => ch.hasAttribute("data-dialog-focus")) ?? null;
          }
          return null;
        },
        querySelectorAll: (): MockNode[] => children,
        focus: () => {
          activeEl = node;
        },
      };
      return node;
    };

    const openerBtn = makeNode("opener-btn");
    activeEl = openerBtn;

    const dlg1Panel = makeNode("dlg-1");
    const dlg1First = makeNode("dlg-1-close");
    const dlg1Primary = makeNode("dlg-1-primary", { "data-dialog-focus": "true" });
    dlg1Panel.children.push(dlg1First, dlg1Primary);

    const dlg2Panel = makeNode("dlg-2");
    const dlg2Close = makeNode("dlg-2-close");
    dlg2Panel.children.push(dlg2Close);

    const restoreGlobals = patchProperties(globalThis, {
      window: {
        addEventListener: (type: string, fn: (e: KeyboardEvent) => void, capture?: boolean) => {
          if (type === "keydown" && capture) windowCaptureListeners.add(fn);
        },
        removeEventListener: (type: string, fn: (e: KeyboardEvent) => void, capture?: boolean) => {
          if (type === "keydown" && capture) windowCaptureListeners.delete(fn);
        },
      },
      document: {
        get activeElement() {
          return activeEl;
        },
        contains: () => true,
      },
    });

    try {
      const closeOrder: string[] = [];
      const dirRes1 = modalOverlayLifecycle({ onClose: () => closeOrder.push("dlg-1") }) as unknown as {
        _$litDirective$: new (partInfo: { type: number }) => {
          update: (part: unknown, values: unknown[]) => unknown;
          disconnected: () => void;
          isConnected: boolean;
        };
        values: unknown[];
      };
      const inst1 = new dirRes1._$litDirective$({ type: PartType.ELEMENT });
      inst1.isConnected = true;
      inst1.update({ type: PartType.ELEMENT, element: dlg1Panel }, dirRes1.values);

      await Promise.resolve();
      expect(hasActiveModalOverlay()).toBe(true);
      expect((activeEl as { id: string }).id).toBe("dlg-1-primary");

      // Mount second stacked modal (e.g. confirm dialog over Reader/Settings).
      const dirRes2 = modalOverlayLifecycle({ onClose: () => closeOrder.push("dlg-2") }) as unknown as typeof dirRes1;
      const inst2 = new dirRes2._$litDirective$({ type: PartType.ELEMENT });
      inst2.isConnected = true;
      inst2.update({ type: PartType.ELEMENT, element: dlg2Panel }, dirRes2.values);
      await Promise.resolve();
      expect((activeEl as { id: string }).id).toBe("dlg-2-close");

      // Capture-phase Escape closes ONLY topmost modal (dlg-2) and stops propagation so route does not navigate!
      let stopped = false;
      let prevented = false;
      for (const fn of windowCaptureListeners) {
        fn({
          key: "Escape",
          preventDefault: () => { prevented = true; },
          stopPropagation: () => { stopped = true; },
        } as unknown as KeyboardEvent);
      }
      expect(closeOrder).toEqual(["dlg-2"]);
      expect(prevented).toBe(true);
      expect(stopped).toBe(true);

      // Disconnect dlg-2 -> focus restores to dlg-1-primary, and next Escape closes dlg-1.
      inst2.isConnected = false;
      inst2.disconnected();
      await Promise.resolve();
      expect((activeEl as { id: string }).id).toBe("dlg-1-primary");

      // Tab from last focusable in dlg-1 wraps to first focusable in dlg-1.
      for (const fn of windowCaptureListeners) {
        fn({
          key: "Tab",
          shiftKey: false,
          preventDefault: () => {},
          stopPropagation: () => {},
        } as unknown as KeyboardEvent);
      }
      expect((activeEl as { id: string }).id).toBe("dlg-1-close");

      for (const fn of windowCaptureListeners) {
        fn({
          key: "Escape",
          preventDefault: () => {},
          stopPropagation: () => {},
        } as unknown as KeyboardEvent);
      }
      expect(closeOrder).toEqual(["dlg-2", "dlg-1"]);

      inst1.isConnected = false;
      inst1.disconnected();
      await Promise.resolve();
      expect(hasActiveModalOverlay()).toBe(false);
      expect((activeEl as { id: string }).id).toBe("opener-btn");
      expect(windowCaptureListeners.size).toBe(0);
    } finally {
      restoreGlobals();
    }
  });

  test("select() synchronizes selectedness AFTER child <option> parts commit so dynamic Fit-Width options select on re-render", () => {
    // Standards-compliant HTMLOptionElement / HTMLSelectElement double implementing
    // HTML Living Standard dirtyness (setting select.value marks options dirty so
    // toggleAttribute('selected') no longer mutates selectedness; only .selected or
    // post-children select.value assignment updates selectedness).
    class StandardsOption {
      tagName = "OPTION";
      private attrs = new Map<string, string>();
      dirty = false;
      private _selectedness = false;
      get value(): string {
        return this.attrs.get("value") ?? "";
      }
      set value(v: string) {
        this.attrs.set("value", v);
      }
      get selected(): boolean {
        return this._selectedness;
      }
      set selected(v: boolean) {
        this.dirty = true;
        this._selectedness = Boolean(v);
      }
      setAttribute(k: string, v: string): void {
        this.attrs.set(k, v);
        if (k === "selected" && !this.dirty) {
          this._selectedness = true;
        }
      }
      removeAttribute(k: string): void {
        this.attrs.delete(k);
        if (k === "selected" && !this.dirty) {
          this._selectedness = false;
        }
      }
      toggleAttribute(k: string, force?: boolean): boolean {
        const next = force ?? !this.attrs.has(k);
        if (next) this.setAttribute(k, "");
        else this.removeAttribute(k);
        return next;
      }
    }

    class StandardsSelect {
      tagName = "SELECT";
      options: StandardsOption[] = [];
      get value(): string {
        const found = this.options.find((o) => o.selected);
        return found ? found.value : "";
      }
      set value(v: string) {
        let matched = false;
        for (const opt of this.options) {
          opt.dirty = true;
          if (!matched && opt.value === v) {
            opt.selected = true;
            matched = true;
          } else {
            opt.selected = false;
          }
        }
      }
    }

    const restore = patchProperties(globalThis, {
      HTMLSelectElement: StandardsSelect,
      HTMLOptionElement: StandardsOption,
    });
    try {
      const selectEl = new StandardsSelect();
      const commitSelectTemplate = (tpl: TemplateResult) => {
        // Commit template values strictly in lit-html's part index order (0..N-1):
        // any ElementPart on <select> runs BEFORE ChildParts inside <select>,
        // and any ChildPart placed AFTER options.map(...) runs AFTER options commit.
        for (const val of tpl.values) {
          if (typeof val === "object" && val !== null && "_$litDirective$" in val) {
            const dir = val as {
              _$litDirective$: new (partInfo: { type: number }) => {
                update: (part: unknown, values: unknown[]) => unknown;
              };
              values: unknown[];
            };
            // Determine whether directive sits on <select> (ElementPart) or inside <select> (ChildPart):
            const idx = tpl.values.indexOf(val);
            const optsIdx = tpl.values.findIndex((v) => Array.isArray(v));
            const isChildAfterOptions = optsIdx >= 0 && idx > optsIdx;
            const partType = isChildAfterOptions ? 2 : 6;
            const inst = new dir._$litDirective$({ type: partType });
            inst.update(
              isChildAfterOptions
                ? { type: 2, parentNode: selectEl }
                : { type: 6, element: selectEl },
              dir.values,
            );
          } else if (Array.isArray(val)) {
            // Commit <option> TemplateResults in order, reusing existing option nodes by index as lit-html map() does.
            while (selectEl.options.length > val.length) {
              selectEl.options.pop();
            }
            val.forEach((optTpl: TemplateResult, i: number) => {
              let optEl = selectEl.options[i];
              if (!optEl) {
                optEl = new StandardsOption();
                selectEl.options.push(optEl);
              }
              // Extract bound values from <option ...> strings/values in document order.
              optTpl.strings.forEach((chunk, sIdx) => {
                if (sIdx >= optTpl.values.length) return;
                const boundVal = optTpl.values[sIdx];
                const trimmedChunk = chunk.trimEnd();
                if (trimmedChunk.endsWith("value=")) {
                  optEl!.setAttribute("value", String(boundVal ?? ""));
                } else if (trimmedChunk.endsWith("?selected=")) {
                  optEl!.toggleAttribute("selected", Boolean(boundVal));
                } else if (trimmedChunk.endsWith(".selected=")) {
                  optEl!.selected = Boolean(boundVal);
                }
              });
            });
          }
        }
      };

      // 1. Initial preset render: 50%, 100% with value="1"
      commitSelectTemplate(
        select({
          ariaLabel: "Zoom",
          value: "1",
          options: [
            { value: "0.5", label: "50%" },
            { value: "1", label: "100%" },
          ],
        }),
      );
      expect(selectEl.value).toBe("1");

      // 2. Re-render with dynamically prepended Fit-Width scale "1.03" (103%)
      const fitTpl = select({
        ariaLabel: "Zoom",
        value: "1.03",
        options: [
          { value: "1.03", label: "103%" },
          { value: "0.5", label: "50%" },
          { value: "1", label: "100%" },
        ],
      });
      // Directive synchronizing select value must never run before child options array!
      const dirIdx = fitTpl.values.findIndex(
        (v) => typeof v === "object" && v !== null && "_$litDirective$" in v,
      );
      const optsIdx = fitTpl.values.findIndex((v) => Array.isArray(v));
      if (dirIdx >= 0) {
        expect(dirIdx).toBeGreaterThan(optsIdx);
      }

      commitSelectTemplate(fitTpl);
      expect(selectEl.value).toBe("1.03");

      // 3. Re-render with narrow Fit-Width scale "0.51" (51%)
      commitSelectTemplate(
        select({
          ariaLabel: "Zoom",
          value: "0.51",
          options: [
            { value: "0.51", label: "51%" },
            { value: "0.5", label: "50%" },
            { value: "1", label: "100%" },
          ],
        }),
      );
      expect(selectEl.value).toBe("0.51");
    } finally {
      restore();
    }
  });
});

describe("skeletonList", () => {
  test("renders N decorative rows under one labelled status region", () => {
    const out = renderToHtml(skeletonList({ rows: 3, label: "Loading…" }));
    expect(out).toContain('role="status"');
    expect(out).toContain("Loading…");
    expect(out.match(/ui-skeleton-row/g)?.length).toBe(3);
    expect(out.match(/aria-hidden="true"/g)?.length).toBe(3);
  });
});

describe("overlay LIFO stack and accessibility", () => {
  test("menuPopover inside a modal dialog closes only the menu on Escape, not the dialog", async () => {
    const listeners: Array<(e: KeyboardEvent) => void> = [];
    const docObj: {
      activeElement: unknown;
      contains: () => boolean;
      documentElement: Record<string, unknown>;
      addEventListener: () => void;
      removeEventListener: () => void;
    } = {
      activeElement: null,
      contains: () => true,
      documentElement: {},
      addEventListener: () => {},
      removeEventListener: () => {},
    };
    const triggerBtn = {
      focusCalls: 0,
      focus() {
        this.focusCalls += 1;
        docObj.activeElement = this;
      },
      contains: () => false,
    };
    docObj.activeElement = triggerBtn;
    const menuItemEl = {
      focusCalls: 0,
      focus() {
        this.focusCalls += 1;
        docObj.activeElement = this;
      },
      hasAttribute: () => false,
      getAttribute: () => "menuitem",
    };
    const fakeMenuEl = {
      isConnected: true,
      contains: (n: unknown) => n === fakeMenuEl || n === menuItemEl,
      closest: () => null,
      parentElement: null,
      getAttribute: (k: string) => (k === "role" ? "menu" : null),
      classList: { contains: (c: string) => c === "ui-menu" },
      style: {},
      matches: () => false,
      getBoundingClientRect: () => ({ width: 180, height: 100, left: 0, top: 0, bottom: 100, right: 180 }),
      querySelector: (sel: string) => (sel.includes("menuitem") ? menuItemEl : null),
    };
    const fakeDialogEl = {
      isConnected: true,
      contains: () => false,
      querySelector: () => null,
      querySelectorAll: () => [],
      focus: () => {},
    };

    const restoreDoc = patchProperties(globalThis, {
      document: docObj,
    });
    const restoreWin = patchProperties(globalThis, {
      window: {
        addEventListener: (type: string, fn: EventListenerOrEventListenerObject, capture?: boolean) => {
          if (type === "keydown" && capture) listeners.push(fn as (e: KeyboardEvent) => void);
        },
        removeEventListener: (type: string, fn: EventListenerOrEventListenerObject, capture?: boolean) => {
          if (type === "keydown" && capture) {
            const idx = listeners.indexOf(fn as (e: KeyboardEvent) => void);
            if (idx >= 0) listeners.splice(idx, 1);
          }
        },
      },
      requestAnimationFrame: (cb: () => void) => { cb(); return 1; },
    });

    let dialogClosed = 0;
    let menuClosed = 0;
    let modalInst: { update(p: unknown, args: unknown[]): void; disconnected(): void } | null = null;
    let popInst: { update(p: unknown, args: unknown[]): void; disconnected(): void } | null = null;
    try {
      const dlgTpl = dialog({
        open: true,
        title: "Test Dialog",
        closeLabel: "Close",
        onClose: () => { dialogClosed += 1; },
        content: html`<div>Body</div>`,
      });
      // Mount modalOverlayLifecycle directive.
      const findDir = (tpl: unknown, name: string): { _$litDirective$: new (p: unknown) => { update(p: unknown, args: unknown[]): void; disconnected(): void }; values: unknown[] } | null => {
        if (!tpl || typeof tpl !== "object") return null;
        if (Array.isArray(tpl)) {
          for (const x of tpl) { const f = findDir(x, name); if (f) return f; }
          return null;
        }
        const t = tpl as { _$litDirective$?: { name?: string }; values?: unknown[] };
        if (typeof t._$litDirective$ === "function" && t._$litDirective$.name === name) {
          return t as never;
        }
        for (const v of t.values ?? []) {
          const f = findDir(v, name);
          if (f) return f;
        }
        return null;
      };
      const modalDir = findDir(dlgTpl, "ModalOverlayLifecycleDirective");
      expect(modalDir).not.toBeNull();
      modalInst = new modalDir!._$litDirective$({ type: 6 });
      (modalInst as unknown as { isConnected: boolean }).isConnected = true;
      modalInst.update({ type: 6, element: fakeDialogEl }, modalDir!.values);

      const menuTpl = menuPopover({
        open: true,
        ariaLabel: "Actions",
        items: [{ id: "a", label: "Action A", onSelect: () => {} }],
        onClose: () => { menuClosed += 1; },
      });
      const popDir = findDir(menuTpl, "TopLayerPopoverDirective");
      expect(popDir).not.toBeNull();
      popInst = new popDir!._$litDirective$({ type: 6 });
      (popInst as unknown as { isConnected: boolean }).isConnected = true;
      popInst.update({ type: 6, element: fakeMenuEl }, popDir!.values);

      await Promise.resolve();
      // Focus should have moved into the menu item on open.
      expect(menuItemEl.focusCalls).toBeGreaterThanOrEqual(1);

      // Escape via capture listener must close ONLY the menu, NOT the dialog, and stop immediate propagation.
      let stopped = false;
      let stoppedImmediate = false;
      let prevented = false;
      const esc = {
        key: "Escape",
        isComposing: false,
        keyCode: 27,
        preventDefault: () => { prevented = true; },
        stopPropagation: () => { stopped = true; },
        stopImmediatePropagation: () => { stoppedImmediate = true; },
      } as unknown as KeyboardEvent;
      for (const l of [...listeners]) l(esc);

      expect(prevented).toBe(true);
      expect(stopped).toBe(true);
      expect(stoppedImmediate).toBe(true);
      expect(menuClosed).toBe(1);
      expect(dialogClosed).toBe(0);

      // Closing the menu restores focus to triggerBtn.
      popInst.disconnected();
      await Promise.resolve();
      expect(triggerBtn.focusCalls).toBeGreaterThanOrEqual(1);
    } finally {
      popInst?.disconnected();
      modalInst?.disconnected();
      restoreWin();
      restoreDoc();
    }
  });

  test("iconButton outputs aria-pressed when ariaPressed is provided", () => {
    const pressed = renderToHtml(iconButton({ iconName: "highlighter", ariaLabel: "Highlight", ariaPressed: true }));
    expect(pressed).toMatch(/aria-pressed="?true"?/);
    const unpressed = renderToHtml(iconButton({ iconName: "highlighter", ariaLabel: "Highlight", ariaPressed: false }));
    expect(unpressed).toMatch(/aria-pressed="?false"?/);
  });
});
