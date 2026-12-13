import { describe, expect, test } from "bun:test";
import { ACTION_TABLE } from "../api/actions.gen";
import {
  canonicalShortcutKey,
  createActionRegistry,
  eventToAcceleratorString,
  formatConfigAccelerator,
  formatShortcut,
  isInteractiveTarget,
  matchesShortcut,
  parseAccelerator,
  resolveActionKeymap,
} from "./keyboard";
import { buildHighlightSlices, sanitizePaperText } from "./sanitizer";
import { computeVirtualWindow, shouldLoadMore } from "./virtualList";

describe("keyboard action registry", () => {
  test("formats macOS and Windows/Linux shortcuts without raw arrow names", () => {
    expect(formatShortcut({ mod: true, key: "k" }, "mac")).toBe("⌘K");
    expect(formatShortcut({ mod: true, shift: true, key: "a" }, "mac")).toBe("⌘⇧A");
    expect(formatShortcut({ mod: true, key: "k" }, "win")).toBe("Ctrl+K");
    expect(formatShortcut({ mod: true, shift: true, key: "a" }, "linux")).toBe("Ctrl+Shift+A");
    expect(formatShortcut({ meta: true, shift: true, key: "p" }, "win")).toBe("Win+Shift+P");
    expect(formatShortcut({ meta: true, shift: true, key: "p" }, "linux")).toBe("Super+Shift+P");
    expect(formatShortcut({ key: "ArrowLeft" }, "mac")).toBe("←");
    expect(formatShortcut({ key: "ArrowRight" }, "linux")).toBe("→");
    expect(
      formatShortcut({ key: "ArrowDown" }, "mac", {
        keyUp: () => "Up",
        keyDown: () => "Down",
        keyEnter: () => "Return",
        keyEscape: () => "Esc",
      }),
    ).toBe("Down");
  });

  test("executes matching shortcut and skips non-mod keys on overlays or focused interactive controls", () => {
    const reg = createActionRegistry();
    let paletteCount = 0;
    let navCount = 0;
    let enterCount = 0;

    reg.register({
      id: "palette.toggle",
      title: () => "Command Palette",
      category: "navigation",
      hidden: true,
      shortcut: { mod: true, key: "k" },
      run: () => {
        paletteCount += 1;
      },
    });
    reg.register({
      id: "list.next",
      title: () => "Next Paper",
      category: "paper",
      shortcut: { key: "j" },
      aliases: [{ key: "ArrowDown" }],
      run: () => {
        navCount += 1;
      },
    });
    reg.register({
      id: "list.open",
      title: () => "Open Reader",
      category: "paper",
      shortcut: { key: "Enter" },
      run: () => {
        enterCount += 1;
      },
    });

    let prevented = false;
    const modK = {
      key: "k",
      metaKey: true,
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      target: null,
      preventDefault: () => {
        prevented = true;
      },
    } as unknown as KeyboardEvent;

    expect(reg.handleKeyDown(modK, "mac", false)).toBe(true);
    expect(prevented).toBe(true);
    expect(paletteCount).toBe(1);

    // Focused <button> must never lose Enter or ArrowDown to global single-key shortcuts.
    const buttonTarget = {
      tagName: "BUTTON",
      isContentEditable: false,
      closest: () => buttonTarget,
      getAttribute: () => null,
    } as unknown as EventTarget;
    expect(isInteractiveTarget(buttonTarget)).toBe(true);

    // Non-interactive <div>/<span role="none"> without interactive ancestor returns false.
    const plainTarget = {
      tagName: "DIV",
      isContentEditable: false,
      closest: () => null,
    } as unknown as EventTarget;
    expect(isInteractiveTarget(plainTarget)).toBe(false);

    const roleButtonChild = {
      tagName: "SPAN",
      isContentEditable: false,
      closest: (sel: string) => (sel.includes('[role="button"]') ? plainTarget : null),
    } as unknown as EventTarget;
    expect(isInteractiveTarget(roleButtonChild)).toBe(true);
    const enterOnButton = {
      key: "Enter",
      metaKey: false,
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      target: buttonTarget,
      preventDefault: () => {},
    } as unknown as KeyboardEvent;
    expect(reg.handleKeyDown(enterOnButton, "mac", false)).toBe(false);
    expect(enterCount).toBe(0);

    // Mod+K still works inside a focused button.
    const modKOnButton = { ...modK, target: buttonTarget, preventDefault: () => {} } as unknown as KeyboardEvent;
    expect(reg.handleKeyDown(modKOnButton, "mac", false)).toBe(true);
    expect(paletteCount).toBe(2);

    // Overlay guard blocks single-key actions; alias ArrowDown works outside overlays/buttons.
    const arrowDown = {
      key: "ArrowDown",
      metaKey: false,
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      target: null,
      preventDefault: () => {},
    } as unknown as KeyboardEvent;
    expect(reg.handleKeyDown(arrowDown, "mac", true)).toBe(false);
    expect(navCount).toBe(0);

    expect(reg.handleKeyDown(arrowDown, "mac", false)).toBe(true);
    expect(navCount).toBe(1);
  });

  test("single action table resolves ui.keymap overrides, swaps, unbinds, and detects conflicts", () => {
    const defMac = resolveActionKeymap(ACTION_TABLE, undefined, "mac");
    expect(defMac.conflicts).toHaveLength(0);
    expect(defMac.invalid).toHaveLength(0);
    expect(defMac.bindings["cite.quickPaste"]?.accelerator).toBe("CmdOrCtrl+Shift+P");

    // Override colliding with another action's default key (Cmd+K vs palette.toggle CmdOrCtrl+K).
    const clash = resolveActionKeymap(ACTION_TABLE, { "import.open": "Cmd+k" }, "mac");
    expect(clash.conflicts).toHaveLength(1);
    expect(clash.conflicts[0]?.actionIds).toContain("import.open");
    expect(clash.conflicts[0]?.actionIds).toContain("palette.toggle");

    // Alias collision (ArrowDown vs library.next alias).
    const aliasClash = resolveActionKeymap(ACTION_TABLE, { "theme.cycle": "ArrowDown" }, "linux");
    expect(aliasClash.conflicts).toHaveLength(1);
    expect(aliasClash.conflicts[0]?.actionIds).toContain("theme.cycle");
    expect(aliasClash.conflicts[0]?.actionIds).toContain("library.next");

    // Swapping two actions' shortcuts and unbinding another produces 0 conflicts.
    const swap = resolveActionKeymap(
      ACTION_TABLE,
      {
        "palette.toggle": "CmdOrCtrl+I",
        "import.open": "CmdOrCtrl+K",
        "theme.cycle": "Alt+Shift+T",
        "sidebar.toggle": "",
      },
      "mac",
    );
    expect(swap.conflicts).toHaveLength(0);
    expect(swap.invalid).toHaveLength(0);
    expect(swap.bindings["sidebar.toggle"]?.unbound).toBe(true);
    expect(swap.bindings["theme.cycle"]?.accelerator).toBe("Alt+Shift+T");

    // Applying keymap updates ActionRegistry dispatch dynamically.
    const reg = createActionRegistry();
    let themeCount = 0;
    reg.register({
      id: "theme.cycle",
      title: () => "Cycle theme",
      category: "view",
      run: () => {
        themeCount += 1;
      },
    });
    reg.applyKeymap(ACTION_TABLE, { "theme.cycle": "Alt+Shift+T" }, "mac");
    const ev = {
      key: "T",
      metaKey: false,
      ctrlKey: false,
      altKey: true,
      shiftKey: true,
      target: null,
      preventDefault: () => {},
    } as unknown as KeyboardEvent;
    expect(reg.handleKeyDown(ev, "mac", false)).toBe(true);
    expect(themeCount).toBe(1);

    // IME composition events must never fire actions.
    expect(
      reg.handleKeyDown({ ...ev, isComposing: true } as unknown as KeyboardEvent, "mac", false),
    ).toBe(false);
    expect(
      reg.handleKeyDown({ ...ev, keyCode: 229 } as unknown as KeyboardEvent, "mac", false),
    ).toBe(false);
    expect(themeCount).toBe(1);
  });

  test("shared Go/TS accelerator fixtures, platform formatting, and macOS Option code capture", () => {
    const fixtures: Array<{
      raw: string;
      platform: "mac" | "win" | "linux";
      wantCanonical: string;
      wantFormatted: string;
    }> = [
      { raw: "Mod+K", platform: "mac", wantCanonical: "Super+k", wantFormatted: "CmdOrCtrl+K" },
      { raw: "Mod+K", platform: "linux", wantCanonical: "Ctrl+k", wantFormatted: "CmdOrCtrl+K" },
      { raw: "Super+Shift+P", platform: "win", wantCanonical: "Super+Shift+p", wantFormatted: "Win+Shift+P" },
      { raw: "Win+Shift+P", platform: "linux", wantCanonical: "Super+Shift+p", wantFormatted: "Super+Shift+P" },
      { raw: "Cmd+Shift+P", platform: "mac", wantCanonical: "Super+Shift+p", wantFormatted: "CmdOrCtrl+Shift+P" },
      { raw: "Ctrl+PrintScreen", platform: "linux", wantCanonical: "Ctrl+PrintScreen", wantFormatted: "CmdOrCtrl+PrintScreen" },
      { raw: "Ctrl+Num5", platform: "win", wantCanonical: "Ctrl+Num5", wantFormatted: "CmdOrCtrl+Num5" },
      { raw: "Alt+MediaPlayPause", platform: "linux", wantCanonical: "Alt+MediaPlayPause", wantFormatted: "Alt+MediaPlayPause" },
    ];
    for (const tc of fixtures) {
      const parsed = parseAccelerator(tc.raw, tc.platform);
      expect(parsed).not.toBeNull();
      expect(canonicalShortcutKey(parsed!, tc.platform)).toBe(tc.wantCanonical);
      expect(formatConfigAccelerator(parsed!, tc.platform)).toBe(tc.wantFormatted);
    }

    const num5 = parseAccelerator("Ctrl+Num5", "win")!;
    expect(
      matchesShortcut(
        {
          key: "5",
          code: "Numpad5",
          metaKey: false,
          ctrlKey: true,
          altKey: false,
          shiftKey: false,
        } as KeyboardEvent,
        num5,
        "win",
      ),
    ).toBe(true);

    // macOS Option+P yields e.key === "π" with e.code === "KeyP".
    expect(
      eventToAcceleratorString(
        {
          key: "π",
          code: "KeyP",
          metaKey: false,
          ctrlKey: false,
          altKey: true,
          shiftKey: false,
        } as KeyboardEvent,
        "mac",
      ),
    ).toBe("Alt+P");
  });
});

