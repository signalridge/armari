// Injected layout, contrast, alignment, focus, typography, and i18n audit script for armari UI.
// Exposes window.__armariUiLint(viewName, opts) returning structured violations.
(function initArmariUiLint() {
  if (typeof window === "undefined") return;

  const ACRO_ALLOW = new Set([
    "armari", "mcp", "pdf", "doi", "arxiv", "bibtex", "biblatex", "ris", "csl",
    "json", "oauth", "webauthn", "passkey", "pat", "url", "uri", "http", "https",
    "cli", "api", "sse", "sqlite", "wal", "fts", "llm", "rag", "rrf", "pdfium",
    "wasm", "ollama", "openai", "anthropic", "grobid", "docling", "mineru", "paddleocr", "paddlex", "paddle", "latex", "ocr",
    "openalex", "crossref", "dblp", "orcid", "utf", "sha256", "tls", "uid", "gid",
    "macos", "windows", "linux", "ios", "android", "rss", "atom", "apa", "ieee",
    "chicago", "mla", "english", "deutsch", "system", "ok", "id", "ui", "v2",
    "md", "txt", "csv", "toml", "yaml", "html", "svg", "png", "crlf", "ctrl",
    "cmd", "alt", "shift", "esc", "tab", "enter", "mb", "kb", "gb", "ms", "px"
  ]);

  const ENGLISH_STOP_PHRASE_RE = /\b(the|and|with|from|your|select|choose|click|open|save|cancel|delete|loading|settings|library|papers?|search|import|export|paste|citation|copy|error|failed|enabled|disabled|refresh|reload|update|create|remove|close|back|next|prev|previous|empty|none|all|unread|flagged|trash|folders?|tags?|smart|filters?|notes?|annotations?|attachments?|discover|subscriptions?|jobs?|reader|graph|general|language|shortcuts?|privacy|parsers?|storage|remote|secrets?|tokens?|audit|unknown|continue|dismiss|retry|confirm|merge|duplicates?|candidates?|quick|reveal|finder|untitled)\b/gi;

  const LOCALE_LOANWORDS = { de: new Set(["paper", "papers"]) };
  const loc2 = (l) => String(l || "").toLowerCase().split("-")[0];

  const RAW_UUID_RE = /\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/i;
  const RAW_HEX_RE = /\b(?=[0-9a-f]*[a-f])(?=[0-9a-f]*\d)[0-9a-f]{8,64}\b/i;
  const RAW_ACTION_ID_RE = /\b(?:palette|cite|file|import|export|settings|sidebar|theme|library|overlay|agent|paper|graph|reader|job|collection|tag|smart-filter|subscription|discover|note|annotation|metadata|scrape|extraction|secret|token|passkey|oauth|approval|privacy|locale|service|skill|fulltext|passage|reference|citation|scholar)\.(?!pdf\b|bib\b|ris\b|json\b|md\b|txt\b|toml\b|yaml\b|csv\b|png\b|svg\b)[a-z][a-zA-Z0-9_.-]*\b/;
  const I18N_KEY_RE = /(\{\{[^}]+\}\}|^[a-z]{2,}(?:[A-Z][a-zA-Z0-9]+){2,}$|\b(?:undefined|NaN)\b)/;
  const CJK_GIVEN_FIRST_RE = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}]{1,4}\s+[\p{Script=Han}]{1,2}(?=[,，、·\s]|$)/u;
  const US_DATE_RE = /\b(?:0?[1-9]|1[0-2])\/(?:0?[1-9]|[12]\d|3[01])\/\d{4}\b/;
  const STANDARD_WEIGHTS = new Set([100, 200, 300, 400, 500, 600, 700, 800, 900]);

  let measureCanvasCtx = null;
  function measureTextPx(text, font) {
    if (!text) return 0;
    if (!measureCanvasCtx) {
      const c = document.createElement("canvas");
      measureCanvasCtx = c.getContext("2d");
    }
    if (!measureCanvasCtx) return 0;
    measureCanvasCtx.font = font || "13px sans-serif";
    return measureCanvasCtx.measureText(text).width;
  }

  function parseColor(raw) {
    if (!raw || raw === "transparent" || raw === "none") return null;
    const rgbaMatch = /^rgba?\(\s*([\d.]+)[,\s]+([\d.]+)[,\s]+([\d.]+)(?:\s*[,/]\s*([\d.]+%?))?\s*\)$/i.exec(raw.trim());
    if (rgbaMatch) {
      let a = 1;
      if (rgbaMatch[4] !== undefined) {
        a = rgbaMatch[4].endsWith("%")
          ? parseFloat(rgbaMatch[4]) / 100
          : parseFloat(rgbaMatch[4]);
      }
      return {
        r: Math.max(0, Math.min(255, parseFloat(rgbaMatch[1]))),
        g: Math.max(0, Math.min(255, parseFloat(rgbaMatch[2]))),
        b: Math.max(0, Math.min(255, parseFloat(rgbaMatch[3]))),
        a: Math.max(0, Math.min(1, Number.isFinite(a) ? a : 1)),
      };
    }
    const srgbMatch = /^color\(srgb\s+([\d.]+)\s+([\d.]+)\s+([\d.]+)(?:\s*\/\s*([\d.]+%?))?\s*\)$/i.exec(raw.trim());
    if (srgbMatch) {
      let a = 1;
      if (srgbMatch[4] !== undefined) {
        a = srgbMatch[4].endsWith("%")
          ? parseFloat(srgbMatch[4]) / 100
          : parseFloat(srgbMatch[4]);
      }
      return {
        r: Math.max(0, Math.min(255, parseFloat(srgbMatch[1]) * 255)),
        g: Math.max(0, Math.min(255, parseFloat(srgbMatch[2]) * 255)),
        b: Math.max(0, Math.min(255, parseFloat(srgbMatch[3]) * 255)),
        a: Math.max(0, Math.min(1, Number.isFinite(a) ? a : 1)),
      };
    }
    return null;
  }

  function parseCssColorFromString(raw) {
    if (!raw) return null;
    const m = /(rgba?\([^)]+\)|color\(srgb[^)]+\)|#[0-9a-f]{3,8})/i.exec(raw);
    if (!m) return null;
    const token = m[1];
    if (token.startsWith("#")) {
      const hex = token.slice(1);
      if (hex.length === 3 || hex.length === 4) {
        const r = parseInt(hex[0] + hex[0], 16);
        const g = parseInt(hex[1] + hex[1], 16);
        const b = parseInt(hex[2] + hex[2], 16);
        const a = hex.length === 4 ? parseInt(hex[3] + hex[3], 16) / 255 : 1;
        return { r, g, b, a };
      }
      if (hex.length === 6 || hex.length === 8) {
        const r = parseInt(hex.slice(0, 2), 16);
        const g = parseInt(hex.slice(2, 4), 16);
        const b = parseInt(hex.slice(4, 6), 16);
        const a = hex.length === 8 ? parseInt(hex.slice(6, 8), 16) / 255 : 1;
        return { r, g, b, a };
      }
      return null;
    }
    return parseColor(token);
  }

  function blendColors(fg, bg) {
    const a = fg.a;
    return {
      r: fg.r * a + bg.r * (1 - a),
      g: fg.g * a + bg.g * (1 - a),
      b: fg.b * a + bg.b * (1 - a),
      a: 1,
    };
  }

  function srgbChannel(v) {
    const s = v / 255;
    return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  }

  function luminance(c) {
    return 0.2126 * srgbChannel(c.r) + 0.7152 * srgbChannel(c.g) + 0.0722 * srgbChannel(c.b);
  }

  function contrastRatio(c1, c2) {
    const l1 = luminance(c1);
    const l2 = luminance(c2);
    const hi = Math.max(l1, l2);
    const lo = Math.min(l1, l2);
    return (hi + 0.05) / (lo + 0.05);
  }

  function getDefaultCanvasBg() {
    const dark = document.documentElement.getAttribute("data-appearance") === "dark" ||
      (document.documentElement.getAttribute("data-appearance") !== "light" &&
        window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches);
    return dark ? { r: 32, g: 31, b: 28, a: 1 } : { r: 255, g: 255, b: 255, a: 1 };
  }

  function getEffectiveBackground(el) {
    const chain = [];
    let cur = el;
    while (cur && cur.nodeType === 1) {
      chain.push(cur);
      cur = cur.parentElement;
    }
    chain.reverse();
    let bg = getDefaultCanvasBg();
    for (const node of chain) {
      const st = getComputedStyle(node);
      const parsed = parseColor(st.backgroundColor);
      if (parsed && parsed.a > 0) {
        bg = blendColors(parsed, bg);
      }
    }
    return bg;
  }

  const REPEAT_ROW_CLASSES = new Set([
    "c-row", "t-row", "list-row", "pal-row", "qp-row",
    "reader-outline-item", "sub-entry", "job-row",
    "s-row", "imp-row", "cand-row", "graph-nb-row",
    "csl-preview-entry", "note-item-row", "card-item",
    "reader-ann-card", "ui-list-item",
  ]);

  function isRepeatingRow(el) {
    if (!el || el.nodeType !== 1) return false;
    if (el.tagName === "TR") return true;
    for (const c of el.classList || []) {
      if (REPEAT_ROW_CLASSES.has(c)) return true;
    }
    const p = el.parentElement;
    return Boolean(p && (p.classList.contains("vlist-window") || p.classList.contains("reader-outline-tree")));
  }

  function buildSelector(el) {
    if (!el || el.nodeType !== 1) return "unknown";
    if (el.id) return `#${CSS.escape(el.id)}`;
    const parts = [];
    let cur = el;
    let depth = 0;
    while (cur && cur.nodeType === 1 && cur !== document.body && cur !== document.documentElement && depth < 5) {
      let part = cur.tagName.toLowerCase();
      if (cur.id) {
        parts.unshift(`#${CSS.escape(cur.id)}`);
        break;
      }
      const cls = Array.from(cur.classList || [])
        .filter((c) => c && !c.startsWith("is-") && c !== "active" && c !== "selected" && c !== "hover" && c !== "focus")
        .slice(0, 3);
      if (cls.length > 0) {
        part += "." + cls.map((c) => CSS.escape(c)).join(".");
      }
      const parent = cur.parentElement;
      if (parent && !isRepeatingRow(cur)) {
        const sameTag = Array.from(parent.children).filter((ch) => ch.tagName === cur.tagName);
        if (sameTag.length > 1) {
          const idx = sameTag.indexOf(cur) + 1;
          part += `:nth-of-type(${idx})`;
        }
      }
      parts.unshift(part);
      cur = parent;
      depth++;
    }
    return parts.join(" > ");
  }

  function isElementVisible(el, style) {
    if (!el || el.nodeType !== 1) return false;
    if (el.getAttribute("aria-hidden") === "true") return false;
    if (el.matches(".sr-only, .visually-hidden, .graph-sr-only")) return false;
    const st = style || getComputedStyle(el);
    if (st.display === "none" || st.visibility === "hidden") return false;
    if (parseFloat(st.opacity) <= 0.01) return false;
    const r = el.getBoundingClientRect();
    if (r.width <= 0.5 || r.height <= 0.5) return false;
    return true;
  }

  function getClippedRect(el) {
    let r = el.getBoundingClientRect();
    let left = r.left;
    let top = r.top;
    let right = r.right;
    let bottom = r.bottom;
    let cur = el.parentElement;
    while (cur && cur !== document.documentElement) {
      const st = getComputedStyle(cur);
      const ox = st.overflowX;
      const oy = st.overflowY;
      if (ox === "hidden" || ox === "clip" || ox === "scroll" || ox === "auto" ||
          oy === "hidden" || oy === "clip" || oy === "scroll" || oy === "auto") {
        const cr = cur.getBoundingClientRect();
        if (ox === "hidden" || ox === "clip" || ox === "scroll" || ox === "auto") {
          left = Math.max(left, cr.left);
          right = Math.min(right, cr.right);
        }
        if (oy === "hidden" || oy === "clip" || oy === "scroll" || oy === "auto") {
          top = Math.max(top, cr.top);
          bottom = Math.min(bottom, cr.bottom);
        }
      }
      cur = cur.parentElement;
    }
    left = Math.max(left, 0);
    top = Math.max(top, 0);
    right = Math.min(right, window.innerWidth);
    bottom = Math.min(bottom, window.innerHeight);
    return {
      left,
      top,
      right,
      bottom,
      width: Math.max(0, right - left),
      height: Math.max(0, bottom - top),
    };
  }

  function hasDirectText(el) {
    for (const ch of el.childNodes) {
      if (ch.nodeType === 3 && ch.textContent && ch.textContent.trim().length > 0) {
        return true;
      }
    }
    return false;
  }

  function directText(el) {
    let out = "";
    for (const ch of el.childNodes) {
      if (ch.nodeType === 3 && ch.textContent) {
        out += ch.textContent;
      }
    }
    return out.trim();
  }

  function isInteractive(el) {
    if (!el || el.nodeType !== 1) return false;
    const tag = el.tagName;
    if (tag === "BUTTON" || tag === "SELECT" || tag === "TEXTAREA") return true;
    if (tag === "A" && el.hasAttribute("href")) return true;
    if (tag === "INPUT" && (el.getAttribute("type") || "").toLowerCase() !== "hidden") return true;
    const role = (el.getAttribute("role") || "").toLowerCase();
    return role === "button" || role === "tab" || role === "menuitem" || role === "switch" || role === "checkbox" || role === "radio" || role === "link";
  }

  function isScrollContainer(st) {
    return st.overflowX === "auto" || st.overflowX === "scroll" || st.overflowY === "auto" || st.overflowY === "scroll";
  }

  function isPDFPageContent(el) {
    return Boolean(el.closest(".reader-text-layer, .reader-page-slot canvas, .reader-annotation-layer"));
  }

  function isExcludedPaperData(el) {
    return Boolean(
      el.closest(".paper-title, .paper-authors, .paper-venue, .insp-title, .insp-authors, .hit-box, .reader-page-frame, .reader-page-slot, .reader-text-layer, .reader-outline-title, td.t-title, td.t-authors, td.t-venue, td.t-col, .pal-t, .pal-sub, .c-title, .c-authors, .c-sub, .ui-list-title, .sub-entry-title, .sub-entry-authors, .mono, code, pre, kbd, .kbd, .ui-keycap, [data-paper-content], .ql-editor, textarea, input")
    );
  }

  function hasTooltipAttr(el) {
    let cur = el;
    for (let i = 0; i < 3 && cur && cur !== document.body; i++) {
      if ((cur.getAttribute("title") || "").trim() ||
          (cur.getAttribute("aria-label") || "").trim() ||
          (cur.getAttribute("data-tooltip") || "").trim()) {
        return true;
      }
      cur = cur.parentElement;
    }
    return false;
  }

  const FOREGROUND_MODAL_SELECTOR = "[role='dialog'], [aria-modal='true'], .dialog-panel, .ui-dialog-panel, .ui-drawer-panel, aside.inspector.is-drawer, nav.rail.is-drawer, nav.set-nav.is-drawer";

  function isBehindModalScrim(el) {
    const modals = document.querySelectorAll(FOREGROUND_MODAL_SELECTOR);
    if (modals.length === 0) return false;
    for (const m of modals) {
      if (m.contains(el)) return false;
    }
    return true;
  }

  let cachedStylesheetFindings = null;
  function inspectStylesheetsOnce() {
    if (cachedStylesheetFindings) return cachedStylesheetFindings;
    const findings = [];
    const rootComp = getComputedStyle(document.documentElement);
    const seenKeys = new Set();

    function walkRules(ruleList) {
      if (!ruleList) return;
      for (const rule of Array.from(ruleList)) {
        if (rule.cssRules) {
          walkRules(rule.cssRules);
          continue;
        }
        if (rule.type !== 1) continue; // CSSStyleRule
        const sel = rule.selectorText || "";
        const cssText = rule.style ? rule.style.cssText : "";
        if (!cssText) continue;

        // 1. Undefined CSS var(--*) without fallback
        const varRe = /var\(\s*(--[a-zA-Z0-9_-]+)\s*(?:,\s*([^)]+))?\)/g;
        let m;
        while ((m = varRe.exec(cssText)) !== null) {
          const name = m[1];
          const fallback = (m[2] || "").trim();
          if (fallback || name.startsWith("--mygo-")) continue;
          const resolved = rootComp.getPropertyValue(name).trim();
          if (!resolved) {
            const key = `undef:${sel}:${name}`;
            if (!seenKeys.has(key)) {
              seenKeys.add(key);
              findings.push({
                rule: "undefined-css-var",
                severity: "error",
                selector: sel.slice(0, 120) || ":root",
                message: `Undefined CSS variable ${name} without fallback`,
                detail: cssText.slice(0, 140),
              });
            }
          }
        }

        // 2. Bare :focus outline/box-shadow on buttons/nav/tabs/rows (P56 / S8)
        if (/(^|[\s,])(?:button|\.nav-row|\.c-row|\.set-nav|\[role=['"]?tab['"]?\]|\[role=['"]?option['"]?\])[^,{]*:focus(?![-a-z])/i.test(sel) &&
            !/focus-visible/i.test(sel) &&
            !/:not\(:focus-visible\)/i.test(sel)) {
          const ol = rule.style.outline || rule.style.outlineStyle || "";
          const bs = rule.style.boxShadow || "";
          if ((ol && ol !== "none") || (bs && bs !== "none")) {
            const key = `barefocus:${sel}`;
            if (!seenKeys.has(key)) {
              seenKeys.add(key);
              findings.push({
                rule: "focus-style-not-visible-only",
                severity: "warn",
                selector: sel.slice(0, 120),
                message: `Selector sets focus ring on bare :focus instead of :focus-visible`,
                detail: sel,
              });
            }
          }
        }
      }
    }

    for (const sheet of Array.from(document.styleSheets || [])) {
      try {
        walkRules(sheet.cssRules);
      } catch {
        // Cross-origin stylesheet guard
      }
    }
    cachedStylesheetFindings = findings;
    return findings;
  }

  function isCloseButton(btn) {
    if (!btn || btn.tagName !== "BUTTON") return false;
    if (btn.hasAttribute("data-dialog-close")) return true;
    const label = ((btn.getAttribute("aria-label") || "") + " " + (btn.getAttribute("title") || "") + " " + (btn.textContent || "")).toLowerCase();
    if (/\b(close|dismiss|cancel)\b/.test(label) || /关闭|關閉|閉じる|schließen|إغلاق|×|✕/.test(label)) {
      return true;
    }
    const svg = btn.querySelector("svg");
    if (svg && !(btn.textContent || "").trim()) {
      const cls = (svg.getAttribute("class") || "") + " " + (btn.className || "");
      if (/\bx\b|close/i.test(cls)) return true;
    }
    return false;
  }

  function runAudit(viewName, opts) {
    opts = opts || {};
    const simulateMacInset = opts.simulateMacInset !== false;
    const rootStyle = document.documentElement.style;
    const prevLeft = rootStyle.getPropertyValue("--mygo-titlebar-inset-left");
    const prevHeight = rootStyle.getPropertyValue("--mygo-titlebar-inset-height");
    if (simulateMacInset && !prevLeft) {
      rootStyle.setProperty("--mygo-titlebar-inset-left", "78px");
      rootStyle.setProperty("--mygo-titlebar-inset-height", "38px");
      void document.body.offsetHeight;
    }

    const violations = [];
    const locale = (document.documentElement.lang || "en").trim();
    const isRTL = (document.documentElement.dir || "").toLowerCase() === "rtl";
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    const dpr = window.devicePixelRatio || 1;
    const hasModal = document.querySelectorAll(FOREGROUND_MODAL_SELECTOR).length > 0;

    function add(rule, severity, el, message, detail, rectOverride) {
      const r = rectOverride || (el ? el.getBoundingClientRect() : { left: 0, top: 0, width: vw, height: vh });
      violations.push({
        rule,
        severity,
        selector: typeof el === "string" ? el : (el ? buildSelector(el) : "document"),
        message,
        detail: detail || "",
        rect: {
          x: Math.max(0, Math.round(r.left)),
          y: Math.max(0, Math.round(r.top)),
          width: Math.max(1, Math.round(r.width)),
          height: Math.max(1, Math.round(r.height)),
        },
      });
    }

    try {
      // 0a. Document-level horizontal overflow
      if (document.documentElement.scrollWidth > vw + 1) {
        add(
          "viewport-overflow",
          "error",
          document.documentElement,
          `Document scrollWidth (${document.documentElement.scrollWidth}px) exceeds viewport (${vw}px)`,
          "",
          { left: Math.max(0, vw - 120), top: 0, width: 120, height: vh }
        );
      }

      // 0b. Stylesheet-level checks (undefined vars, bare :focus)
      for (const sf of inspectStylesheetsOnce()) {
        add(sf.rule, sf.severity, sf.selector, sf.message, sf.detail, { left: 0, top: 0, width: vw, height: 60 });
      }

      // 0c. Focus-ring token contrast check (--focus-ring vs --bg-stage / --bg-chrome)
      const rootComp = getComputedStyle(document.documentElement);
      const focusRingCol = parseCssColorFromString(rootComp.getPropertyValue("--focus-ring"));
      const stageBgCol = parseCssColorFromString(rootComp.getPropertyValue("--bg-stage")) || getDefaultCanvasBg();
      if (focusRingCol) {
        const fcRatio = contrastRatio(blendColors(focusRingCol, stageBgCol), stageBgCol);
        if (fcRatio < 3.0) {
          add("focus-ring-color", "error", ":root", `Focus ring token contrast ${fcRatio.toFixed(2)}:1 < 3.0:1 against --bg-stage`, "", { left: 0, top: 0, width: 120, height: 44 });
        }
      }

      // 0d. Regional CJK font-family verification (P48)
      const lowLoc = locale.toLowerCase();
      if (lowLoc === "zh-hant" || lowLoc === "ja") {
        const bodyFont = getComputedStyle(document.body).fontFamily || "";
        const scIdx = bodyFont.indexOf("PingFang SC");
        const tcIdx = Math.min(
          ...[bodyFont.indexOf("PingFang TC"), bodyFont.indexOf("Hiragino"), bodyFont.indexOf("Noto Sans CJK TC"), bodyFont.indexOf("Noto Sans CJK JP")]
            .map((i) => (i === -1 ? 9999 : i))
        );
        if (scIdx !== -1 && scIdx < tcIdx) {
          add("cjk-font-stack", "warn", "body", `Locale "${locale}" prioritizes PingFang SC before native ${locale} font stack`, bodyFont.slice(0, 120), { left: 0, top: 0, width: 200, height: 40 });
        }
      }

      const allElements = Array.from(document.querySelectorAll("*")).filter((el) => {
        if (el.tagName === "HTML" || el.tagName === "BODY" || el.tagName === "SCRIPT" || el.tagName === "STYLE" || el.tagName === "LINK" || el.tagName === "META" || el.tagName === "TITLE" || el.tagName === "HEAD") {
          return false;
        }
        if (isPDFPageContent(el)) return false;
        return true;
      });

      const visibleMeta = new Map();
      for (const el of allElements) {
        const st = getComputedStyle(el);
        if (!isElementVisible(el, st)) continue;
        const rect = el.getBoundingClientRect();
        const clipped = getClippedRect(el);
        visibleMeta.set(el, { st, rect, clipped });
      }

      // 0e. Cross-pane header alignment (P04)
      if (!hasModal) {
        const topHeaders = [];
        for (const hSel of [".workspace-frame .subbar", ".workspace-frame .insp-bar", ".workspace-frame .topbar", ".set-stage .breadcrumb-bar"]) {
          for (const hEl of document.querySelectorAll(hSel)) {
            const hm = visibleMeta.get(hEl);
            if (!hm || hm.rect.top > 120) continue;
            topHeaders.push({ el: hEl, rect: hm.rect });
          }
        }
        if (topHeaders.length >= 2) {
          const baseBottom = topHeaders[0].rect.bottom;
          for (let i = 1; i < topHeaders.length; i++) {
            const diff = Math.abs(topHeaders[i].rect.bottom - baseBottom);
            if (diff > 1.5) {
              add("header-misalignment", "error", topHeaders[i].el, `Header bottom (${Math.round(topHeaders[i].rect.bottom)}px) misaligned with sibling pane header (${Math.round(baseBottom)}px)`, "", topHeaders[i].rect);
            }
          }
        }
      }

      // 0f. Open modal / drawer close button in header row & viewport fit (N1, P26-P28)
      for (const dlg of document.querySelectorAll(FOREGROUND_MODAL_SELECTOR)) {
        const dm = visibleMeta.get(dlg);
        if (!dm) continue;
        const btns = Array.from(dlg.querySelectorAll("button")).filter((b) => visibleMeta.has(b));
        const closeBtns = btns.filter(isCloseButton);
        if (closeBtns.length === 0) {
          add("missing-header-close-button", "error", dlg, "Modal/drawer has no visible close button", "", dm.rect);
        } else {
          const inHeader = closeBtns.some((cb) => {
            const cr = visibleMeta.get(cb).rect;
            const nearTop = cr.top <= dm.rect.top + 64 && cr.top >= dm.rect.top - 2;
            const insideRight = cr.right <= dm.rect.right + 1 && cr.left >= dm.rect.left - 1;
            const explicitHeader = cb.closest(".win-titlebar, .insp-bar, .modal-head, .dialog-head, .ui-dialog-header, .ui-drawer-header, .pal-top, .pal-head, .export-modal-head, .rail-top, header");
            return nearTop && insideRight && (Boolean(explicitHeader) || cr.top <= dm.rect.top + 48);
          });
          if (!inHeader) {
            const cbRect = visibleMeta.get(closeBtns[0]).rect;
            add("missing-header-close-button", "error", closeBtns[0], "Close button is not positioned inside the modal/drawer header row", "", cbRect);
          }
        }
        if (dm.rect.top < 6 || dm.rect.bottom > vh - 6) {
          add("viewport-overflow", "error", dlg, `Dialog/drawer (${Math.round(dm.rect.top)}..${Math.round(dm.rect.bottom)}) lacks 8px vertical viewport clearance (${vh}px)`, "", dm.rect);
        }
      }

      // 0g. Navigation active item uniqueness (P22 / S4)
      for (const nav of document.querySelectorAll(".rail-scroll, .set-nav")) {
        const nm = visibleMeta.get(nav);
        if (!nm || (hasModal && isBehindModalScrim(nav))) continue;
        const activeItems = Array.from(nav.querySelectorAll(".nav-row.active, [aria-current='page']")).filter((el) => visibleMeta.has(el));
        if (activeItems.length > 1) {
          add("multiple-active-nav", "error", activeItems[1], `${activeItems.length} active navigation items highlighted simultaneously`, "", visibleMeta.get(activeItems[1]).rect);
        }
      }

      // 0h. Duplicate action buttons in the same view (P35 / S2)
      const actionLabelMap = new Map();
      // Per-element checks
      for (const [el, meta] of visibleMeta.entries()) {
        const { st, rect, clipped } = meta;
        const inModalBypass = hasModal && isBehindModalScrim(el);
        if (inModalBypass) continue;

        const isSvgChild = el instanceof SVGElement && el.tagName.toLowerCase() !== "svg";
        if (isSvgChild) continue;

        const isCompletelyClipped = clipped.width <= 0.5 || clipped.height <= 0.5;
        const scrollContainer = isScrollContainer(st);
        const isEllipsis = st.textOverflow === "ellipsis" && (st.overflowX === "hidden" || st.overflowX === "clip");
        const isToolbar = el.matches("header, [role='toolbar'], .win-titlebar, .topbar, .subbar, .insp-bar, .reader-toolbar, .reader-tabstrip, .breadcrumb-bar, .statusbar, .ui-toolbar");

        // 1. Toolbar & tablist horizontal scrollbar / overflow + edge padding (P16 / R2 / N2 / components.md §3.14)
        if (el.getAttribute("role") === "tablist" && !isCompletelyClipped) {
          if (el.scrollWidth > el.clientWidth + 1) {
            add("tablist-overflow", "error", el, `Tablist overflows horizontally (${el.scrollWidth}px > ${el.clientWidth}px)`, "", rect);
          }
          const tabs = Array.from(el.querySelectorAll("[role='tab']")).filter((t) => visibleMeta.has(t));
          for (let ti = 0; ti < tabs.length - 1; ti++) {
            const tr1 = visibleMeta.get(tabs[ti]).rect;
            const tr2 = visibleMeta.get(tabs[ti + 1]).rect;
            const sameRow = Math.min(tr1.bottom, tr2.bottom) - Math.max(tr1.top, tr2.top) > 4;
            if (sameRow) {
              const gap = isRTL ? (tr1.left - tr2.right) : (tr2.left - tr1.right);
              if (gap < 3.5) {
                add("tablist-overflow", "warn", el, `Adjacent tabs separated by ${gap.toFixed(1)}px (< 4px minimum)`, "", rect);
                break;
              }
            }
          }
        }
        if (isToolbar && !isCompletelyClipped) {
          if (el.scrollWidth > el.clientWidth + 1) {
            add("toolbar-hscroll", "error", el, `Toolbar overflows horizontally (${el.scrollWidth}px > ${el.clientWidth}px)`, "", rect);
          } else if (st.overflowX === "auto" || st.overflowX === "scroll") {
            add("toolbar-hscroll", "warn", el, `Toolbar declares overflow-x: ${st.overflowX} instead of responsive collapse`, "", rect);
          }
          const tbKids = Array.from(el.children).filter((ch) => visibleMeta.has(ch));
          if (tbKids.length > 0 && el.matches(".topbar, .insp-bar, .reader-toolbar, .breadcrumb-bar, .ui-toolbar, [role='toolbar']")) {
            const last = tbKids[tbKids.length - 1];
            const lr = visibleMeta.get(last).rect;
            const endClearance = isRTL ? lr.left - rect.left : rect.right - lr.right;
            if (endClearance < 7.5 && lr.width > 0) {
              add("toolbar-edge-cramped", "warn", last, `Toolbar trailing control is only ${endClearance.toFixed(1)}px from container edge (< 8px)`, "", lr);
            }
            // Orphaned or consecutive dividers (P18)
            const isDiv = (c) => c.matches("hr, .divider, .tb-sep, .toolbar-sep, .ui-toolbar-divider, [role='separator']");
            for (let di = 0; di < tbKids.length; di++) {
              if (!isDiv(tbKids[di])) continue;
              if (di === 0 || di === tbKids.length - 1 || isDiv(tbKids[di - 1])) {
                add("orphaned-divider", "warn", tbKids[di], "Orphaned or consecutive divider inside toolbar", "", visibleMeta.get(tbKids[di]).rect);
              }
            }
          }
        }

        // 2. Overflow & clipping + premature truncation (L8 / §3.6 #6)
        if (!isCompletelyClipped && el.tagName !== "SVG" && el.tagName !== "CANVAS") {
          const hOver = el.scrollWidth > el.clientWidth + 1;
          const vOver = el.scrollHeight > el.clientHeight + 1;

          if (isEllipsis && hOver) {
            if (!hasTooltipAttr(el)) {
              add("ellipsis-no-tooltip", "warn", el, "Truncated ellipsis text lacks title/aria-label/tooltip", directText(el) || el.textContent.trim().slice(0, 80), rect);
            }
            // Premature truncation / ghost whitespace check
            if (el.parentElement && visibleMeta.has(el.parentElement)) {
              const pr = visibleMeta.get(el.parentElement).rect;
              const sibs = Array.from(el.parentElement.children).filter((ch) => ch !== el && ch.getBoundingClientRect().width > 0);
              let nextEdge = isRTL ? pr.left : pr.right;
              for (const s of sibs) {
                const sr = s.getBoundingClientRect(); // decorative (aria-hidden) neighbours take room too
                if (!isRTL && sr.left >= rect.right - 1 && sr.left < nextEdge) nextEdge = sr.left;
                if (isRTL && sr.right <= rect.left + 1 && sr.right > nextEdge) nextEdge = sr.right;
              }
              const spare = isRTL ? (rect.left - nextEdge) : (nextEdge - rect.right);
              if (spare > 16 && rect.width > 10) {
                add("premature-truncation", "warn", el, `Ellipsis truncation occurs with ${Math.round(spare)}px unused space (> 16px)`, directText(el).slice(0, 60), rect);
              }
            }
          } else if (!scrollContainer && (hOver || vOver)) {
            if ((st.overflowX === "hidden" || st.overflowX === "clip" || st.overflowY === "hidden" || st.overflowY === "clip") && hasDirectText(el)) {
              add("text-clipped-no-ellipsis", "error", el, `Text clipped without ellipsis (${el.scrollWidth}x${el.scrollHeight} > ${el.clientWidth}x${el.clientHeight})`, directText(el).slice(0, 80), rect);
            } else if (!isToolbar && st.overflowX !== "hidden" && st.overflowY !== "hidden") {
              // Visually hidden subtrees (screen-reader mirrors) are clipped to a pixel on purpose.
              const srOnly = el.closest(".sr-only, .visually-hidden, .ui-visually-hidden, .graph-sr-only");
              if (!srOnly && el.clientWidth > 0 && el.clientHeight > 0 && !(el.tagName === "INPUT" || el.tagName === "TEXTAREA")) {
                add("overflow-content", "error", el, `Element content overflows box (${el.scrollWidth}x${el.scrollHeight} > ${el.clientWidth}x${el.clientHeight})`, "", rect);
              }
            }
          }
        }

        // 2b. Placeholder pixel width truncation (L5 / §3.6 #5)
        if (!isCompletelyClipped && ((el.tagName === "INPUT" && !el.value && el.placeholder) || el.matches(".cmd-trigger .q-text"))) {
          const ph = el.tagName === "INPUT" ? el.placeholder : directText(el);
          if (ph) {
            const avail = el.tagName === "INPUT"
              ? el.clientWidth - (parseFloat(st.paddingLeft) || 0) - (parseFloat(st.paddingRight) || 0)
              : el.clientWidth;
            const measured = measureTextPx(ph, st.font);
            if (avail > 10 && measured > avail + 2) {
              add("placeholder-truncated", "warn", el, `Placeholder "${ph.slice(0, 40)}" (${Math.round(measured)}px) clipped in ${Math.round(avail)}px box`, ph, rect);
            }
          }
        }

        // 3. Extending past viewport or immediate non-clipping parent container
        if (!isCompletelyClipped && st.position !== "fixed") {
          let hasScrollAncestor = false;
          let p = el.parentElement;
          while (p && p !== document.documentElement) {
            const pm = visibleMeta.get(p);
            if (pm && (isScrollContainer(pm.st) || pm.st.overflowX === "hidden" || pm.st.overflowY === "hidden")) {
              hasScrollAncestor = true;
              break;
            }
            p = p.parentElement;
          }
          if (!hasScrollAncestor) {
            if (rect.left < -1 || rect.right > vw + 1 || rect.top < -1 || rect.bottom > vh + 1) {
              add("viewport-overflow", "error", el, `Element extends outside viewport (${Math.round(rect.left)},${Math.round(rect.top)}..${Math.round(rect.right)},${Math.round(rect.bottom)} vs ${vw}x${vh})`, "", clipped.width > 0 ? clipped : rect);
            }
          }
          const parent = el.parentElement;
          const pMeta = parent ? visibleMeta.get(parent) : null;
          if (pMeta && st.position !== "absolute" && pMeta.st.overflowX === "visible" && pMeta.st.overflowY === "visible" && parent !== document.body) {
            const pr = pMeta.rect;
            const ml = Math.max(0, -(parseFloat(st.marginLeft) || 0));
            const mr = Math.max(0, -(parseFloat(st.marginRight) || 0));
            const mt = Math.max(0, -(parseFloat(st.marginTop) || 0));
            const mb = Math.max(0, -(parseFloat(st.marginBottom) || 0));
            if (rect.left < pr.left - 2 - ml || rect.right > pr.right + 2 + mr || rect.top < pr.top - 2 - mt || rect.bottom > pr.bottom + 2 + mb) {
              add("container-overflow", "warn", el, `Child extends past parent container bounds`, buildSelector(parent), rect);
            }
          }
        }

        // 4. macOS title-bar inset overlap (0..78 x 0..38)
        if (!isCompletelyClipped && (isInteractive(el) || hasDirectText(el))) {
          const insetW = parseFloat(getComputedStyle(document.documentElement).getPropertyValue("--mygo-titlebar-inset-left")) || 0;
          const insetH = parseFloat(getComputedStyle(document.documentElement).getPropertyValue("--mygo-titlebar-inset-height")) || 0;
          if (insetW > 0 && insetH > 0) {
            const ix = Math.min(clipped.right, insetW) - Math.max(clipped.left, 0);
            const iy = Math.min(clipped.bottom, insetH) - Math.max(clipped.top, 0);
            if (ix > 1 && iy > 1 && !el.matches(".drawer-scrim, .dialog-scrim, .modal-scrim, .scrim, .ui-dialog-scrim, .ui-drawer-scrim")) {
              add("titlebar-inset-overlap", "error", el, `Overlaps macOS title-bar inset (${insetW}x${insetH})`, directText(el).slice(0, 60), rect);
            }
          }
        }

        // 4b. Sticky header opaque background check (L4 / §3.6 #7)
        if (!isCompletelyClipped && st.position === "sticky") {
          const bgCol = parseColor(st.backgroundColor);
          if (!bgCol || bgCol.a < 0.99) {
            add("sticky-transparent-bg", "error", el, `Sticky element lacks opaque background (alpha=${bgCol ? bgCol.a.toFixed(2) : "0"})`, "", rect);
          }
        }

        // 4c. Drag region child missing no-drag (P65)
        if (!isCompletelyClipped && isInteractive(el)) {
          const dragAncestor = el.closest("[style*='app-region']");
          const elDrag = st.webkitAppRegion || st.getPropertyValue("-webkit-app-region");
          if (elDrag === "drag") {
            add("drag-region-missing-nodrag", "error", el, "Interactive control inherits -webkit-app-region: drag without no-drag", "", rect);
          } else if (dragAncestor && !elDrag) {
            // Best-effort check when style attribute sets drag
            const pDrag = getComputedStyle(dragAncestor).webkitAppRegion || getComputedStyle(dragAncestor).getPropertyValue("-webkit-app-region");
            if (pDrag === "drag" && elDrag !== "no-drag") {
              add("drag-region-missing-nodrag", "error", el, "Interactive control inside drag region lacks no-drag", "", rect);
            }
          }
        }

        // 5. Touch target size < 24px
        if (!isCompletelyClipped && isInteractive(el)) {
          const disabled = el.hasAttribute("disabled") || el.getAttribute("aria-disabled") === "true";
          // Links printed inside a PDF page follow the paper's own text size (WCAG 2.5.8 inline exception).
          if (!disabled && !el.matches(".reader-link-hit") && (rect.width < 23.5 || rect.height < 23.5)) {
            add("touch-target-small", "warn", el, `Interactive target ${Math.round(rect.width)}x${Math.round(rect.height)}px < 24px`, "", rect);
          }
        }

        // 5b. Semantic checks: pill-used-as-button (L6), zero count badge (E1), RTL ellipsis abuse (P23), non-tabular nums (P50)
        if (!isCompletelyClipped) {
          if (el.tagName === "BUTTON" && (el.classList.contains("pill") || el.classList.contains("tag"))) {
            add("pill-used-as-button", "warn", el, "Interactive <button> styled with read-only pill/tag class", "", rect);
          }
          if ((el.classList.contains("nav-count") || el.getAttribute("data-ui") === "count-badge") && (el.textContent || "").trim() === "0") {
            add("zero-count-badge", "warn", el, "Zero count badge rendered instead of hidden", "", rect);
          }
          if (!isRTL && st.direction === "rtl" && st.textOverflow === "ellipsis") {
            add("rtl-ellipsis-abuse", "error", el, "direction: rtl used with text-overflow: ellipsis in non-RTL locale", "", rect);
          }
          if ((el.classList.contains("nav-count") || el.classList.contains("tnum") || el.matches("td.t-year")) &&
              !(st.fontVariantNumeric || "").includes("tabular-nums")) {
            add("non-tabular-numeric", "warn", el, "Numeric indicator missing font-variant-numeric: tabular-nums", "", rect);
          }
          if (el.matches("kbd, .kbd, .ui-keycap")) {
            const kSize = parseFloat(st.fontSize) || 0;
            if ((kSize > 0 && kSize < 11.5) || rect.height < 19.5) {
              add("keycap-too-small", "warn", el, `Keycap (${kSize.toFixed(1)}px font, ${Math.round(rect.height)}px height) below 12px / 20px minimum`, directText(el).slice(0, 20), rect);
            }
          }
          // Duplicate non-repeating action button label in same view (S2)
          if (el.tagName === "BUTTON" && !isRepeatingRow(el) && !el.closest(".vlist-window, .ui-list, .c-row, .ui-list-item, .list-row, .job-row, .sub-entry, .pal-row, table.compact-tbl, .nav-row-wrap, .rail-scroll, .ui-nav-list, .space-grid, .seg, .ui-seg, .prop-row, .ui-field-row, .sg-item")) {
            const btnTxt = (el.textContent || "").trim();
            if (btnTxt.length >= 3 && !/^[0-9+\-×✕←→▾]+$/.test(btnTxt)) {
              const prevBtn = actionLabelMap.get(btnTxt);
              if (prevBtn) {
                add("duplicate-action-button", "warn", el, `Duplicate visible button label "${btnTxt.slice(0, 40)}" in view`, buildSelector(prevBtn), rect);
              } else {
                actionLabelMap.set(btnTxt, el);
              }
            }
          }
        }

        // 6. Contrast (text >= 4.5:1 / large >= 3:1; non-text >= 3:1) & non-standard font weight (P48)
        if (!isCompletelyClipped) {
          const disabled = el.hasAttribute("disabled") || el.getAttribute("aria-disabled") === "true" || Boolean(el.closest("[aria-disabled='true'], :disabled"));
          if (disabled && el.matches("button.btn-primary, button.btn-danger, .ui-btn-primary, .ui-btn-danger")) {
            const op = parseFloat(st.opacity);
            if (Number.isFinite(op) && op < 0.85) {
              add("disabled-primary-contrast", "warn", el, `Disabled primary/danger button uses opacity ${op.toFixed(2)} instead of neutral disabled tokens`, directText(el).slice(0, 40), clipped);
            } else if (hasDirectText(el)) {
              const effBg = getEffectiveBackground(el);
              const fg = parseColor(st.color);
              if (fg && fg.a > 0.05) {
                const ratio = contrastRatio(blendColors(fg, effBg), effBg);
                if (ratio < 3.5) {
                  add("disabled-primary-contrast", "warn", el, `Disabled primary/danger contrast ${ratio.toFixed(2)}:1 < 3.5:1`, directText(el).slice(0, 40), clipped);
                }
              }
            }
          }
          if (!disabled) {
            const effBg = getEffectiveBackground(el);
            if (hasDirectText(el)) {
              const fw = parseInt(st.fontWeight, 10) || 400;
              if (!STANDARD_WEIGHTS.has(fw)) {
                add("nonstandard-font-weight", "warn", el, `Non-standard font-weight ${fw} (expected 400/500/600)`, directText(el).slice(0, 40), clipped);
              }
              const fg = parseColor(st.color);
              if (fg && fg.a > 0.05) {
                const blendedFg = blendColors(fg, effBg);
                const ratio = contrastRatio(blendedFg, effBg);
                const fontSize = parseFloat(st.fontSize) || 13;
                const isLarge = fontSize >= 24 || (fontSize >= 18.67 && fw >= 700);
                const minRatio = isLarge ? 3.0 : 4.5;
                if (ratio < minRatio) {
                  add("contrast-text", "error", el, `Text contrast ${ratio.toFixed(2)}:1 < ${minRatio}:1 (font ${fontSize}px/${fw})`, directText(el).slice(0, 60), clipped);
                }
              }
            }
            const isFormOrCheck = el.tagName === "INPUT" || el.tagName === "SELECT" || el.tagName === "TEXTAREA" ||
              el.getAttribute("role") === "switch" || el.getAttribute("role") === "checkbox" || el.getAttribute("role") === "radio" ||
              el.classList.contains("switch") || el.classList.contains("arm-switch") || el.classList.contains("row-check");
            const isIconOnlyBtn = isInteractive(el) && !(el.textContent && el.textContent.trim()) && Boolean(el.querySelector("svg"));
            if (isFormOrCheck || isIconOnlyBtn) {
              const parentBg = el.parentElement ? getEffectiveBackground(el.parentElement) : getDefaultCanvasBg();
              const bgCol = parseColor(st.backgroundColor);
              const borderCol = parseColor(st.borderTopColor);
              const bw = parseFloat(st.borderTopWidth) || 0;
              if (isFormOrCheck || (bw >= 1 && borderCol && borderCol.a > 0.1) || (bgCol && bgCol.a > 0.2)) {
                let bestRatio = 0;
                if (bgCol && bgCol.a > 0.1) {
                  bestRatio = Math.max(bestRatio, contrastRatio(blendColors(bgCol, parentBg), parentBg));
                }
                if (bw >= 0.5 && borderCol && borderCol.a > 0.1) {
                  bestRatio = Math.max(bestRatio, contrastRatio(blendColors(borderCol, parentBg), parentBg));
                }
                if (isIconOnlyBtn) {
                  const svg = el.querySelector("svg");
                  if (svg) {
                    const icCol = parseColor(getComputedStyle(svg).color);
                    if (icCol && icCol.a > 0.1) {
                      // The glyph sits on its own parent's backdrop (e.g. the accent-filled
                      // .ui-row-check-box inside a transparent button), not on the button's.
                      const icBg = svg.parentElement ? getEffectiveBackground(svg.parentElement) : effBg;
                      bestRatio = Math.max(bestRatio, contrastRatio(blendColors(icCol, icBg), icBg));
                    }
                  }
                }
                if (bestRatio > 0 && bestRatio < 3.0) {
                  add("contrast-nontext", "error", el, `Control non-text contrast ${bestRatio.toFixed(2)}:1 < 3.0:1`, "", clipped);
                }
              }
            }
          }
        }

        // 7. CJK name order, lone dash, venue format, untranslated keys, US dates & raw IDs
        if (!isCompletelyClipped) {
          if (el.matches(".c-meta, .c-authors, .insp-authors, .paper-authors, td.t-authors, .sub-entry-authors, [data-authors]")) {
            const authorTxt = (el.textContent || "").trim();
            if (authorTxt === "—" || authorTxt === "-" || authorTxt === "N/A") {
              add("lone-dash-placeholder", "warn", el, `Lone placeholder "${authorTxt}" rendered for empty authors`, "", clipped);
            } else if (CJK_GIVEN_FIRST_RE.test(authorTxt)) {
              add("cjk-name-order", "error", el, `CJK author name rendered given-first with space: "${authorTxt.slice(0, 60)}"`, authorTxt.slice(0, 120), clipped);
            }
          }
          if (el.matches(".c-venue, .list-badge")) {
            const fam = (st.fontFamily || "").toLowerCase();
            if (fam.includes("mono") || fam.includes("menlo") || fam.includes("consolas")) {
              add("venue-bad-format", "warn", el, "Venue badge uses monospace font instead of UI sans font", st.fontFamily.slice(0, 60), clipped);
            }
          }
        }

        if (!isCompletelyClipped && hasDirectText(el)) {
          const txt = directText(el);
          if (txt && !isExcludedPaperData(el)) {
            if (I18N_KEY_RE.test(txt) && !/^https?:\/\//.test(txt)) {
              add("untranslated-text", "error", el, `Possible untranslated key or template artifact: "${txt.slice(0, 60)}"`, txt.slice(0, 120), clipped);
            } else if (locale && !locale.toLowerCase().startsWith("en")) {
              const words = txt.split(/[\s/·,:;()[\]!?—-]+/).filter(Boolean);
              let engCount = 0;
              for (const w of words) {
                const lw = w.toLowerCase();
                if (ACRO_ALLOW.has(lw)) continue;
                // "Paper" is the established German loanword (used throughout de.json), not an untranslated English word.
                if (LOCALE_LOANWORDS[loc2(locale)]?.has(lw)) continue;
                if (/^[a-z]{2,}$/i.test(w) && ENGLISH_STOP_PHRASE_RE.test(w)) {
                  ENGLISH_STOP_PHRASE_RE.lastIndex = 0;
                  engCount++;
                }
              }
              if (engCount >= 2) {
                add("untranslated-text", "warn", el, `English UI phrase visible in locale "${locale}": "${txt.slice(0, 60)}"`, txt.slice(0, 120), clipped);
              }
              if (US_DATE_RE.test(txt)) {
                add("us-date-in-non-us-locale", "warn", el, `US-style MM/DD/YYYY date visible in locale "${locale}": "${txt.slice(0, 40)}"`, txt, clipped);
              }
            }

            if (RAW_UUID_RE.test(txt) || RAW_ACTION_ID_RE.test(txt) || (RAW_HEX_RE.test(txt) && !el.closest("[data-allow-hash]"))) {
              add("raw-id-visible", "warn", el, `Raw ID or internal identifier visible: "${txt.slice(0, 60)}"`, txt.slice(0, 120), clipped);
            }
          }
        }
      }

      // 8. Sibling overlap & cramped spacing
      for (const [parent, pMeta] of visibleMeta.entries()) {
        if (hasModal && isBehindModalScrim(parent)) continue;
        const children = Array.from(parent.children).filter((ch) => visibleMeta.has(ch));
        if (children.length < 2) continue;

        const flowKids = children.filter((ch) => {
          const s = visibleMeta.get(ch).st;
          return s.position !== "absolute" && s.position !== "fixed";
        });

        for (let i = 0; i < flowKids.length; i++) {
          const a = flowKids[i];
          const am = visibleMeta.get(a);
          if (am.clipped.width <= 1 || am.clipped.height <= 1) continue;
          const aRelevant = isInteractive(a) || hasDirectText(a);
          if (!aRelevant) continue;
          for (let j = i + 1; j < flowKids.length; j++) {
            const b = flowKids[j];
            const bm = visibleMeta.get(b);
            if (bm.clipped.width <= 1 || bm.clipped.height <= 1) continue;
            if (!isInteractive(b) && !hasDirectText(b)) continue;
            const ix = Math.min(am.rect.right, bm.rect.right) - Math.max(am.rect.left, bm.rect.left);
            const iy = Math.min(am.rect.bottom, bm.rect.bottom) - Math.max(am.rect.top, bm.rect.top);
            if (ix > 2 && iy > 2) {
              add("overlap", "error", a, `Sibling element overlaps ${buildSelector(b)} by ${Math.round(ix)}x${Math.round(iy)}px`, "", am.rect);
              break;
            }
          }
        }

        const disp = pMeta.st.display;
        const isSegOrTabs = parent.classList.contains("seg") || parent.classList.contains("ui-seg") ||
          parent.classList.contains("insp-tabs") || parent.classList.contains("ui-tabs") ||
          parent.classList.contains("reader-tabs") || parent.classList.contains("reader-tabstrip") ||
          parent.classList.contains("btn-group") || parent.classList.contains("rail-scroll") ||
          parent.classList.contains("ui-nav-list") ||
          parent.classList.contains("pal-body") || parent.classList.contains("vlist");
        if (!isSegOrTabs && (disp === "flex" || disp === "inline-flex" || disp === "grid" || disp === "inline-grid")) {
          const interactiveKids = flowKids.filter((ch) => isInteractive(ch));
          if (interactiveKids.length >= 2) {
            for (let i = 0; i < interactiveKids.length - 1; i++) {
              const r1 = visibleMeta.get(interactiveKids[i]).rect;
              const r2 = visibleMeta.get(interactiveKids[i + 1]).rect;
              const sameRow = Math.min(r1.bottom, r2.bottom) - Math.max(r1.top, r2.top) > 4;
              const sameCol = Math.min(r1.right, r2.right) - Math.max(r1.left, r2.left) > 4;
              const dist = sameRow
                ? (isRTL ? r1.left - r2.right : r2.left - r1.right)
                : (sameCol ? r2.top - r1.bottom : 999);
              if (dist >= 0 && dist < 4) {
                add("cramped-spacing", "warn", parent, `Adjacent controls separated by ${dist.toFixed(1)}px (< 4px minimum spacing token)`, "", pMeta.rect);
                break;
              }
            }
          }
        }

        if (parent.matches(".card, .sg-group, .warn-box, .hit-box, .modal, .dialog, .palette, .empty-stage")) {
          const pl = parseFloat(pMeta.st.paddingLeft) || 0;
          const pr = parseFloat(pMeta.st.paddingRight) || 0;
          const pt = parseFloat(pMeta.st.paddingTop) || 0;
          const pb = parseFloat(pMeta.st.paddingBottom) || 0;
          if (Math.min(pl, pr, pt, pb) < 4 && (hasDirectText(parent) || flowKids.every((ch) => {
            const cst = visibleMeta.get(ch).st;
            return (parseFloat(cst.paddingLeft) || 0) < 4 && (parseFloat(cst.paddingTop) || 0) < 4;
          }))) {
            add("cramped-spacing", "warn", parent, `Container padding (${pt}/${pr}/${pb}/${pl}px) below 4px minimum token`, "", pMeta.rect);
          }
        }
      }

      // 9. Misalignment across row/field/list groups
      const groupSelectors = [".rail-scroll", ".ui-nav-list", ".vlist", ".vlist-window", ".ui-list", ".prop-grid", ".ui-prop-list", ".sg-group", ".shortcut-list", "table.compact-tbl tbody"];
      for (const gSel of groupSelectors) {
        for (const group of document.querySelectorAll(gSel)) {
          const gm = visibleMeta.get(group);
          if (!gm || (hasModal && isBehindModalScrim(group))) continue;
          const byKind = new Map();
          let sectionIdx = 0;
          for (const r of Array.from(group.children)) {
            if (!visibleMeta.has(r)) continue;
            if (r.classList.contains("rail-group-hd")) {
              sectionIdx++;
              continue;
            }
            if (r.classList.contains("sub") || r.querySelector(".nav-tree-pad, .ui-nav-indent-1, .ui-nav-indent-2, .ui-nav-indent-3, .ui-nav-indent-4")) continue;
            const kind = `${sectionIdx}:${r.tagName}.${r.classList[0] || ""}`;
            if (!byKind.has(kind)) byKind.set(kind, []);
            byKind.get(kind).push(r);
          }
          for (const rows of byKind.values()) {
            if (rows.length < 2) continue;
            const edgeCol0 = [];
            const edgeCol1 = [];
            for (const row of rows) {
              const cells = Array.from(row.children).filter((c) => visibleMeta.has(c));
              if (cells.length >= 1) {
                const r0 = visibleMeta.get(cells[0]).rect;
                edgeCol0.push({ el: cells[0], edge: isRTL ? r0.right : r0.left, rect: r0 });
              }
              if (cells.length >= 2) {
                const r1 = visibleMeta.get(cells[1]).rect;
                edgeCol1.push({ el: cells[1], edge: isRTL ? r1.right : r1.left, rect: r1 });
              }
            }
            const cols = (gSel === ".sg-group" || gSel === ".shortcut-list") ? [edgeCol0] : [edgeCol0, edgeCol1];
            for (const col of cols) {
              if (col.length < 2) continue;
              const base = col[0].edge;
              for (let k = 1; k < col.length; k++) {
                const diff = Math.abs(col[k].edge - base);
                if (diff > 1.5 && diff < 24) {
                  add("misalignment", "warn", col[k].el, `Cell inline-start edge misaligned by ${diff.toFixed(1)}px (> 1px) within ${gSel}`, "", col[k].rect);
                  break;
                }
              }
            }
          }
        }
      }

      // 9b. Key-value / setting row checks: top-alignment (D1), label wrapping (D2), label/value collision (P11/P12/P39)
      const kvRows = document.querySelectorAll(".prop-row, .kv-row, .sg-row, .sg-item, .card-field, .detail-row, .ui-field-row");
      for (const row of kvRows) {
        const rm = visibleMeta.get(row);
        if (!rm || (hasModal && isBehindModalScrim(row))) continue;
        const cells = Array.from(row.children).filter((c) => visibleMeta.has(c));
        if (cells.length < 2) continue;
        const label = cells[0];
        const value = cells[1];
        const lm = visibleMeta.get(label);
        const vm = visibleMeta.get(value);
        if (!lm || !vm) continue;

        const sameHorizBand = Math.min(lm.rect.bottom, vm.rect.bottom) - Math.max(lm.rect.top, vm.rect.top) > 4;
        if (sameHorizBand) {
          const gap = isRTL ? (lm.rect.left - vm.rect.right) : (vm.rect.left - lm.rect.right);
          const minGap = row.matches(".sg-item, .sg-row") ? 12 : 4;
          if (gap < minGap) {
            add("label-value-collision", "error", row, `Label and value gap (${gap.toFixed(1)}px) < ${minGap}px minimum`, "", rm.rect);
          }
        }

        if (label.matches(".prop-k, .ui-field-label")) {
          const lh = parseFloat(lm.st.lineHeight) || (parseFloat(lm.st.fontSize) || 12) * 1.4;
          if (lm.rect.height > lh * 1.45) {
            add("label-wrapped", "warn", label, `Property label wraps onto multiple lines (${Math.round(lm.rect.height)}px > ${Math.round(lh)}px)`, (label.textContent || "").trim().slice(0, 40), lm.rect);
          }
        }

        if (row.matches(".prop-row, .kv-row, .card-field, .detail-row, .ui-field-row")) {
          const lh = parseFloat(vm.st.lineHeight) || (parseFloat(vm.st.fontSize) || 13) * 1.4;
          // A genuinely stacked row (narrow prop lists) has the label entirely above its value AND both start at the
          // same inline-start edge. A value pushed below a side-by-side label, or a label offset sideways, still reports.
          const startEdgeDelta = isRTL ? lm.rect.right - vm.rect.right : lm.rect.left - vm.rect.left;
          const labelStackedAbove = lm.rect.bottom <= vm.rect.top + 1 && Math.abs(startEdgeDelta) <= 2;
          // Baseline rows line up the first lines of text by definition, even when a boxed control sits higher.
          const baselineAligned = getComputedStyle(row).alignItems === "baseline";
          if (vm.rect.height > lh * 1.45 && Math.abs(lm.rect.top - vm.rect.top) > 2 && !labelStackedAbove && !baselineAligned) {
            add("label-not-top-aligned", "warn", label, `Label top (${Math.round(lm.rect.top)}px) not top-aligned with multi-line value (${Math.round(vm.rect.top)}px)`, "", rm.rect);
          }
        }
      }

      // 9c. List title inline-start edge alignment within virtual/standard lists (L2 / components.md §5)
      for (const listHost of document.querySelectorAll(".vlist-window, .ui-list")) {
        const lhm = visibleMeta.get(listHost);
        if (!lhm || (hasModal && isBehindModalScrim(listHost))) continue;
        const titles = Array.from(listHost.querySelectorAll(".c-title, .ui-list-title")).filter((t) => visibleMeta.has(t));
        if (titles.length < 2) continue;
        const baseEdge = isRTL ? visibleMeta.get(titles[0]).rect.right : visibleMeta.get(titles[0]).rect.left;
        for (let ti = 1; ti < titles.length; ti++) {
          const tr = visibleMeta.get(titles[ti]).rect;
          const edge = isRTL ? tr.right : tr.left;
          const diff = Math.abs(edge - baseEdge);
          if (diff > 1.5 && diff < 24) {
            add("misalignment", "warn", titles[ti], `List item title start edge misaligned by ${diff.toFixed(1)}px (> 1px)`, "", tr);
            break;
          }
        }
      }

      // 10. Focus ring color, clipped focus ring & dialog shell focus probe (P57 / components.md §1)
      const prevActive = document.activeElement;
      for (const dlgShell of document.querySelectorAll("[role='dialog'][tabindex='-1'], .dialog-panel[tabindex='-1'], .ui-dialog[tabindex='-1']")) {
        const dsm = visibleMeta.get(dlgShell);
        if (!dsm) continue;
        try {
          dlgShell.focus({ preventScroll: true });
          const dst = getComputedStyle(dlgShell);
          if (dst.outlineStyle !== "none" && parseFloat(dst.outlineWidth) >= 1) {
            add("dialog-shell-focus-ring", "warn", dlgShell, `Dialog shell [tabindex="-1"] draws default focus outline (${dst.outlineWidth} ${dst.outlineStyle})`, "", dsm.rect);
          }
        } catch {
          // ignore
        }
      }
      const probeSelectors = ["button:not(:disabled)", ".nav-row", "[role='tab']", ".ui-toggle:not(:disabled)", "input:not([type='hidden']):not(:disabled)", "select:not(:disabled)"];
      for (const pSel of probeSelectors) {
        const candidates = Array.from(document.querySelectorAll(pSel)).filter((el) => {
          const m = visibleMeta.get(el);
          return m && m.clipped.width > 4 && m.clipped.height > 4 && !(hasModal && isBehindModalScrim(el));
        });
        if (candidates.length === 0) continue;
        const target = candidates[0];
        try {
          target.focus({ preventScroll: true });
        } catch {
          continue;
        }
        if (document.activeElement === target && target.matches(":focus-visible")) {
          const targetSt = getComputedStyle(target);
          const ringEl = (targetSt.outlineStyle === "none" && target.closest(".ui-search")) || target;
          const fst = ringEl === target ? targetSt : getComputedStyle(ringEl);
          const ringMeta = visibleMeta.get(ringEl) || visibleMeta.get(target);
          const olStyle = fst.outlineStyle;
          const olWidth = parseFloat(fst.outlineWidth) || 0;
          const olOffset = parseFloat(fst.outlineOffset) || 0;
          const olColor = parseColor(fst.outlineColor);
          const bs = fst.boxShadow || "";
          const hasRing = (olStyle !== "none" && olWidth >= 1 && olColor && olColor.a > 0.1) || (bs && bs !== "none");
          if (!hasRing) {
            add("focus-ring-color", "error", target, "Focused control has no visible :focus-visible outline or ring", "", ringMeta.rect);
          } else if (olStyle !== "none" && olWidth >= 1 && olColor) {
            const pBg = ringEl.parentElement ? getEffectiveBackground(ringEl.parentElement) : getDefaultCanvasBg();
            const ratio = contrastRatio(blendColors(olColor, pBg), pBg);
            if (ratio < 3.0) {
              add("focus-ring-color", "error", target, `Focus ring contrast ${ratio.toFixed(2)}:1 < 3.0:1`, "", ringMeta.rect);
            }
            if (olOffset >= 0) {
              const ringPad = olWidth + olOffset;
              let anc = ringEl.parentElement;
              while (anc && anc !== document.documentElement) {
                const ast = getComputedStyle(anc);
                if (ast.overflowX !== "visible" || ast.overflowY !== "visible") {
                  // A real Tab scrolls a partly visible control flush against the nearest edge of its
                  // scroll container (honouring scroll-padding / scroll-margin). Reproduce that, measure
                  // against the container's inner box, then restore every scroll position. Containers
                  // that clip (hidden / clip) cannot scroll, so they are measured as they are.
                  const saved = [];
                  for (let n = ringEl.parentElement; n; n = n.parentElement) {
                    if (n.scrollTop || n.scrollLeft || n.scrollHeight > n.clientHeight || n.scrollWidth > n.clientWidth) {
                      saved.push([n, n.scrollTop, n.scrollLeft]);
                    }
                  }
                  const scrollable = /(auto|scroll)/.test(ast.overflowX + ast.overflowY);
                  try {
                    if (scrollable) ringEl.scrollIntoView({ block: "nearest", inline: "nearest" });
                    const tr = ringEl.getBoundingClientRect();
                    const ar = anc.getBoundingClientRect();
                    const il = ar.left + anc.clientLeft;
                    const it = ar.top + anc.clientTop;
                    const ir = il + anc.clientWidth;
                    const ib = it + anc.clientHeight;
                    if (tr.left - ringPad < il - 0.5 || tr.right + ringPad > ir + 0.5 ||
                        tr.top - ringPad < it - 0.5 || tr.bottom + ringPad > ib + 0.5) {
                      add("focus-ring-clipped", "warn", target, `Outer focus ring (${ringPad}px) clipped by ${buildSelector(anc)}`, "", ringMeta.rect);
                    }
                  } finally {
                    for (const [n, st, sl] of saved) {
                      n.scrollTop = st;
                      n.scrollLeft = sl;
                    }
                  }
                  break;
                }
                anc = anc.parentElement;
              }
            }
          }
        }
      }
      if (prevActive && typeof prevActive.focus === "function" && prevActive.isConnected) {
        try {
          prevActive.focus({ preventScroll: true });
        } catch {
          // ignore
        }
      } else if (document.activeElement && typeof document.activeElement.blur === "function") {
        document.activeElement.blur();
      }

      // 11. Sticky 1px bleed check (L4 / §3.6 #7)
      for (const sc of document.querySelectorAll(".vlist-scroll, .table-wrap")) {
        const sm = visibleMeta.get(sc);
        if (!sm || (hasModal && isBehindModalScrim(sc))) continue;
        if (sc.scrollHeight <= sc.clientHeight + 60) continue;
        const savedTop = sc.scrollTop;
        try {
          sc.scrollTop = Math.min(50, sc.scrollHeight - sc.clientHeight);
          const stickyHead = sc.querySelector("thead th, [style*='sticky']");
          const topBound = stickyHead ? stickyHead.getBoundingClientRect().bottom : sm.rect.top;
          const rows = sc.querySelectorAll("tbody tr, .c-row, .list-row, .ui-list-item");
          for (const r of rows) {
            const rr = r.getBoundingClientRect();
            const peek = rr.bottom - topBound;
            if (peek > 0.4 && peek < 3.5 && rr.top < topBound) {
              add("sticky-bleed", "warn", sc, `Row sliver (${peek.toFixed(1)}px) bleeds below sticky top edge after scroll`, "", sm.rect);
              break;
            }
          }
        } finally {
          sc.scrollTop = savedTop;
        }
      }
    } finally {
      if (simulateMacInset && !prevLeft) {
        rootStyle.removeProperty("--mygo-titlebar-inset-left");
        rootStyle.removeProperty("--mygo-titlebar-inset-height");
      }
    }

    return {
      view: viewName,
      locale,
      dir: isRTL ? "rtl" : "ltr",
      viewport: { width: vw, height: vh, dpr },
      violationCount: violations.length,
      violations,
    };
  }

  window.__armariUiLint = runAudit;
})();
