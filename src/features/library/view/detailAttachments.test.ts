import { afterEach, describe, expect, test } from "bun:test";
import type { AttachmentView, PaperGetOut } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { getActiveMessages } from "../../../i18n/localeState";
import { attachmentMenuItems, renderAttachmentRowActions } from "./detailAttachments";

const att = {
  id: "a1",
  linkMode: "managed",
  state: "ok",
  contentType: "application/pdf",
  size: 1024,
  sha256: "a".repeat(64),
  path: "/Users/someone/Library/Application Support/armari/library/files/ab/cd/" + "b".repeat(64) + ".pdf",
} as unknown as AttachmentView;
const paper = { id: "p1", deletedAt: null } as unknown as PaperGetOut;

describe("attachment row actions", () => {
  const before = appStore.get();
  afterEach(() => appStore.update(() => before));

  test("a long local path is middle-ellipsised and its actions sit on their own line", () => {
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    const { markup, values } = flattenTemplate(renderAttachmentRowActions(att, paper, "Reveal in Finder", true));
    // Middle ellipsis keeps the head and the file name tail; the full path stays in the tooltip.
    expect(markup).toContain("…");
    expect(markup).toContain(".pdf");
    expect(values.some((v) => typeof v === "string" && v.includes("/files/ab/cd/"))).toBe(true);
    expect(markup).toContain("insp-path-line");
    expect(markup).toContain("insp-path-actions");
    // Reveal moved into the overflow menu (closed by default); the primary action stays visible.
    expect(markup).toContain("Open");
    expect(markup).not.toContain("Reveal in Finder");
  });

  const m = getActiveMessages();
  const ids = (a: AttachmentView, p: PaperGetOut, inMyGo = true) =>
    attachmentMenuItems(a, p, m, { inMyGo, revealText: "Reveal in Finder" }).map((i) => i.id);

  test("managed ok menu offers reveal, export, rename, verify and delete but not convert", () => {
    expect(ids(att, paper)).toEqual(["reveal", "export", "rename", "check", "delete"]);
  });

  test("linked ok menu offers convert instead of rename and cannot export", () => {
    const linked = { ...att, linkMode: "linked" } as AttachmentView;
    expect(ids(linked, paper)).toEqual(["reveal", "export", "convert", "check", "delete"]);
    const items = attachmentMenuItems(linked, paper, m, { inMyGo: true, revealText: "x" });
    expect(items.find((i) => i.id === "export")?.unavailable).toBe(true);
  });

  test("changed and missing files offer no rename/convert; delete stays available", () => {
    const changed = { ...att, linkMode: "linked", state: "changed" } as AttachmentView;
    expect(ids(changed, paper)).toEqual(["reveal", "export", "check", "delete"]);
    const missing = { ...att, state: "missing" } as AttachmentView;
    expect(ids(missing, paper)).toEqual(["reveal", "export", "check", "delete"]);
  });

  test("a trashed paper and web mode hide the mutating entries", () => {
    const trashed = { id: "p1", deletedAt: 5 } as unknown as PaperGetOut;
    expect(ids(att, trashed)).toEqual(["reveal", "export"]);
    expect(ids(att, paper, false)).toEqual(["export"]);
  });

  test("web mode shows a Download button and no overflow menu", () => {
    appStore.update((s) => ({ ...s, inMyGo: false }));
    const { markup, values } = flattenTemplate(renderAttachmentRowActions(att, paper, "Reveal", false));
    const all = markup + " " + values.filter((v) => typeof v === "string").join(" ");
    expect(all).toContain("Download File");
    expect(all).not.toContain("popover-anchor");
  });

  test("the primary action follows the file state", () => {
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    const render = (a: AttachmentView) => {
      const { markup, values } = flattenTemplate(renderAttachmentRowActions(a, paper, "Reveal", true));
      return markup + " " + values.filter((v) => typeof v === "string").join(" ");
    };
    expect(render({ ...att, state: "changed", linkMode: "linked" } as AttachmentView)).toContain("Use the new file");
    expect(render({ ...att, state: "changed", linkMode: "managed" } as AttachmentView)).not.toContain("Use the new file");
    expect(render({ ...att, state: "missing" } as AttachmentView)).toContain("Relink");
    expect(render(att)).not.toContain("Use the new file");
  });
});
