import { formatOpError, getOpClient } from "../../../api/client";
import { showToast } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { createStore } from "../../../ui/store";

/** State of the library's citation key template (spec section 6.4); the op validates placeholders. */
export interface CitationTemplateState {
  /** The saved template; "" until the first load settles or when the op is unavailable. */
  saved: string;
  /** The text in the input. */
  draft: string;
  loaded: boolean;
  saving: boolean;
  /** Validation or write failure of the last save. */
  error: string | null;
}

export const citationTemplateStore = createStore<CitationTemplateState>({
  saved: "",
  draft: "",
  loaded: false,
  saving: false,
  error: null,
});

let loadSeq = 0;

/** Library-switch and test reset; a reply still in flight for the old library is dropped. */
export function resetCitationTemplateState(): void {
  loadSeq++;
  citationTemplateStore.set({ saved: "", draft: "", loaded: false, saving: false, error: null });
}

registerLibraryScopedReset(resetCitationTemplateState);

/** Loads the template of the library shown; a late reply for an older call is dropped. */
export async function loadCitationTemplate(): Promise<void> {
  const seq = ++loadSeq;
  try {
    const got = await getOpClient().citationTemplate.get({});
    if (seq !== loadSeq) return;
    if (typeof got.template !== "string") throw new Error("citation template missing");
    citationTemplateStore.update((s) => ({
      ...s,
      saved: got.template,
      draft: s.draft === s.saved || !s.loaded ? got.template : s.draft,
      loaded: true,
    }));
  } catch {
    if (seq !== loadSeq) return;
    // Not exposed to this client (remote session) or failing: the row stays hidden.
    citationTemplateStore.update((s) => ({ ...s, loaded: false }));
  }
}

export function setCitationTemplateDraft(draft: string): void {
  citationTemplateStore.update((s) => ({ ...s, draft, error: null }));
}

/** Saves the draft. The server rejects unknown placeholders; the message is shown beside the input. */
export async function saveCitationTemplate(savedToast: string): Promise<boolean> {
  const { draft, saving } = citationTemplateStore.get();
  if (saving) return false;
  citationTemplateStore.update((s) => ({ ...s, saving: true, error: null }));
  try {
    const out = await getOpClient().citationTemplate.set({ template: draft.trim() });
    citationTemplateStore.update((s) => ({ ...s, saving: false, saved: out.template, draft: out.template }));
    showToast(savedToast, "ok");
    return true;
  } catch (err) {
    citationTemplateStore.update((s) => ({ ...s, saving: false, error: formatOpError(err) }));
    return false;
  }
}
