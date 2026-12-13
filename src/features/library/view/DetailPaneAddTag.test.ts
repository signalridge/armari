import { afterEach, describe, expect, test } from "bun:test";
import { live } from "lit-html/directives/live.js";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient, PaperGetOut } from "../../../api/ops.gen";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { appStore } from "../../../shell/app";
import { libraryStore } from "../state/library";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderDetailPane } from "./DetailPane";

const LIVE_DIRECTIVE = (live("") as unknown as { _$litDirective$: unknown })._$litDirective$;

function paperFixture(): PaperGetOut {
  return {
    id: "p-tag-1",
    seq: 1,
    revision: 1,
    status: "ok",
    type: "article",
    title: "Tag Input Paper",
    abstract: "",
    venue: "NeurIPS",
    venueShort: "NeurIPS",
    citationKey: "tag2024",
    rating: 0,
    flagged: false,
    private: false,
    readStatus: "unread",
    hasFulltext: false,
    addedAt: 1700000000000,
    updatedAt: 1700000000000,
    creators: [{ id: "c1", family: "Zhang", given: "Ming", role: "author" }],
    tags: [],
    collections: [],
    attachments: [],
    notes: [],
  };
}

/** Returns the `.value` binding, the keydown handler, and the plus button's click handler of the Add tag input. */
function addTagParts() {
  const flat = flattenTemplate(renderDetailPane());
  const values = flat.values as unknown[];
  const liveIdx = values.findIndex(
    (v) => typeof v === "object" && v !== null && (v as { _$litDirective$?: unknown })._$litDirective$ === LIVE_DIRECTIVE,
  );
  expect(liveIdx).toBeGreaterThan(-1);
  const liveValue = (values[liveIdx] as { values: unknown[] }).values[0];
  const onInput = values[liveIdx + 1] as (e: unknown) => void;
  const onKeydown = values[liveIdx + 2] as (e: unknown) => void;
  return { liveValue, onInput, onKeydown };
}

describe("DetailPane Add tag input", () => {
  afterEach(() => {
    resetOpClient();
  });

  test("binds .value through live() so the input clears after a tag is added", () => {
    setActiveCatalogLocale("en");
    setOpClientForTests(new Proxy({}, { get: () => async () => ({}) }) as unknown as OpClient);
    appStore.update((s) => ({ ...s, inMyGo: true, canExposePaths: true, headless: false }));
    const paper = paperFixture();
    libraryStore.update((s) => ({
      ...s,
      detailPaper: paper,
      selectedPaperId: paper.id,
      detailLoading: false,
      detailTab: "info",
    }));

    expect(addTagParts().liveValue).toBe("");

    // Typing mirrors the DOM value into state, and live() compares against the DOM, not the last render.
    addTagParts().onInput({ target: { value: "diffusion" } });
    const typed = addTagParts();
    expect(typed.liveValue).toBe("diffusion");

    // Enter adds the tag and the next render must bind "" again, forcing the DOM input to clear.
    typed.onKeydown({ key: "Enter", preventDefault() {} });
    expect(addTagParts().liveValue).toBe("");
  });
});
