import { afterEach, describe, expect, test } from "bun:test";
import { OpClientError } from "../api/ops.gen";
import { setActiveCatalogLocale } from "../i18n/localeState";
import { appStore, dismissToast, holdToast, showOpError } from "./app";

afterEach(() => {
  for (const t of appStore.get().toasts) dismissToast(t.id);
  setActiveCatalogLocale("en");
});

describe("showOpError", () => {
  test("toast shows the localized headline and keeps the raw server text as detail", () => {
    setActiveCatalogLocale("de");
    const raw = 'device: invalid argument: unsupported scheme ""';
    showOpError(new OpClientError({ code: "invalidArgument", message: raw, retryable: false }));
    const toast = appStore.get().toasts.at(-1)!;
    expect(toast.tone).toBe("danger");
    expect(toast.message).not.toContain("unsupported scheme");
    expect(toast.detail).toBe(raw);
  });

  test("a plain error has no detail (the message is already the headline)", () => {
    showOpError(new Error("Failed to fetch"));
    const toast = appStore.get().toasts.at(-1)!;
    expect(toast.message).toBe("Failed to fetch");
    expect(toast.detail).toBeUndefined();
  });

  test("holdToast stops the dismiss timer", () => {
    showOpError(new OpClientError({ code: "internal", message: "boom", retryable: false }));
    const id = appStore.get().toasts.at(-1)!.id;
    holdToast(id);
    expect(appStore.get().toasts.some((t) => t.id === id)).toBe(true);
  });
});
