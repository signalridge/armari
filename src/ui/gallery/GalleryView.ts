import "../../styles/gallery.css";
import { html, nothing, type TemplateResult } from "lit-html";
import { badge, countBadge, keycap, tag } from "../badge";
import { button, emptyState, iconButton, segmentedControl, textInput, toggle } from "../controls";
import { closeDialogWithRestore, dialog, openDialogFocus } from "../dialog";
import { closeDrawerWithRestore, drawer, openDrawerFocus } from "../drawer";
import { icon } from "../icons";
import { list, listItem, navItem, navList, type ListDensity } from "../list";
import { fieldGrid, fieldRow } from "../propertyList";
import { card, section } from "../section";
import { select } from "../select";
import { tabs } from "../tabs";
import { toolbar, type ToolbarActionItem } from "../toolbar";
import { truncate } from "../truncate";

interface GalleryState {
  appearance: "light" | "dark";
  lang: "en" | "zh-Hans" | "zh-Hant" | "ja" | "de";
  segValue: "list" | "table" | "compact";
  density: ListDensity;
  toggleOff: boolean;
  toggleOn: boolean;
  selectVal: string;
  activeTab: "overview" | "card" | "notes" | "empty";
  selectedListId: string;
  activeListId: string;
  overflowOpen: boolean;
  narrowOverflowOpen: boolean;
  drawerOpen: boolean;
  dialogOpen: boolean;
  tags: string[];
}

const state: GalleryState = {
  appearance: "light",
  lang: "en",
  segValue: "list",
  density: "comfortable",
  toggleOff: false,
  toggleOn: true,
  selectVal: "apa",
  activeTab: "overview",
  selectedListId: "rag-2020",
  activeListId: "rag-2020",
  overflowOpen: false,
  narrowOverflowOpen: true,
  drawerOpen: false,
  dialogOpen: false,
  tags: [
    "retrieval-augmented",
    "混合检索与重排序",
    "Wissenschaftsdatenbank-Synchronisationskonfiguration",
  ],
};

function syncDocumentAttrs(): void {
  if (typeof document === "undefined") return;
  document.documentElement.dataset.appearance = state.appearance;
  document.documentElement.lang = state.lang;
}

const SPACE_TOKENS = [
  ["--space-0-5", "2px"],
  ["--space-1", "4px"],
  ["--space-1-5", "6px"],
  ["--space-2", "8px"],
  ["--space-3", "12px"],
  ["--space-4", "16px"],
  ["--space-5", "20px"],
  ["--space-6", "24px"],
  ["--space-7", "28px"],
  ["--space-8", "32px"],
  ["--space-9", "36px"],
  ["--space-10", "40px"],
] as const;

const SAMPLE_LIST_ITEMS = [
  {
    id: "attention-2017",
    title: "Attention Is All You Need — Transformer Architectures for Sequence Transduction (arXiv:1706.03762)",
    subtitle: "Vaswani, Shazeer, Parmar, Uszkoreit, Jones, Gomez, Kaiser, Polosukhin · NeurIPS 2017",
    venue: "NeurIPS 2017",
    unread: true,
    disabled: false,
  },
  {
    id: "rag-2020",
    title: "Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks (arXiv:2005.11401)",
    subtitle: "Lewis, Perez, Piktus, Petroni, Karpukhin, Goyal, Küttler, Lewis, Yih, Rocktäschel · NeurIPS 2020",
    venue: "NeurIPS 2020",
    unread: false,
    disabled: false,
  },
  {
    id: "cjk-hybrid-2025",
    title: "面向本地优先文献管理的混合全文与稠密向量检索评测基准及引文坐标溯源方法研究",
    subtitle: "林知远、陈思源、佐藤健太 · 中文信息学报 2025",
    venue: "JCIP 2025",
    unread: true,
    disabled: false,
  },
  {
    id: "de-compound-2025",
    title: "Wissenschaftsdatenbank-Synchronisationskonfiguration und Literaturverwaltungsprogramm-Berechtigungseinstellungen",
    subtitle: "Müller, Schröder, Weiß · Informatik-Spektrum 2025",
    venue: "arXiv:2501.00412",
    unread: false,
    disabled: false,
  },
  {
    id: "disabled-item",
    title: "Archived Entry Pending Verification (Disabled State)",
    subtitle: "Read-only placeholder row demonstrating disabled styling and keyboard skip",
    venue: "Draft",
    unread: false,
    disabled: true,
  },
];

function buildToolbarItems(onRefresh: () => void): ToolbarActionItem[] {
  return [
    {
      id: "agent",
      label: "For Agent",
      iconName: "sparkles",
      variant: "agent",
      priority: 3,
      onSelect: () => onRefresh(),
    },
    {
      id: "cite",
      label: "Cite",
      iconName: "quote",
      priority: 2,
      onSelect: () => onRefresh(),
    },
    {
      id: "bibtex",
      label: "BibTeX",
      iconName: "copy",
      priority: 1,
      onSelect: () => onRefresh(),
    },
    {
      id: "graph",
      label: "Citation Graph",
      iconName: "git-fork",
      dividerBefore: true,
      active: true,
      priority: 0,
      onSelect: () => onRefresh(),
    },
    {
      id: "delete",
      label: "Move to Trash",
      iconName: "trash-2",
      danger: true,
      priority: -1,
      onSelect: () => onRefresh(),
    },
  ];
}

