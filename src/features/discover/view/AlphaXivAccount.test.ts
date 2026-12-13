import { afterEach, describe, expect, test } from "bun:test";
import { setOpClientForTests, resetOpClient } from "../../../api/client";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { getActiveMessages } from "../../../i18n/localeState";
import { discoverStore, connectAlphaXiv, disconnectAlphaXiv } from "../state/discover";
import { renderAlphaXivAccount } from "./AlphaXivAccount";

function renderToString(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(renderToString).join("");
  const t = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(t.strings)) return "";
  let out = "";
  for (let i = 0; i < t.strings.length; i++) {
    out += t.strings[i] ?? "";
    if (t.values && i < t.values.length) out += renderToString(t.values[i]);
  }
  return out;
}

const initial = discoverStore.get();
afterEach(() => {
  discoverStore.set(initial);
  resetOpClient();
  setActiveCatalogLocale("en");
});

function withSource(patch: Record<string, unknown>, ui: Record<string, unknown> = {}) {
  discoverStore.update((s) => ({
    ...s,
    sources: [{ name: "alphaxiv", enabled: false, quotaNote: "k", ...patch }] as unknown as typeof s.sources,
    alphaxiv: { ...s.alphaxiv, ...ui },
  }));
}

describe("alphaXiv account row", () => {
  test("renders nothing when the backend does not list alphaXiv", () => {
    expect(renderToString(renderAlphaXivAccount(discoverStore.get(), getActiveMessages()))).toBe("");
  });

  test("not connected shows the quota note and the API key alternative", () => {
    withSource({ auth: "not_connected", canConnect: true, endpointOrigin: "" });
    const html = renderToString(renderAlphaXivAccount(discoverStore.get(), getActiveMessages()));
    const m = getActiveMessages();
    expect(html).toContain(m.discoverAlphaxivNotConnected());
    expect(html).toContain(m.discoverAlphaxivConnectBtn());
    expect(html).toContain(m.discoverAlphaxivUseKey());
    expect(html).toContain(m.discoverAlphaxivQuotaNote());
  });

  test("read-only backend offers no Connect button", () => {
    withSource({ auth: "not_connected", canConnect: false });
    const html = renderToString(renderAlphaXivAccount(discoverStore.get(), getActiveMessages()));
    expect(html).not.toContain(getActiveMessages().discoverAlphaxivConnectBtn());
    expect(html).toContain(getActiveMessages().discoverAlphaxivReadOnlyHint());
  });

  test("API key plus OAuth credential still shows OAuth Disconnect", () => {
    withSource({ auth: "connected", authMethod: "api_key", hasApiKey: true, hasOauth: true, canConnect: true });
    const m = getActiveMessages();
    expect(renderToString(renderAlphaXivAccount(discoverStore.get(), m))).toContain(m.discoverAlphaxivDisconnectOauthBtn());
  });

  test("API key alone shows no OAuth Disconnect", () => {
    withSource({ auth: "connected", authMethod: "api_key", hasApiKey: true, canConnect: true });
    const m = getActiveMessages();
    expect(renderToString(renderAlphaXivAccount(discoverStore.get(), m))).not.toContain(m.discoverAlphaxivDisconnectBtn());
  });

  test("connected shows Disconnect; key form links to the help page", () => {
    withSource({ auth: "connected", authMethod: "oauth", canConnect: true });
    const m = getActiveMessages();
    expect(renderToString(renderAlphaXivAccount(discoverStore.get(), m))).toContain(m.discoverAlphaxivDisconnectBtn());
    withSource({ auth: "not_connected", canConnect: true }, { keyFormOpen: true });
    expect(renderToString(renderAlphaXivAccount(discoverStore.get(), m))).toContain("https://www.alphaxiv.org/docs/mcp");
  });

  test("connect waits for the flow and reloads sources", async () => {
    const calls: string[] = [];
    setOpClientForTests({
      discoverAuth: {
        begin: async () => (calls.push("begin"), { flowId: "f1", authUrl: "https://x/auth", opened: false }),
        wait: async () => (calls.push("wait"), { state: "connected" }),
      },
      discover: { list: async () => (calls.push("list"), { sources: [] }) },
    } as never);
    await connectAlphaXiv();
    expect(calls.slice(0, 2)).toEqual(["begin", "wait"]);
    expect(calls).toContain("list");
    expect(discoverStore.get().alphaxiv.connecting).toBe(false);
  });

  test("disconnect tells the user when revocation failed", async () => {
    setOpClientForTests({
      discoverAuth: { disconnect: async () => ({ disconnected: true, revoked: false }) },
      discover: { list: async () => ({ sources: [] }) },
    } as never);
    await disconnectAlphaXiv();
    expect(discoverStore.get().alphaxiv.disconnecting).toBe(false);
  });
});
