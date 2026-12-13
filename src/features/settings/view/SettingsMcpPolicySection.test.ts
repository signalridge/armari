import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { McpPolicySetIn, McpPolicyView, OpClient } from "../../../api/ops.gen";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { loadMcpPolicy, mcpPolicyStore, resetMcpPolicyState } from "../state/mcpPolicy";
import { renderMcpPolicySection, resetMcpPolicyDrafts } from "./SettingsMcpPolicySection";

interface Control {
  kind: "toggle" | "button" | "input";
  label: string;
  disabled: boolean;
  fire: (value?: string) => void;
}

type Tpl = Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };

function text(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol" || typeof tpl === "function") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(text).join("");
  const t = tpl as Tpl;
  if (!Array.isArray(t.strings)) return "";
  let out = "";
  for (let i = 0; i < t.strings.length; i++) {
    out += t.strings[i] ?? "";
    if (t.values && i < t.values.length) out += text(t.values[i]);
  }
  return out;
}

function attr(t: Tpl, name: string): unknown {
  const idx = (t.strings ?? []).findIndex((s) => s.trimEnd().endsWith(`${name}=`));
  return idx >= 0 ? t.values?.[idx] : undefined;
}

function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function controls(tpl: unknown, out: Control[] = []): Control[] {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) controls(item, out);
    return out;
  }
  const t = tpl as Tpl;
  if (!Array.isArray(t.strings) || !Array.isArray(t.values)) return out;
  const joined = t.strings.join(" ");
  const click = attr(t, "@click");
  const disabledVal = attr(t, "?disabled");
  const disabled = disabledVal === true;
  if (joined.includes("<button") && typeof click === "function") {
    if (joined.includes('role="switch"')) {
      out.push({ kind: "toggle", label: str(attr(t, "aria-label")), disabled, fire: () => (click as () => void)() });
    } else {
      const spanIdx = t.strings.findIndex((x) => x.trimEnd().endsWith("<span>"));
      const label = str(attr(t, "aria-label")) || (spanIdx >= 0 ? text(t.values[spanIdx]).trim() : "");
      out.push({ kind: "button", label, disabled, fire: () => (click as () => void)() });
    }
  } else if (joined.includes("<input") && typeof attr(t, "@input") === "function") {
    const onInput = attr(t, "@input") as (e: unknown) => void;
    out.push({
      kind: "input",
      label: str(attr(t, "aria-label")),
      disabled,
      fire: (v = "") => onInput({ target: { value: v } }),
    });
  }
  for (const v of t.values) controls(v, out);
  return out;
}

function policy(over: Partial<McpPolicyView> = {}): McpPolicyView {
  return {
    libraryId: "lib-1",
    libraryName: "Alpha",
    writeEnabled: false,
    privateVisible: false,
    importDirs: [],
    valid: true,
    ...over,
  };
}

function clientWith(store: { cur: McpPolicyView }, sets: McpPolicySetIn[]): OpClient {
  return {
    mcpPolicy: {
      get: async () => store.cur,
      set: async (input: McpPolicySetIn) => {
        sets.push(input);
        const next = { ...store.cur };
        if (typeof input.writeEnabled === "boolean") next.writeEnabled = input.writeEnabled;
        if (typeof input.privateVisible === "boolean") next.privateVisible = input.privateVisible;
        next.importDirs = [
          ...next.importDirs.filter((d) => !(input.removeImportDirs ?? []).includes(d)),
          ...(input.addImportDirs ?? []),
        ];
        store.cur = next;
        return { policy: next };
      },
    },
  } as unknown as OpClient;
}

