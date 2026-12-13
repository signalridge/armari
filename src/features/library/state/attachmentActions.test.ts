import { describe, expect, test } from "bun:test";
import { OpClientError, type AttachmentDetailView, type AttachmentView, type OpClient } from "../../../api/ops.gen";
import { setOpClientForTests } from "../../../api/client";
import { appStore } from "../../../shell/app";
import {
  checkAttachmentFile,
  convertAttachmentToManaged,
  deleteAttachmentById,
  pathBaseName,
  renameAttachmentByTemplate,
  useNewAttachmentFile,
} from "./attachmentActions";
import { installLibraryTestReset, makeFakeOpClient } from "./library.testkit";
import { handleQuickLookFallbackKeydown, handleQuickLookKeydown, quickLookSelectedPaper } from "./quickLook";
import { libraryStore } from "./store";
import { makePaperSummary } from "./library.testkit";

installLibraryTestReset();

const att = {
  id: "a1",
  role: "main",
  linkMode: "linked",
  path: "/Users/x/Papers/old-name.pdf",
  contentType: "application/pdf",
  sha256: "a".repeat(64),
  size: 10,
  state: "changed",
  addedAt: 1,
} as AttachmentView;

function detail(over: Partial<AttachmentDetailView>): AttachmentDetailView {
  return { ...att, paperId: "p1", ...over } as AttachmentDetailView;
}

function install(calls: string[], attachment: Partial<OpClient["attachment"]>): void {
  const base = makeFakeOpClient({ paperGet: async () => ({ ...makePaperSummary("p1"), abstract: "", attachments: [], notes: [], hasFulltext: false }) });
  setOpClientForTests(
    new Proxy(base, {
      get(t, p, r) {
        if (p === "attachment") {
          return Object.fromEntries(
            Object.entries(attachment).map(([k, fn]) => [
              k,
              (req: unknown) => {
                calls.push(`${k}:${JSON.stringify(req)}`);
                return (fn as (r: unknown) => unknown)(req);
              },
            ]),
          );
        }
        return Reflect.get(t, p, r);
      },
    }),
  );
}

describe("attachment actions", () => {
  test("pathBaseName handles both separators", () => {
    expect(pathBaseName("/a/b/c.pdf")).toBe("c.pdf");
    expect(pathBaseName("C:\\a\\b.pdf")).toBe("b.pdf");
    expect(pathBaseName(undefined)).toBe("");
  });

  test("use-new-file relinks to the same path", async () => {
    const calls: string[] = [];
    install(calls, { relink: async () => detail({ state: "ok" }) });
    expect(await useNewAttachmentFile(att, "p1")).toBe(true);
    expect(calls).toEqual([`relink:${JSON.stringify({ id: "a1", path: att.path })}`]);
  });

  test("use-new-file does nothing without a local path", async () => {
    const calls: string[] = [];
    install(calls, { relink: async () => detail({}) });
    expect(await useNewAttachmentFile({ ...att, path: undefined }, "p1")).toBe(false);
    expect(calls).toEqual([]);
  });

  test("rename reports the resulting name and refreshes the paper", async () => {
    const calls: string[] = [];
    install(calls, { rename: async () => detail({ linkMode: "managed", path: "/lib/papers/ab/p1/Doe2024-Title.pdf" }) });
    expect(await renameAttachmentByTemplate({ ...att, linkMode: "managed" }, "p1")).toBe(true);
    expect(calls).toEqual([`rename:${JSON.stringify({ id: "a1" })}`]);
  });

  test("convert, check and delete call their ops", async () => {
    const calls: string[] = [];
    install(calls, {
      convert: async () => detail({ linkMode: "managed" }),
      check: async () => ({ results: [{ attachment: detail({ state: "ok" }), changed: true, prevState: "changed" }] }),
      delete: async () => ({ deleted: true }),
    });
    expect(await convertAttachmentToManaged(att, "p1")).toBe(true);
    expect((await checkAttachmentFile(att, "p1"))?.state).toBe("ok");
    expect(await deleteAttachmentById(att, "p1")).toBe(true);
    expect(calls.map((c) => c.split(":")[0])).toEqual(["convert", "check", "delete"]);
  });

  test("a failing op returns false instead of throwing", async () => {
    const calls: string[] = [];
    install(calls, {
      delete: async () => {
        throw new OpClientError({ code: "internal", message: "boom", retryable: false });
      },
    });
    expect(await deleteAttachmentById(att, "p1")).toBe(false);
  });
});

describe("quick look", () => {
  const select = () =>
    libraryStore.update((s) => ({
      ...s,
      items: [makePaperSummary("p1", { mainFile: att })],
      selectedPaperId: "p1",
    }));

  test("is a no-op outside the macOS desktop shell", async () => {
    select();
    appStore.update((s) => ({ ...s, inMyGo: false, platform: "mac" }));
    expect(await quickLookSelectedPaper()).toBe(false);
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "win" }));
    expect(await quickLookSelectedPaper()).toBe(false);
  });

  test("does nothing without a selection or a usable main file", async () => {
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    expect(await quickLookSelectedPaper()).toBe(false);
    libraryStore.update((s) => ({
      ...s,
      items: [makePaperSummary("p1", { mainFile: { ...att, state: "missing" } })],
      selectedPaperId: "p1",
    }));
    expect(await quickLookSelectedPaper()).toBe(false);
  });

  test("the space-bar handler ignores modified keys, typing targets and non-mac shells", () => {
    select();
    const fake = (over: Record<string, unknown>) => {
      let prevented = false;
      const e = {
        key: " ",
        repeat: false,
        metaKey: false,
        ctrlKey: false,
        altKey: false,
        shiftKey: false,
        defaultPrevented: false,
        target: { closest: () => null },
        preventDefault: () => {
          prevented = true;
        },
        ...over,
      } as unknown as KeyboardEvent;
      handleQuickLookKeydown(e);
      return prevented;
    };
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    expect(fake({ metaKey: true })).toBe(false);
    expect(fake({ key: "a" })).toBe(false);
    expect(fake({ target: { closest: () => ({}) } })).toBe(false);
    appStore.update((s) => ({ ...s, inMyGo: false }));
    expect(fake({})).toBe(false);
    appStore.update((s) => ({ ...s, inMyGo: true }));
    expect(fake({})).toBe(true);
  });

  test("Space on the list or on a body-focused page previews, and arrows are not swallowed", () => {
    select();
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    let prevented = 0;
    const e = (key: string) =>
      ({ key, repeat: false, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, defaultPrevented: false, target: { closest: () => null }, preventDefault: () => prevented++ }) as unknown as KeyboardEvent;
    handleQuickLookKeydown(e("ArrowDown"));
    expect(prevented).toBe(0);
    handleQuickLookKeydown(e(" "));
    expect(prevented).toBe(1);
  });

  test("the window fallback only previews from body or the list, never from other panes", () => {
    select();
    appStore.update((s) => ({ ...s, inMyGo: true, platform: "mac" }));
    const fire = (target: unknown) => {
      let prevented = false;
      const e = {
        key: " ", repeat: false, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, defaultPrevented: false,
        target,
        preventDefault: () => {
          prevented = true;
        },
      } as unknown as KeyboardEvent;
      handleQuickLookFallbackKeydown(e);
      return prevented;
    };
    expect(fire({ tagName: "BODY", closest: () => null })).toBe(true);
    expect(fire({ tagName: "DIV", closest: (sel: string) => (sel.includes("data-library-scroll") ? {} : null) })).toBe(true);
    expect(fire({ tagName: "DIV", closest: () => null })).toBe(false);
  });
});
