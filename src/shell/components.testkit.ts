import { afterEach, beforeEach } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient } from "../api/client";
import { appStore } from "./app";
import { discoverStore } from "../features/discover/state/discover";
import { graphStore } from "../features/graph/state/graph";
import { libraryStore } from "../features/library/state/library";
import { settingsStore } from "../features/settings/state/settings";
import { subscriptionsStore } from "../features/subscriptions/state/subscriptions";
import { quickPasteStore, resetQuickPasteState } from "../features/cite/state/quickPaste";
import { cancelPaperMetadataEdit } from "../features/library/view/DetailPane";
import { closeLibraryOrgDialog } from "../features/library/view/LibraryOrgDialogs";
import {
  candidatesDialogStore,
  resetCandidatesDialogState,
} from "../features/import/view/MetadataCandidatesDialog";
import {
  mergeDialogStore,
  resetMergeDialogState,
} from "../features/library/view/MergeDialog";

export function renderTemplateToString(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToString).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToString(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

export function flattenTemplateStrings(tpl: unknown, out: string[] = []): string[] {
  if (typeof tpl === "string") {
    out.push(tpl);
    return out;
  }
  if (!tpl || typeof tpl !== "object") return out;
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (Array.isArray(maybe.strings)) {
    out.push(...maybe.strings);
  }
  if (Array.isArray(maybe.values)) {
    for (const v of maybe.values) {
      if (Array.isArray(v)) {
        for (const item of v) flattenTemplateStrings(item, out);
      } else {
        flattenTemplateStrings(v, out);
      }
    }
  }
  return out;
}

export function installComponentHooks(): void {
  beforeEach(() => {
    appStore.reset();
    libraryStore.reset();
    graphStore.reset();
    discoverStore.reset();
    subscriptionsStore.reset();
    settingsStore.reset();
    resetQuickPasteState();
    quickPasteStore.reset();
  });

  afterEach(() => {
    resetOpClient();
    resetCandidatesDialogState();
    candidatesDialogStore.reset();
    resetMergeDialogState();
    mergeDialogStore.reset();
    cancelPaperMetadataEdit();
    closeLibraryOrgDialog();
    resetQuickPasteState();
    quickPasteStore.reset();
    appStore.reset();
    libraryStore.reset();
    graphStore.reset();
    discoverStore.reset();
    subscriptionsStore.reset();
    settingsStore.reset();
  });
}