/**
 * Dev-only Component Gallery rendering every UI v2 primitive in all visual,
 * interactive, and multilingual stress states (English, CJK, German, RTL).
 * Never bundled in production builds (guarded by `import.meta.env.DEV`).
 */
let lastAppliedHash = "";
let hashListenerBound = false;
let latestRefresh: (() => void) | null = null;

function syncFromHashIfChanged(): void {
  if (typeof window === "undefined") return;
  if (!hashListenerBound) {
    hashListenerBound = true;
    window.addEventListener("hashchange", () => {
      syncFromHashIfChanged();
      latestRefresh?.();
    });
  }
  const hash = window.location.hash;
  if (hash === lastAppliedHash) return;
  lastAppliedHash = hash;
  const qIdx = hash.indexOf("?");
  if (qIdx >= 0) {
    const params = new URLSearchParams(hash.slice(qIdx + 1));
    const theme = params.get("theme");
    if (theme === "dark" || theme === "light") state.appearance = theme;
    const lang = params.get("lang");
    if (lang === "en" || lang === "zh-Hans" || lang === "zh-Hant" || lang === "ja" || lang === "de") {
      state.lang = lang;
    }
  }
  syncDocumentAttrs();
}

export function renderGalleryView(onRefresh: () => void): TemplateResult {
  latestRefresh = onRefresh;
  syncFromHashIfChanged();
  const toolbarItems = buildToolbarItems(onRefresh);

  return html`<div class="gal-root" data-gallery-view="true">
    <header class="gal-topbar">
      <div class="gal-brand">
        <h1 class="gal-title">armari UI Kit Gallery</h1>
        ${badge({ label: "DEV ONLY", tone: "accent" })}
      </div>
      <div class="gal-controls">
        ${segmentedControl({
          ariaLabel: "Appearance",
          size: "sm",
          value: state.appearance,
          options: [
            { value: "light", label: "Light", iconName: "sun" },
            { value: "dark", label: "Dark", iconName: "moon" },
          ],
          onChange: (next) => {
            state.appearance = next;
            syncDocumentAttrs();
            onRefresh();
          },
        })}
        ${segmentedControl({
          ariaLabel: "Document language (F-10)",
          size: "sm",
          value: state.lang,
          options: [
            { value: "en", label: "EN" },
            { value: "zh-Hans", label: "简中" },
            { value: "zh-Hant", label: "繁中" },
            { value: "ja", label: "日本語" },
            { value: "de", label: "DE" },
          ],
          onChange: (next) => {
            state.lang = next;
            syncDocumentAttrs();
            onRefresh();
          },
        })}
      </div>
    </header>

    <main class="gal-scroll">
      <div class="gal-inner">
        ${section({
          id: "gal-tokens",
          title: "1. Spacing, Control Heights, CJK Regional Stacks & Accent Focus Ring",
          subtitle: "4px spacing scale (with 2px/6px half-steps), 24/28/32/36px control heights, zh-Hans/zh-Hant/ja stacks + 1.65 CJK leading, and brand accent focus rings.",
          children: html`<div class="gal-grid-2">
            ${card({
              children: html`<div class="gal-stack">
                <div class="gal-label">Spacing Scale (--space-0-5 to --space-10)</div>
                ${SPACE_TOKENS.map(
                  ([token, px]) => html`<div class="gal-token-row">
                    <span class="gal-token-name">${token} (${px})</span>
                    <span class="gal-space-bar" style=${`width: var(${token})`}></span>
                  </div>`,
                )}
                <div class="gal-label">Control Heights (xs 24 / sm 28 / md 32 / lg 36)</div>
                <div class="gal-row">
                  <span class="gal-control-chip gal-control-xs">xs · 24px</span>
                  <span class="gal-control-chip gal-control-sm">sm · 28px</span>
                  <span class="gal-control-chip gal-control-md">md · 32px</span>
                  <span class="gal-control-chip gal-control-lg">lg · 36px</span>
                </div>
              </div>`,
            })}
            ${card({
              children: html`<div class="gal-stack">
                <div class="gal-label">Typography, Regional CJK Stacks & German Hyphens</div>
                <div class="gal-cjk-sample" lang="en">
                  <strong>Latin (1.55):</strong> Local-first academic paper manager with hybrid FTS5 and vector retrieval.
                </div>
                <div class="gal-cjk-sample" lang="zh-Hans">
                  <strong>简体中文 (1.65 · PingFang SC):</strong> 面向科研人员的本地优先文献管理工具，支持全文检索、语义向量召回、结构化论文卡片抽取与引文坐标溯源。
                </div>
                <div class="gal-cjk-sample" lang="zh-Hant">
                  <strong>繁體中文 (1.65 · PingFang TC):</strong> 針對學術研究人員設計的本機優先文獻管理工具，整合全文檢索、引用圖譜與註解管理。
                </div>
                <div class="gal-cjk-sample" lang="ja">
                  <strong>日本語 (1.65 · Hiragino Sans):</strong> ローカルファースト学術文献基盤における意味検索、引用解析。全文検索・セマンティック検索・引用グラフと添付ファイル管理を統合します。
                </div>
                <div class="gal-cjk-sample" lang="de">
                  <strong>Deutsch (hyphens: auto):</strong> Volltextindizierungsarchitektur, Referenzgraphenverknüpfungsverfahren und Veröffentlichungsdatum.
                </div>
                <div class="gal-label">Focus Ring = Brand Accent Token (Outer + Inset inside overflow:hidden)</div>
                <div class="gal-overflow-clip-box">
                  ${listItem({
                    id: "focus-inset-demo",
                    title: "Inset focus ring (-2px) never clipped by overflow:hidden",
                    subtitle: "Uses --focus-ring (--accent), never browser default blue",
                    showGutter: true,
                    unread: true,
                    className: "gal-force-focus-inset",
                  })}
                </div>
              </div>`,
            })}
          </div>`,
        })}

        ${section({
          id: "gal-buttons",
          title: "2. Button & IconButton",
          subtitle: "All variants × sm/md/lg heights × default, hover, :focus-visible, selected, loading, and disabled.",
          children: card({
            children: html`<div class="gal-stack">
              <div class="gal-label">Variants (md)</div>
              <div class="gal-row">
                ${button({ label: "Primary", variant: "primary", iconName: "book-open" })}
                ${button({ label: "Secondary", variant: "secondary", iconName: "upload" })}
                ${button({ label: "For Agent", variant: "agent", iconName: "sparkles" })}
                ${button({ label: "Ghost", variant: "ghost", iconName: "settings" })}
                ${button({ label: "Danger", variant: "danger", iconName: "trash-2" })}
              </div>
              <div class="gal-label">Sizes (xs / sm / md / lg) & States</div>
              <div class="gal-row">
                ${button({ label: "XS", variant: "primary", size: "xs" })}
                ${button({ label: "Small", variant: "primary", size: "sm" })}
                ${button({ label: "Medium", variant: "primary", size: "md" })}
                ${button({ label: "Large", variant: "primary", size: "lg" })}
                ${button({ label: "Hover", variant: "primary", className: "gal-force-hover" })}
                ${button({ label: "Focus", variant: "secondary", className: "gal-force-focus" })}
                ${button({ label: "Selected", variant: "primary", selected: true })}
                ${button({ label: "Loading", variant: "primary", loading: true })}
              </div>
              <div class="gal-label">Disabled States (>= 4.5:1 text contrast via dedicated disabled tokens — zero opacity dimming)</div>
              <div class="gal-row">
                ${button({ label: "Primary Disabled", variant: "primary", iconName: "book-open", disabled: true })}
                ${button({ label: "Secondary Disabled", variant: "secondary", iconName: "upload", disabled: true })}
                ${button({ label: "Agent Disabled", variant: "agent", iconName: "sparkles", disabled: true })}
                ${button({ label: "Ghost Disabled", variant: "ghost", iconName: "settings", disabled: true })}
                ${button({ label: "Danger Disabled", variant: "danger", iconName: "trash-2", disabled: true })}
              </div>
              <div class="gal-label">IconButton (xs / sm / md / lg × states)</div>
              <div class="gal-row">
                ${iconButton({ iconName: "x", ariaLabel: "Compact close", size: "xs" })}
                ${iconButton({ iconName: "panel-left", ariaLabel: "Toggle sidebar", size: "sm" })}
                ${iconButton({ iconName: "search", ariaLabel: "Search", size: "md", variant: "secondary" })}
                ${iconButton({ iconName: "plus", ariaLabel: "Import paper", size: "lg", variant: "primary" })}
                ${iconButton({ iconName: "copy", ariaLabel: "Hover state", size: "md", className: "gal-force-hover" })}
                ${iconButton({ iconName: "settings", ariaLabel: "Focus state", size: "md", className: "gal-force-focus" })}
                ${iconButton({ iconName: "bookmark", ariaLabel: "Active", size: "md", active: true })}
                ${iconButton({ iconName: "refresh-cw", ariaLabel: "Loading", size: "md", loading: true })}
                ${iconButton({ iconName: "trash-2", ariaLabel: "Disabled ghost", size: "md", disabled: true })}
                ${iconButton({ iconName: "plus", ariaLabel: "Disabled primary", size: "md", variant: "primary", disabled: true })}
              </div>
            </div>`,
          }),
        })}

        ${section({
          id: "gal-inputs",
          title: "3. SegmentedControl, Toggle (3:1 Contrast), Select, TextInput & SearchField",
          subtitle: "Interactive form primitives with WCAG >= 3:1 toggle contrast in off/on states and non-cramped search fields.",
          children: html`<div class="gal-grid-2">
            ${card({
              divided: true,
              padding: "none",
              children: html`
                <div class="gal-stack" style="padding: var(--card-padding)">
                  <div class="gal-label">SegmentedControl (sm & md)</div>
                  <div class="gal-row">
                    ${segmentedControl({
                      ariaLabel: "View mode",
                      size: "sm",
                      value: state.segValue,
                      options: [
                        { value: "list", label: "Comfortable", iconName: "list" },
                        { value: "table", label: "Table", iconName: "table" },
                        { value: "compact", label: "Disabled", disabled: true },
                      ],
                      onChange: (next) => {
                        state.segValue = next;
                        onRefresh();
                      },
                    })}
                    ${segmentedControl({
                      ariaLabel: "German density",
                      size: "md",
                      value: state.density,
                      options: [
                        { value: "compact", label: "Kompakt" },
                        { value: "comfortable", label: "Standard" },
                        { value: "spacious", label: "Großzügig" },
                      ],
                      onChange: (next) => {
                        state.density = next;
                        onRefresh();
                      },
                    })}
                  </div>
                </div>
                <div class="gal-stack" style="padding: var(--card-padding)">
                  <div class="gal-label">Toggle (>= 3:1 non-text contrast in both states)</div>
                  ${toggle({
                    checked: state.toggleOff,
                    ariaLabel: "Pause on battery",
                    label: "Pause indexing on battery power (Off state)",
                    description: "Off border and knob keep >= 4.5:1 contrast against both light and dark surfaces.",
                    onToggle: (next) => {
                      state.toggleOff = next;
                      onRefresh();
                    },
                  })}
                  ${toggle({
                    checked: state.toggleOn,
                    ariaLabel: "Automatic BibTeX sync",
                    label: "Automatic folder BibTeX sync (On state)",
                    onToggle: (next) => {
                      state.toggleOn = next;
                      onRefresh();
                    },
                  })}
                  <div class="gal-row">
                    ${toggle({ checked: false, disabled: true, ariaLabel: "Disabled off", onToggle: () => {} })}
                    ${toggle({ checked: true, disabled: true, ariaLabel: "Disabled on", onToggle: () => {} })}
                  </div>
                </div>
              `,
            })}
            ${card({
              children: html`<div class="gal-stack">
                <div class="gal-label">Select (sm / md / error / disabled)</div>
                ${select({
                  ariaLabel: "Citation style",
                  size: "md",
                  value: state.selectVal,
                  options: [
                    {
                      label: "Standard Styles",
                      options: [
                        { value: "apa", label: "APA 7th Edition" },
                        { value: "gb", label: "GB/T 7714-2015 (中文国家标准)" },
                        { value: "de-long", label: "Deutsche Gesellschaft für Psychologie — Literaturverzeichnis" },
                      ],
                    },
                    { value: "disabled-opt", label: "Unavailable Custom Style", disabled: true },
                  ],
                  onChange: (next) => {
                    state.selectVal = next;
                    onRefresh();
                  },
                })}
                <div class="gal-row">
                  ${select({
                    ariaLabel: "Error select",
                    size: "sm",
                    value: "err",
                    error: "Invalid",
                    options: [{ value: "err", label: "Invalid selection (error)" }],
                  })}
                  ${select({
                    ariaLabel: "Disabled select",
                    size: "sm",
                    value: "dis",
                    disabled: true,
                    options: [{ value: "dis", label: "Disabled select" }],
                  })}
                </div>
                <div class="gal-label">TextInput (default, error, disabled)</div>
                <div class="gal-grid-3">
                  ${textInput({ value: "vaswani2017attention", ariaLabel: "Citation key", size: "sm" })}
                  ${textInput({ value: "invalid-year", ariaLabel: "Year", size: "sm", error: "Expected YYYY" })}
                  ${textInput({ value: "Read-only value", ariaLabel: "Disabled input", size: "sm", disabled: true })}
                </div>
              </div>`,
            })}
          </div>`,
        })}

        ${section({
          id: "gal-badges",
          title: "4. Badge, CountBadge (Hides Zero), Tag/Chip & Keycap",
          subtitle: "Zero counts are hidden by default; danger badges include circle-x; keycaps stay readable at body-small.",
          children: card({
            children: html`<div class="gal-stack">
              <div class="gal-label">Badges (semantic tones + truncated long venue)</div>
              <div class="gal-row">
                ${badge({ label: "Default" })}
                ${badge({ label: "Accent", tone: "accent" })}
                ${badge({ label: "Unread", tone: "unread", dot: true })}
                ${badge({ label: "MCP Ready", tone: "agent", iconName: "terminal" })}
                ${badge({ label: "Indexed", tone: "ok", iconName: "check" })}
                ${badge({ label: "Pending", tone: "warn", iconName: "triangle-alert" })}
                ${badge({ label: "Failed", tone: "danger" })}
                ${badge({
                  label: "Proceedings of the 38th Conference on Neural Information Processing Systems (NeurIPS 2024)",
                  truncate: true,
                })}
              </div>
              <div class="gal-label">CountBadge (0 hidden vs showZero vs 14 vs 2932 vs 128 capped at 99+)</div>
              <div class="gal-row">
                <span class="muted">Zero hidden: [</span>${countBadge({ count: 0 })}<span class="muted">]</span>
                ${countBadge({ count: 0, showZero: true })}
                ${countBadge({ count: 14 })}
                ${countBadge({ count: 2932 })}
                ${countBadge({ count: 5, tone: "unread" })}
                ${countBadge({ count: 128, max: 99, tone: "accent" })}
              </div>
              <div class="gal-label">Tag / Chip (color dots, interactive, removable, CJK & German truncation)</div>
              <div class="gal-row">
                ${state.tags.map((t, idx) =>
                  tag({
                    label: t,
                    colorIndex: ((idx % 6) + 1) as 1 | 2 | 3 | 4 | 5 | 6,
                    selected: idx === 0,
                    removable: true,
                    removeLabel: `Remove ${t}`,
                    onRemove: () => {
                      state.tags = state.tags.filter((x) => x !== t);
                      onRefresh();
                    },
                  }),
                )}
                ${tag({ label: "Disabled tag", colorIndex: 4, disabled: true })}
              </div>
              <div class="gal-label">Keycap (body-small readable chords)</div>
              <div class="gal-row">
                ${keycap({ keys: ["⌘", "⇧", "P"] })}
                ${keycap({ keys: ["⌘", "K"] })}
                ${keycap({ keys: ["Ctrl", "Shift", "I"] })}
                ${keycap({ keys: "Esc" })}
              </div>
            </div>`,
          }),
        })}

        ${section({
          id: "gal-toolbar",
          title: "5. Toolbar (ResizeObserver Self-Measuring: Stage 0 Full -> Stage 1 Icons -> Stage 2 Overflow Menu)",
          subtitle: "Zero horizontal scrollbars or multi-row wraps; self-measures via ResizeObserver with Top Layer ⋯ overflow menu, active dot, and no orphan dividers.",
          children: html`<div class="gal-stack">
            ${card({
              padding: "none",
              children: toolbar({
                ariaLabel: "Responsive full toolbar",
                overflowLabel: "More actions",
                leading: html`<span class="crumb">All Papers ${countBadge({ count: 14 })}</span>`,
                center: textInput({
                  value: "",
                  placeholder: "Search library…",
                  ariaLabel: "Toolbar search",
                  size: "sm",
                }),
                items: toolbarItems,
                overflowOpen: state.overflowOpen,
                onToggleOverflow: () => {
                  state.overflowOpen = !state.overflowOpen;
                  onRefresh();
                },
                onCloseOverflow: () => {
                  state.overflowOpen = false;
                  onRefresh();
                },
                trailing: button({ label: "Read", variant: "primary", size: "sm", iconName: "book-open" }),
              }),
            })}
            <div class="gal-grid-2">
              <div class="gal-narrow-box">
                <div class="gal-label">Auto-Measured 232px Toolbar (no maxVisible/compact — ResizeObserver spills to ⋯)</div>
                <div style="max-width: var(--rail-w)">
                  ${toolbar({
                    ariaLabel: "Auto-measured narrow toolbar",
                    overflowLabel: "More actions",
                    bordered: false,
                    items: toolbarItems,
                    trailing: button({ label: "Read", variant: "primary", size: "sm", iconName: "book-open" }),
                  })}
                </div>
              </div>
              <div class="gal-narrow-box">
                <div class="gal-label">Stage 2: Constrained 368px Toolbar + Open Top-Layer Overflow Menu & Active Dot</div>
                ${toolbar({
                  ariaLabel: "Narrow drawer toolbar",
                  overflowLabel: "More drawer actions",
                  compact: true,
                  bordered: false,
                  items: toolbarItems,
                  maxVisible: 2,
                  overflowOpen: state.narrowOverflowOpen,
                  onToggleOverflow: () => {
                    state.narrowOverflowOpen = !state.narrowOverflowOpen;
                    onRefresh();
                  },
                  onCloseOverflow: () => {
                    state.narrowOverflowOpen = false;
                    onRefresh();
                  },
                  trailing: button({ label: "Read", variant: "primary", size: "sm", iconName: "book-open" }),
                })}
              </div>
            </div>
          </div>`,
        })}

        ${section({
          id: "gal-list",
          title: "6. List & ListItem (Densities, Fixed Unread Gutter, Ellipsis + Tooltip, Keyboard Nav)",
          subtitle: "Read and unread titles align vertically; ArrowUp/ArrowDown/Home/End skip disabled items.",
          children: html`<div class="gal-stack">
            <div class="gal-grid-2">
              <div class="gal-narrow-rail">
                <div class="gal-label">Vertical Primary Nav (DE, 224px rail — fits "Abonnements", hides 0)</div>
                ${navList({
                  ariaLabel: "Arbeitsbereiche (Deutsch)",
                  variant: "primary",
                  items: [
                    navItem({ id: "de-lib", label: "Bibliothek", iconName: "library", active: true }),
                    navItem({ id: "de-sub", label: "Abonnements", iconName: "rss", unreadDot: true, unreadLabel: "Ungelesen" }),
                    navItem({ id: "de-graph", label: "Zitationsgraph", iconName: "git-fork" }),
                    navItem({ id: "de-disc", label: "Entdecken", iconName: "globe" }),
                  ],
                })}
                ${navList({
                  ariaLabel: "Ansichten (Deutsch)",
                  heading: "Ansichten",
                  items: [
                    navItem({ id: "de-all", label: "Alle Paper", iconName: "inbox", count: 0 }),
                    navItem({ id: "de-unread", label: "Ungelesen", iconName: "bookmark", count: 5, countTone: "unread" }),
                    navItem({ id: "de-folder", label: "混合检索与重排序评测集（超长文件夹名称测试）", iconName: "folder", indent: 1, count: 14 }),
                  ],
                })}
              </div>
              <div class="gal-narrow-rail">
                <div class="gal-label">Vertical Primary Nav (JA, 224px rail — fits long Japanese labels)</div>
                ${navList({
                  ariaLabel: "ワークスペース（日本語）",
                  variant: "primary",
                  items: [
                    navItem({ id: "ja-lib", label: "ライブラリ", iconName: "library", active: true }),
                    navItem({ id: "ja-sub", label: "サブスクリプション", iconName: "rss", unreadDot: true, unreadLabel: "未読あり" }),
                    navItem({ id: "ja-graph", label: "引用グラフ", iconName: "git-fork" }),
                    navItem({ id: "ja-disc", label: "オンライン探索", iconName: "globe" }),
                  ],
                })}
                ${navList({
                  ariaLabel: "ビュー（日本語）",
                  heading: "ライブラリ",
                  items: [
                    navItem({ id: "ja-all", label: "すべての論文", iconName: "inbox", count: 0 }),
                    navItem({ id: "ja-mcp", label: "MCP 追加", iconName: "terminal", count: 3 }),
                    navItem({ id: "ja-trash", label: "ゴミ箱", iconName: "trash-2", count: 0 }),
                  ],
                })}
              </div>
            </div>
            ${card({
              padding: "none",
              children: list({
                ariaLabel: "Sample academic papers",
                density: state.density,
                divided: true,
                navItems: SAMPLE_LIST_ITEMS.map((item) => ({ id: item.id, disabled: item.disabled })),
                activeId: state.activeListId,
                onNavigate: (nextId) => {
                  state.activeListId = nextId;
                  state.selectedListId = nextId;
                  onRefresh();
                },
                onActivate: (id) => {
                  state.selectedListId = id;
                  onRefresh();
                },
                items: SAMPLE_LIST_ITEMS.map((item) =>
                  listItem({
                    id: item.id,
                    title: item.title,
                    subtitle: item.subtitle,
                    showGutter: true,
                    unread: item.unread,
                    unreadLabel: item.unread ? "Unread" : undefined,
                    leading: icon("file-text", 14, { active: item.id === state.selectedListId }),
                    trailing: badge({ label: item.venue, truncate: true }),
                    selected: item.id === state.selectedListId,
                    active: item.id === state.activeListId,
                    disabled: item.disabled,
                    onClick: () => {
                      state.selectedListId = item.id;
                      state.activeListId = item.id;
                      onRefresh();
                    },
                  }),
                ),
              }),
            })}
          </div>`,
        })}

        ${section({
          id: "gal-props",
          title: "7. FieldGrid / PropertyList (CSS subgrid, Min-Width + Label Wrap, Top-Aligned)",
          subtitle: "Subgrid aligns all labels at minmax(112px, fit-content(40%)), wraps ultra-long DE labels cleanly, and uses middle-ellipsis for paths/SHA-256.",
          children: html`<div class="gal-grid-2">
            ${card({
              children: fieldGrid({
                ariaLabel: "Paper metadata (English & German)",
                divided: true,
                rows: [
                  fieldRow({
                    label: "Citation Key",
                    value: "lewis2020retrieval",
                    mono: true,
                    actions: iconButton({ iconName: "copy", ariaLabel: "Copy citation key", size: "sm" }),
                  }),
                  fieldRow({
                    label: "Anhänge",
                    labelCount: 2,
                    value: html`<div>
                      <div>2020-lewis-retrieval-augmented-generation.pdf (4.2 MB)</div>
                      <div class="muted">supplemental-appendix-benchmarks.pdf (1.1 MB)</div>
                    </div>`,
                  }),
                  fieldRow({
                    label: "Veröffentlichungsdatum & Zitierschlüssel",
                    value: "NeurIPS 2020 · Long compound label wraps cleanly while staying top-aligned with the value.",
                  }),
                  fieldRow({
                    label: "SHA-256",
                    value: truncate({
                      text: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
                      mode: "middle",
                      maxChars: 16,
                      mono: true,
                    }),
                    actions: iconButton({ iconName: "copy", ariaLabel: "Copy SHA-256", size: "sm" }),
                  }),
                  fieldRow({
                    label: "Speicherort",
                    value: truncate({
                      text: "/Users/researcher/Documents/armari/libraries/default/2020/lewis2020retrieval/main.pdf",
                      mode: "middle",
                      maxChars: 44,
                      mono: true,
                    }),
                    description: "Middle ellipsis preserves filename context with full path in tooltip.",
                  }),
                ],
              }),
            })}
            ${card({
              children: fieldGrid({
                ariaLabel: "Paper metadata (Japanese)",
                divided: true,
                rows: [
                  fieldRow({
                    label: "添付ファイル",
                    labelCount: 1,
                    value: "2025-lin-hybrid-retrieval-evaluation.pdf",
                  }),
                  fieldRow({
                    label: "保存先パス",
                    value: "/Users/researcher/Documents/armari/2025/lin2025hybrid/paper.pdf",
                    mono: true,
                  }),
                  fieldRow({
                    label: "タグ",
                    value: html`<div class="gal-row">
                      ${tag({ label: "混合検索", colorIndex: 1 })}
                      ${tag({ label: "引用グラフ", colorIndex: 3 })}
                      ${tag({ label: "ベンチマーク", colorIndex: 5 })}
                    </div>`,
                  }),
                ],
              }),
            })}
          </div>`,
        })}

        ${section({
          id: "gal-tabs-truncate",
          title: "8. Tabs & Truncate & Card Tones",
          subtitle: "Underline and pill tabs (hiding zero counts), 1/2/3-line truncation with tooltips, and card surface tones.",
          children: html`<div class="gal-grid-2">
            ${card({
              padding: "none",
              children: html`
                ${tabs({
                  ariaLabel: "Inspector tabs",
                  variant: "underline",
                  activeId: state.activeTab,
                  items: [
                    { id: "overview", label: "Overview", iconName: "file-text" },
                    { id: "card", label: "Paper Card", iconName: "sparkles", count: 4 },
                    { id: "notes", label: "Notes", iconName: "sticky-note", count: 0 },
                    { id: "empty", label: "Disabled", disabled: true },
                  ],
                  onChange: (next) => {
                    state.activeTab = next;
                    onRefresh();
                  },
                })}
                <div class="gal-stack" style="padding: var(--card-padding)">
                  ${tabs({
                    ariaLabel: "Pill tabs",
                    variant: "pill",
                    activeId: state.activeTab,
                    items: [
                      { id: "overview", label: "Übersicht" },
                      { id: "card", label: "论文卡片", count: 2 },
                      { id: "notes", label: "メモ", count: 0 },
                    ],
                    onChange: (next) => {
                      state.activeTab = next;
                      onRefresh();
                    },
                  })}
                  <div class="gal-label">Truncate (1-line / 2-line / 3-line with full title tooltip)</div>
                  ${truncate({
                    text: "Single-line truncation: Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks (arXiv:2005.11401) — hover for full title",
                    lines: 1,
                  })}
                  ${truncate({
                    text: "Two-line clamp (CJK): 本文提出了一种面向本地优先文献管理系统的混合检索与引文坐标溯源框架，结合 SQLite FTS5 全文倒排索引、稠密语义向量近邻搜索以及基于 PDFium 坐标框的逐句引文回跳验证机制。",
                    lines: 2,
                    as: "p",
                  })}
                  ${truncate({
                    text: "Three-line clamp (DE): Wissenschaftsdatenbank-Synchronisationskonfiguration und automatische Metadaten-Anreicherung mit strikter Datenschutzkontrolle (Offline, Nur Kennungen, Kennungen und Titel) sowie nachvollziehbarer Quellenangabe für jede extrahierte Behauptung.",
                    lines: 3,
                    as: "p",
                  })}
                </div>
              `,
            })}
            <div class="gal-stack">
              ${card({ tone: "default", padding: "sm", children: html`<strong>Default Card</strong> — Pure stage surface with 1px subtle border.` })}
              ${card({ tone: "chrome", padding: "sm", children: html`<strong>Chrome Card</strong> — Quiet warm neutral grouping surface.` })}
              ${card({ tone: "accent", padding: "sm", children: html`<strong>Accent Card</strong> — Soft archival burgundy selection tint.` })}
              ${card({ tone: "warn", padding: "sm", children: html`<strong>Warn Card</strong> — Non-blocking advisory notice surface.` })}
              ${card({ tone: "danger", padding: "sm", children: html`<strong>Danger Card</strong> — Destructive confirmation or fail-closed error surface.` })}
            </div>
          </div>`,
        })}

        ${section({
          id: "gal-empty-overlays",
          title: "9. EmptyState, Dialog (One-Row Header + Inner Padding) & Drawer",
          subtitle: "Static Dialog & Drawer audit frames plus live interactive triggers (close button, Escape, focus trap + restore).",
          actions: html`
            ${button({
              label: "Open Live Drawer",
              variant: "secondary",
              size: "sm",
              onClick: () => {
                state.drawerOpen = true;
                openDrawerFocus();
                onRefresh();
              },
            })}
            ${button({
              label: "Open Live Dialog",
              variant: "primary",
              size: "sm",
              onClick: () => {
                state.dialogOpen = true;
                openDialogFocus();
                onRefresh();
              },
            })}
          `,
          children: html`<div class="gal-stack">
            <div class="gal-grid-2">
              <div class="gal-static-frame">
                <header class="ui-dialog-header">
                  <div class="ui-dialog-header-row">
                    <h2 class="ui-dialog-title">Confirm Merge Preview (Title + Close in One Row)</h2>
                    <span data-dialog-close="true">${iconButton({ iconName: "x", ariaLabel: "Close preview dialog", size: "sm" })}</span>
                  </div>
                  <p class="ui-dialog-desc">Generous inner padding (--dialog-padding) and wrapping German footer buttons prevent clipping on narrow viewports.</p>
                </header>
                <div class="ui-dialog-body">
                  ${textInput({ value: "lewis2020retrieval", ariaLabel: "Preview citation key" })}
                </div>
                <footer class="ui-dialog-footer">
                  ${button({ label: "Änderungen verwerfen", variant: "secondary", size: "sm" })}
                  ${button({ label: "Zusammenführen bestätigen", variant: "primary", size: "sm" })}
                </footer>
              </div>
              <div class="gal-static-frame">
                <header class="ui-drawer-header">
                  <div class="ui-drawer-heading">
                    <h2 class="ui-drawer-title">Detail Drawer Preview (Visible × Close)</h2>
                    <div class="ui-drawer-subtitle">arXiv:2005.11401 · Logical end-docked drawer</div>
                  </div>
                  <div class="ui-drawer-header-actions">
                    ${button({ label: "Read", variant: "primary", size: "sm", iconName: "book-open" })}
                    <span data-dialog-close="true">${iconButton({ iconName: "x", ariaLabel: "Close preview drawer", size: "sm" })}</span>
                  </div>
                </header>
                <div class="ui-drawer-body">
                  ${fieldGrid({
                    compact: true,
                    rows: [
                      fieldRow({ label: "DOI", value: "10.48550/arXiv.2005.11401", mono: true }),
                      fieldRow({ label: "Status", value: badge({ label: "Indexed", tone: "ok", iconName: "check" }) }),
                    ],
                  })}
                </div>
              </div>
            </div>
            <div class="gal-grid-2">
              ${card({
                padding: "none",
                children: emptyState({
                  iconName: "library",
                  title: "Your library is empty",
                  description: "Import a PDF, paste a DOI or arXiv identifier, or drag a BibTeX file to get started.",
                  actions: html`
                    ${button({ label: "Import Papers", variant: "primary", iconName: "plus" })}
                    ${button({ label: "Paste DOI / arXiv", variant: "secondary" })}
                  `,
                  hint: "Tip: Press ⌘I at any time to open the import dialog.",
                }),
              })}
              ${card({
                padding: "none",
                children: emptyState({
                  iconName: "circle-x",
                  tone: "error",
                  compact: true,
                  title: "Unable to load metadata",
                  description: "Outbound network access is disabled in Offline privacy mode.",
                  actions: button({ label: "Review Privacy Settings", variant: "secondary", size: "sm" }),
                }),
              })}
            </div>
          </div>`,
        })}
      </div>
    </main>

    ${drawer({
      open: state.drawerOpen,
      id: "gal-live-drawer",
      title: "Paper Details Drawer",
      subtitle: "arXiv:2005.11401 · Lewis et al. (2020)",
      closeLabel: "Close drawer",
      size: "md",
      headerActions: button({ label: "Read", variant: "primary", size: "sm", iconName: "book-open" }),
      content: fieldGrid({
        divided: true,
        rows: [
          fieldRow({ label: "Title", value: "Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks" }),
          fieldRow({ label: "DOI", value: "10.48550/arXiv.2005.11401", mono: true }),
          fieldRow({ label: "Status", value: badge({ label: "Indexed", tone: "ok", iconName: "check" }) }),
        ],
      }),
      footer: button({
        label: "Done",
        variant: "secondary",
        onClick: () => {
          closeDrawerWithRestore(() => {
            state.drawerOpen = false;
            onRefresh();
          });
        },
      }),
      onClose: () => {
        state.drawerOpen = false;
        onRefresh();
      },
    })}

    ${dialog({
      open: state.dialogOpen,
      id: "gal-live-dialog",
      title: "Confirm Merge Preview",
      description: "Merging combines attachments, notes, and tags into the kept paper inside a single transaction.",
      closeLabel: "Close dialog",
      size: "md",
      content: html`<div class="gal-stack">
        ${textInput({
          value: "lewis2020retrieval",
          ariaLabel: "Kept citation key",
          dialogFocus: true,
        })}
        <div class="muted">Press Escape or Tab to verify focus trap and focus restoration on close.</div>
      </div>`,
      footer: html`
        ${button({
          label: "Cancel",
          variant: "secondary",
          onClick: () => {
            closeDialogWithRestore(() => {
              state.dialogOpen = false;
              onRefresh();
            });
          },
        })}
        ${button({
          label: "Confirm Merge",
          variant: "primary",
          onClick: () => {
            closeDialogWithRestore(() => {
              state.dialogOpen = false;
              onRefresh();
            });
          },
        })}
      `,
      onClose: () => {
        state.dialogOpen = false;
        onRefresh();
      },
    })}
  </div>`;
}
