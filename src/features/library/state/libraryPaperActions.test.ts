import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { OpClientError, type PaperGetOut } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  buildAgentContextMarkdown,
  confirmPaperAsOK,
  convertAttachmentToNote,
  copyBibtexForPaper,
  createPaperNote,
  deletePaperNote,
  downloadOpenAccessPDF,
  getAttachmentNoteSourceMap,
  isMarkdownAttachment,
  libraryStore,
  rejectPaperCandidates,
  savePaperNote,
  updatePaperMetadata,
} from "./library";

installLibraryTestReset();

describe("library paper actions", () => {
  test("buildAgentContextMarkdown hides private papers and local paths in headless mode", () => {
    const paper: PaperGetOut = {
      ...makePaperSummary("p1"),
      abstract: "Summary",
      attachments: [
        {
          id: "att-1",
          role: "main",
          linkMode: "managed",
          path: "/Users/alice/armari/p1.pdf",
          contentType: "application/pdf",
          sha256: "abcdef0123456789",
          size: 1024,
          state: "ok",
          addedAt: 1,
        },
      ],
      notes: [],
      hasFulltext: true,
    };

    const webOut = buildAgentContextMarkdown({ paper, canExposePaths: false });
    expect(webOut).toContain("att-1");
    expect(webOut).not.toContain("/Users/alice");

    const desktopOut = buildAgentContextMarkdown({ paper, canExposePaths: true });
    expect(desktopOut).toContain("/Users/alice/armari/p1.pdf");

    const unkeyedOut = buildAgentContextMarkdown({
      paper: { ...paper, citationKey: undefined },
      canExposePaths: false,
    });
    expect(unkeyedOut).toContain("- Paper ID: `p1`");
    expect(unkeyedOut).not.toContain("Citation Key");
    const keyedOut = buildAgentContextMarkdown({
      paper: { ...paper, citationKey: "doe2024x" },
      canExposePaths: false,
    });
    expect(keyedOut).toContain("- Citation Key: `doe2024x`");

    const privOut = buildAgentContextMarkdown({
      paper: { ...paper, private: true },
      canExposePaths: false,
    });
    expect(privOut).toBe("");

    const noVenueOut = buildAgentContextMarkdown({
      paper: { ...paper, venue: "", venueShort: "", year: 2024 },
      canExposePaths: false,
    });
    expect(noVenueOut).not.toContain("- Venue: 2024");
    expect(noVenueOut).toContain("- Year: 2024");
  });

  test("validates strict markdown attachment detection and note/OA/candidate action ops", async () => {
    const basePaper: PaperGetOut = {
      ...makePaperSummary("p-oa"),
      abstract: "",
      attachments: [],
      notes: [],
      hasFulltext: false,
      openAccessEvidence: {
        url: "https://example.com/oa.pdf",
        source: "unpaywall",
        criterion: "unpaywall",
      },
    };

    // Only .md/.markdown/.mdown or text/markdown qualify; .csv, .txt, and text/plain are rejected.
    expect(
      isMarkdownAttachment({
        id: "a1",
        role: "supplement",
        linkMode: "managed",
        path: "/tmp/notes.md",
        contentType: "text/plain",
        sha256: "deadbeef",
        size: 12,
        state: "ok",
        addedAt: 1,
      }),
    ).toBe(true);
    expect(
      isMarkdownAttachment({
        id: "a1-web",
        role: "supplement",
        linkMode: "managed",
        contentType: "text/markdown",
        sha256: "deadbeef",
        size: 12,
        state: "ok",
        addedAt: 1,
      }),
    ).toBe(true);
    for (const bad of [
      { id: "csv", path: "/tmp/results.csv", contentType: "text/plain" },
      { id: "py", path: "/tmp/script.py", contentType: "text/plain" },
      { id: "txt", path: "/tmp/readme.txt", contentType: "text/plain" },
      { id: "web-plain", contentType: "text/plain" },
      { id: "pdf", path: "/tmp/paper.pdf", contentType: "application/pdf" },
    ]) {
      expect(
        isMarkdownAttachment({
          role: "supplement",
          linkMode: "managed",
          sha256: "cafebabe",
          size: 12,
          state: "ok",
          addedAt: 1,
          ...bad,
        }),
      ).toBe(false);
    }
    expect(
      getAttachmentNoteSourceMap({
        ...basePaper,
        extra: { note_sources: { deadbeef: "note-1", bad: 42 } },
      }),
    ).toEqual({ deadbeef: "note-1" });

    const calls: string[] = [];
    setOpClientForTests(
      makeFakeOpClient({
        paperGet: async () => basePaper,
        noteFromAttachment: async ({ attachmentId }) => {
          calls.push(`note:${attachmentId}`);
          return {
            note: { id: "note-99", paperId: "p-oa", bodyMd: "# hi", revision: 1, createdAt: 2, updatedAt: 2 },
            alreadyImported: false,
            attachmentPreserved: true,
          };
        },
        paperDownloadPdf: async () => {
          calls.push("dl:p-oa");
          return {
            queued: true,
            job: { id: "job-1", kind: "fetch_pdf", status: "queued", attempts: 0, maxAttempts: 3, priority: 1, createdAt: 1, updatedAt: 1 },
            evidence: { source: "unpaywall", criterion: "unpaywall", url: "https://example.com/oa.pdf" },
          };
        },
        paperConfirm: async (req) => {
          calls.push(`confirm:${req.expectedRevision}`);
          return { ...basePaper, status: "ok", revision: 3 };
        },
        paperUpdate: async (req) => {
          calls.push(`reject:${req.expectedRevision}:${String(req.extra?.needs_review_candidates === null)}`);
          return { ...basePaper, revision: 4 };
        },
      }),
    );

    libraryStore.update((s) => ({ ...s, selectedPaperId: "p-oa" }));
    expect(await convertAttachmentToNote("a1", "p-oa")).toBe(true);
    expect(libraryStore.get().detailTab).toBe("notes");
    expect(await downloadOpenAccessPDF("p-oa")).toBe(true);
    expect(await confirmPaperAsOK("p-oa", 2)).toBe(true);
    expect(await rejectPaperCandidates("p-oa", 3)).toBe(true);
    expect(calls).toEqual(["note:a1", "dl:p-oa", "confirm:2", "reject:3:true"]);
    void createPaperNote;
    void savePaperNote;
    void deletePaperNote;
  });

  test("updates metadata with expectedRevision and handles revisionConflict cleanly", async () => {
    const paper = makePaperSummary("p-edit", { revision: 3, citationKey: "oldKey" });
    const updateCalls: Array<{ expectedRevision: number; title?: string; citationKey?: string | null }> = [];
    let getCount = 0;

    setOpClientForTests(
      makeFakeOpClient({
        paperGet: async () => {
          getCount += 1;
          return {
            ...paper,
            revision: 4,
            abstract: "",
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
        paperUpdate: async (req) => {
          updateCalls.push({
            expectedRevision: req.expectedRevision,
            title: req.title ?? undefined,
            citationKey: req.citationKey,
          });
          if (req.expectedRevision === 3) {
            throw new OpClientError({ code: "revisionConflict", message: "stale rev", retryable: false });
          }
          return {
            ...paper,
            revision: 5,
            title: req.title ?? paper.title,
            citationKey: req.citationKey ?? paper.citationKey,
            abstract: "",
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
      }),
    );

    libraryStore.update((s) => ({ ...s, selectedPaperId: "p-edit" }));
    const failRes = await updatePaperMetadata("p-edit", 3, { title: "Conflict Title" });
    expect(failRes.ok).toBe(false);
    expect(getCount).toBe(1);
    expect(libraryStore.get().detailPaper?.revision).toBe(4);

    const okRes = await updatePaperMetadata("p-edit", 4, { title: "New Title", citationKey: "newKey2024" }, { showSavedToast: true });
    expect(okRes.ok).toBe(true);
    expect(updateCalls).toEqual([
      { expectedRevision: 3, title: "Conflict Title", citationKey: undefined },
      { expectedRevision: 4, title: "New Title", citationKey: "newKey2024" },
    ]);
  });

  test("selecting another paper during a mutation does not let reload put the previous paper back in the detail pane", async () => {
    const p1 = { ...makePaperSummary("p1"), abstract: "Paper 1", attachments: [], notes: [], hasFulltext: false };
    const p2 = { ...makePaperSummary("p2"), abstract: "Paper 2", attachments: [], notes: [], hasFulltext: false };
    let releaseNoteCreate: () => void = () => {};
    setOpClientForTests(
      makeFakeOpClient({
        paperGet: async ({ selector }) => {
          const id = "id" in selector ? selector.id : "";
          return id === "p2" ? p2 : p1;
        },
        noteCreate: async () => {
          await new Promise<void>((r) => {
            releaseNoteCreate = r;
          });
          return { id: "n1", paperId: "p1", bodyMd: "hi", revision: 1, createdAt: 1, updatedAt: 1 };
        },
      }),
    );

    libraryStore.update((s) => ({ ...s, selectedPaperId: "p1", detailPaper: p1 }));
    const notePromise = createPaperNote("p1", "hi");
    await Promise.resolve();

    // User moves selection to p2 while p1's noteCreate is still in flight.
    libraryStore.update((s) => ({ ...s, selectedPaperId: "p2", detailPaper: p2 }));
    releaseNoteCreate();
    await notePromise;
    expect(libraryStore.get().selectedPaperId).toBe("p2");
    expect(libraryStore.get().detailPaper?.id).toBe("p2");
  });

  test("copyBibtexForPaper reports failure instead of false copied toast when copyFn returns false", async () => {
    const paper = { ...makePaperSummary("p-copy"), abstract: "", attachments: [], notes: [], hasFulltext: false };
    libraryStore.update((s) => ({ ...s, detailBibtex: "@article{k, title={T}}" }));
    const ok = await copyBibtexForPaper(paper, async () => false, "Copied!");
    expect(ok).toBe(false);
    expect(appStore.get().toasts.some((t) => t.message === "Copied!")).toBe(false);
    expect(appStore.get().toasts.some((t) => t.tone === "danger")).toBe(true);
  });
});