describe("SettingsMcpPolicySection", () => {
  afterEach(() => {
    resetMcpPolicyDrafts();
    resetMcpPolicyState();
    resetOpClient();
    setActiveCatalogLocale("en");
  });

  test("defaults: names the library, everything off, no directories, no warning", async () => {
    setActiveCatalogLocale("en");
    setOpClientForTests(clientWith({ cur: policy() }, []));
    await loadMcpPolicy();
    const html = text(renderMcpPolicySection());
    expect(html).toContain("Alpha");
    expect(html).toContain("No directories");
    expect(html).not.toContain("can now read private items");
    const toggles = controls(renderMcpPolicySection()).filter((c) => c.kind === "toggle");
    expect(toggles).toHaveLength(2);
    expect(toggles.every((t) => !t.disabled)).toBe(true);
  });

  test("toggling write and private writes the patch and shows the private warning", async () => {
    setActiveCatalogLocale("en");
    const sets: McpPolicySetIn[] = [];
    setOpClientForTests(clientWith({ cur: policy() }, sets));
    await loadMcpPolicy();

    const write = controls(renderMcpPolicySection()).find((c) => c.kind === "toggle" && c.label === "Allow write tools");
    write?.fire();
    await Bun.sleep(0);
    expect(sets).toEqual([{ writeEnabled: true, libraryId: "lib-1" }]);
    expect(mcpPolicyStore.get().policy?.writeEnabled).toBe(true);

    const priv = controls(renderMcpPolicySection()).find((c) => c.kind === "toggle" && c.label.includes("private"));
    priv?.fire();
    await Bun.sleep(0);
    expect(sets[1]).toEqual({ privateVisible: true, libraryId: "lib-1" });
    expect(text(renderMcpPolicySection())).toContain("can now read private items");
  });

  test("adds a typed directory and removes a listed one", async () => {
    setActiveCatalogLocale("en");
    const sets: McpPolicySetIn[] = [];
    setOpClientForTests(clientWith({ cur: policy({ importDirs: ["/data/papers"] }) }, sets));
    await loadMcpPolicy();
    expect(text(renderMcpPolicySection())).toContain("/data/papers");

    controls(renderMcpPolicySection()).find((c) => c.kind === "input")?.fire("  /data/more  ");
    const add = controls(renderMcpPolicySection()).find((c) => c.kind === "button" && c.label === "Add");
    expect(add?.disabled).toBe(false);
    add?.fire();
    await Bun.sleep(0);
    expect(sets[0]).toEqual({ addImportDirs: ["/data/more"], libraryId: "lib-1" });

    controls(renderMcpPolicySection()).find((c) => c.kind === "button" && c.label === "Remove /data/papers")?.fire();
    await Bun.sleep(0);
    expect(sets[1]).toEqual({ removeImportDirs: ["/data/papers"], libraryId: "lib-1" });
    expect(mcpPolicyStore.get().policy?.importDirs).toEqual(["/data/more"]);
  });

  test("an unreadable stored policy is flagged and shown fail-closed", async () => {
    setActiveCatalogLocale("en");
    setOpClientForTests(clientWith({ cur: policy({ valid: false, problem: "corrupt" }) }, []));
    await loadMcpPolicy();
    const html = text(renderMcpPolicySection());
    expect(html).toContain("cannot be read");
    expect(controls(renderMcpPolicySection()).filter((c) => c.kind === "toggle" && c.label !== "")).toHaveLength(2);
  });

  test("a failed load shows an error and no controls", async () => {
    setActiveCatalogLocale("en");
    setOpClientForTests({
      mcpPolicy: {
        get: async () => {
          throw new Error("boom");
        },
      },
    } as unknown as OpClient);
    await loadMcpPolicy();
    const tpl = renderMcpPolicySection();
    expect(mcpPolicyStore.get().error).toBeTruthy();
    expect(text(tpl)).toContain("mcp-policy-error");
    expect(controls(tpl)).toHaveLength(0);
  });

  test("renders in every locale without leftover placeholders", async () => {
    setOpClientForTests(clientWith({ cur: policy({ privateVisible: true, importDirs: ["/x"] }) }, []));
    await loadMcpPolicy();
    for (const loc of ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const) {
      setActiveCatalogLocale(loc);
      const out = text(renderMcpPolicySection());
      expect(out).toContain("Alpha");
      expect(out).not.toContain("{libId}");
      expect(out).not.toContain("{dir}");
    }
  });
});
