import { describe, expect, test } from "bun:test";
import { extractionErrorKey, extractionStore } from "../features/card/state";
import { libraryStore } from "../features/library/state";
import { settingsStore } from "../features/settings/state";
import { installUiLintSeed, UI_LINT_SEED_EVENT } from "./uiLintSeed";

describe("ui-lint seed hook", () => {
  test("card-extract-error writes the failure for the selected paper and schema", () => {
    const target = new EventTarget() as unknown as Document;
    installUiLintSeed(target);
    libraryStore.update((s) => ({ ...s, selectedPaperId: "p1" }));
    target.dispatchEvent(
      new CustomEvent(UI_LINT_SEED_EVENT, { detail: { kind: "card-extract-error", message: "boom" } }),
    );
    const st = extractionStore.get();
    expect(st.errorByPaperId[extractionErrorKey("p1", st.activeSchemaId)]).toBe("boom");
  });

  test("ignores unknown kinds and an empty selection", () => {
    const target = new EventTarget() as unknown as Document;
    installUiLintSeed(target);
    libraryStore.update((s) => ({ ...s, selectedPaperId: null }));
    const before = extractionStore.get().errorByPaperId;
    target.dispatchEvent(new CustomEvent(UI_LINT_SEED_EVENT, { detail: { kind: "card-extract-error", message: "x" } }));
    target.dispatchEvent(new CustomEvent(UI_LINT_SEED_EVENT, { detail: { kind: "other", message: "x" } }));
    expect(extractionStore.get().errorByPaperId).toBe(before);
  });

  test("privacy-offline shows the offline mode and the clear event restores the previous one", () => {
    const target = new EventTarget() as unknown as Document;
    installUiLintSeed(target);
    settingsStore.update((s) => ({
      ...s,
      privacy: { effectiveMode: "no_upstream", features: {} } as unknown as NonNullable<typeof s.privacy>,
    }));
    target.dispatchEvent(new CustomEvent(UI_LINT_SEED_EVENT, { detail: { kind: "privacy-offline" } }));
    expect(settingsStore.get().privacy?.effectiveMode).toBe("offline");
    target.dispatchEvent(new CustomEvent(UI_LINT_SEED_EVENT, { detail: { kind: "privacy-offline-clear" } }));
    expect(settingsStore.get().privacy?.effectiveMode).toBe("no_upstream");
  });
});