describe("virtualList window math", () => {
  test("computes visible slice with overscan and load-more threshold", () => {
    const win = computeVirtualWindow({
      totalCount: 10000,
      itemHeight: 36,
      scrollTop: 3600,
      viewportHeight: 720,
      overscan: 5,
    });
    expect(win.startIndex).toBe(95);
    expect(win.endIndex).toBe(125);
    expect(win.totalHeight).toBe(360000);
    expect(win.offsetTop).toBe(95 * 36);

    expect(shouldLoadMore(180, 200, true, 15)).toBe(false);
    expect(shouldLoadMore(186, 200, true, 15)).toBe(true);
    expect(shouldLoadMore(186, 200, false, 15)).toBe(false);
  });
});

describe("sanitizer & highlight slices", () => {
  test("preserves math inequalities while stripping scripts and allowlisted tags", () => {
    expect(sanitizePaperText("<script>alert(1)</script>Hello <b>world</b>")).toBe("Hello world");
    expect(sanitizePaperText("<style>body{color:red}</style><span class=\"hi\">Ok</span>")).toBe("Ok");
    expect(sanitizePaperText("0<p<1 and q>2")).toBe("0<p<1 and q>2");
    expect(sanitizePaperText("a<b and c>d")).toBe("a<b and c>d");
    expect(sanitizePaperText("bounds for n<k and m>2 in p < 0.05 > 0.1")).toBe(
      "bounds for n<k and m>2 in p < 0.05 > 0.1",
    );
    expect(sanitizePaperText("Map<string, int> and jats: <jats:italic>x</jats:italic>")).toBe(
      "Map<string, int> and jats: x",
    );

    const slices = buildHighlightSlices("Hello tabular world", [[6, 13]]);
    expect(slices).toEqual([
      { text: "Hello ", mark: false },
      { text: "tabular", mark: true },
      { text: " world", mark: false },
    ]);
  });
});
