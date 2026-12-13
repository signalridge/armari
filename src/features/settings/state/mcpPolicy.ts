import { formatOpError, getOpClient, isLocalOnlyOpError } from "../../../api/client";
import type { McpPolicyView } from "../../../api/ops.gen";
import { showToast, showOpError } from "../../../shell/app";
import { currentLibraryScope, registerLibraryScopedReset } from "../../../shell/libraryScope";
import { createStore } from "../../../ui/store";

/**
 * State of the per device x library local MCP policy (spec section 20). It
 * always describes the library the shell is showing: the op resolves the
 * caller's library, so a library switch only needs a reload.
 */
export interface McpPolicyState {
  /** True until the first load settles. */
  loading: boolean;
  /** True while a change is being written. */
  saving: boolean;
  policy: McpPolicyView | null;
  /** Load failure message; the section then shows no controls (fail closed). */
  error: string | null;
  /** The policy op is not exposed to this client (for example a remote session). */
  unavailable: boolean;
}

export const mcpPolicyStore = createStore<McpPolicyState>({
  loading: true,
  saving: false,
  policy: null,
  error: null,
  unavailable: false,
});

let loadSeq = 0;

/** Reloads the policy of the library currently shown. Late replies are dropped. */
export async function loadMcpPolicy(): Promise<void> {
  const seq = ++loadSeq;
  try {
    const got = await getOpClient().mcpPolicy.get({});
    const policy = { ...got, importDirs: got.importDirs ?? [] };
    if (seq !== loadSeq) return;
    mcpPolicyStore.update((s) => ({ ...s, loading: false, policy, error: null, unavailable: false }));
  } catch (err) {
    if (seq !== loadSeq) return;
    const unavailable = isLocalOnlyOpError(err);
    mcpPolicyStore.update((s) => ({
      ...s,
      loading: false,
      policy: null,
      unavailable,
      error: unavailable ? null : formatOpError(err),
    }));
  }
}

export interface McpPolicyChange {
  writeEnabled?: boolean;
  privateVisible?: boolean;
  addImportDirs?: string[];
  removeImportDirs?: string[];
}

/**
 * Writes a policy change for the library shown and adopts the stored result. A library switch while
 * the write is in flight drops the reply: it describes the old library and must not overwrite the
 * state the switch reset (the write itself still succeeded, so the call reports true).
 */
export async function changeMcpPolicy(change: McpPolicyChange): Promise<boolean> {
  const scope = currentLibraryScope();
  mcpPolicyStore.update((s) => ({ ...s, saving: true }));
  try {
    // Name the library the section shows so the server refuses the change if
    // the desktop switched libraries since the policy was loaded.
    const libraryId = mcpPolicyStore.get().policy?.libraryId;
    const res = await getOpClient().mcpPolicy.set(libraryId ? { ...change, libraryId } : change);
    if (scope !== currentLibraryScope()) return true;
    loadSeq++;
    mcpPolicyStore.update((s) => ({ ...s, saving: false, policy: { ...res.policy, importDirs: res.policy.importDirs ?? [] }, error: null }));
    return true;
  } catch (err) {
    if (scope !== currentLibraryScope()) return false;
    mcpPolicyStore.update((s) => ({ ...s, saving: false }));
    showOpError(err, "danger");
    return false;
  }
}

/** Restores the initial state and drops in-flight loads (tests, and a library switch). */
export function resetMcpPolicyState(): void {
  loadSeq++;
  mcpPolicyStore.set({ loading: true, saving: false, policy: null, error: null, unavailable: false });
}

registerLibraryScopedReset(resetMcpPolicyState);
