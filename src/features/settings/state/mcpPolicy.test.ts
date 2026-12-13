import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { McpPolicyView, OpClient } from "../../../api/ops.gen";
import { bumpLibraryScope } from "../../../shell/libraryScope";
import { changeMcpPolicy, loadMcpPolicy, mcpPolicyStore, resetMcpPolicyState } from "./mcpPolicy";

function view(libraryId: string, over: Partial<McpPolicyView> = {}): McpPolicyView {
  return { libraryId, libraryName: libraryId, writeEnabled: false, privateVisible: false, importDirs: [], valid: true, ...over };
}

describe("mcpPolicy state", () => {
  afterEach(() => {
    resetMcpPolicyState();
    resetOpClient();
  });

  test("a set reply that lands after a library switch does not overwrite the reset store", async () => {
    let release: (v: { policy: McpPolicyView }) => void = () => {};
    const pending = new Promise<{ policy: McpPolicyView }>((r) => (release = r));
    setOpClientForTests({
      mcpPolicy: { get: async () => view("lib-old"), set: () => pending },
    } as unknown as OpClient);
    await loadMcpPolicy();

    const inflight = changeMcpPolicy({ writeEnabled: true });
    // The user switches library while the write is still running.
    bumpLibraryScope();
    resetMcpPolicyState();
    release({ policy: view("lib-old", { writeEnabled: true }) });

    expect(await inflight).toBe(true);
    const s = mcpPolicyStore.get();
    expect(s.policy).toBeNull();
    expect(s.loading).toBe(true);
    expect(s.saving).toBe(false);
  });

  test("a set reply within the same library is adopted", async () => {
    setOpClientForTests({
      mcpPolicy: {
        get: async () => view("lib-a"),
        set: async () => ({ policy: view("lib-a", { writeEnabled: true }) }),
      },
    } as unknown as OpClient);
    await loadMcpPolicy();
    expect(await changeMcpPolicy({ writeEnabled: true })).toBe(true);
    expect(mcpPolicyStore.get().policy?.writeEnabled).toBe(true);
  });

  test("a load that started before a set landed cannot overwrite the set result", async () => {
    let releaseGet: (v: McpPolicyView) => void = () => {};
    let calls = 0;
    setOpClientForTests({
      mcpPolicy: {
        get: () => (++calls === 1 ? Promise.resolve(view("lib-a")) : new Promise<McpPolicyView>((r) => (releaseGet = r))),
        set: async () => ({ policy: view("lib-a", { writeEnabled: true }) }),
      },
    } as unknown as OpClient);
    await loadMcpPolicy();
    const staleLoad = loadMcpPolicy(); // reads the policy before the write
    await changeMcpPolicy({ writeEnabled: true });
    releaseGet(view("lib-a", { writeEnabled: false })); // the old snapshot arrives last
    await staleLoad;
    expect(mcpPolicyStore.get().policy?.writeEnabled).toBe(true);
  });
});
