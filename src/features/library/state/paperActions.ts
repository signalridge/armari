import { formatOpError, getOpClient } from "../../../api/client";
import type {
  AttachmentView,
  ExtractionViewOut,
  PaperGetOut,
  PaperUpdateIn,
} from "../../../api/ops.gen";
import { isRevisionConflictError } from "../../../api/client";
import { formatCreatorList } from "../../../ui/creators";
import { formatDownloadPdfReasonLabel } from "../../../i18n/i18n";
import { getActiveMessages } from "../../../i18n/localeState";
import { showToast, showOpError } from "../../../shell/app";
import { loadLibrary, reloadDetailIfSelected } from "./loading";
import { setDetailTab } from "./selection";
import { libraryStore } from "./store";

export function formatPaperCreators(
  creators: Array<{ family?: string; given?: string; literal?: string }> | undefined,
): string {
  return formatCreatorList(creators);
}

export function buildAgentContextMarkdown(params: {
  paper: PaperGetOut;
  extraction?: ExtractionViewOut | null;
  canExposePaths: boolean;
  passageSnippet?: { section?: string; page?: number; text: string } | null;
}): string {
  const { paper, extraction, canExposePaths, passageSnippet } = params;
  if (paper.private && !canExposePaths) {
    return "";
  }
  // Without a citation key, label the library id as an id rather than a key.
  const lines: string[] = [
    `## ${paper.title}`,
    paper.citationKey
      ? `- Citation Key: \`${paper.citationKey}\``
      : `- Paper ID: \`${paper.id}\``,
  ];
  const authors = formatPaperCreators(paper.creators);
  if (authors) lines.push(`- Authors: ${authors}`);
  if (paper.venue || paper.venueShort) {
    lines.push(`- Venue: ${paper.venue || paper.venueShort}`);
  }
  if (paper.year) {
    lines.push(`- Year: ${paper.year}`);
  }
  if (paper.doi) lines.push(`- DOI: ${paper.doi}`);
  if (paper.arxivId) lines.push(`- arXiv: ${paper.arxivId}`);

  const mainAtt = paper.attachments?.find((a) => a.role === "main") ?? paper.attachments?.[0];
  if (mainAtt) {
    lines.push(`- Attachment ID: \`${mainAtt.id}\` (sha256: \`${mainAtt.sha256.slice(0, 8)}\`)`);
    if (canExposePaths && mainAtt.path) {
      lines.push(`- Local Path: \`${mainAtt.path}\``);
    }
  }
  if (passageSnippet) {
    const loc = [passageSnippet.section, passageSnippet.page ? `p.${passageSnippet.page}` : ""]
      .filter(Boolean)
      .join(" · ");
    lines.push("", `### Matched Passage (${loc || "excerpt"})`, `> ${passageSnippet.text}`);
  }
  if (extraction?.extracted && extraction.data) {
    lines.push("", "### Extraction Card", "```json", JSON.stringify(extraction.data, null, 2), "```");
  } else if (paper.abstract) {
    lines.push("", "### Abstract", paper.abstract);
  }
  return lines.join("\n");
}

export async function copyBibtexForPaper(
  paper: PaperGetOut,
  copyFn: (t: string) => Promise<boolean>,
  copiedLabel: string,
): Promise<boolean> {
  const m = getActiveMessages();
  const cached = libraryStore.get().detailBibtex;
  if (cached) {
    const ok = await copyFn(cached);
    showToast(ok ? copiedLabel : m.quickPasteCopyFailed(), ok ? "ok" : "danger");
    return ok;
  }
  try {
    const res = await getOpClient().citation.export({ scope: { ids: [paper.id] }, format: "bibtex" });
    if (!res.text) return false;
    const ok = await copyFn(res.text);
    showToast(ok ? copiedLabel : m.quickPasteCopyFailed(), ok ? "ok" : "danger");
    return ok;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export function isMarkdownAttachment(att: AttachmentView): boolean {
  const path = (att.path ?? "").toLowerCase().trim();
  const base = path.split(/[/\\]/).pop() ?? "";
  const dot = base.lastIndexOf(".");
  if (dot > 0) {
    const ext = base.slice(dot);
    return ext === ".md" || ext === ".markdown" || ext === ".mdown";
  }
  const ct = (att.contentType ?? "").toLowerCase().trim();
  return ct === "text/markdown" || ct === "text/x-markdown";
}

export function getAttachmentNoteSourceMap(paper: PaperGetOut): Record<string, string> {
  const raw = paper.extra?.note_sources;
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    return {};
  }
  const out: Record<string, string> = {};
  for (const [sha, noteId] of Object.entries(raw as Record<string, unknown>)) {
    if (typeof noteId === "string" && noteId) {
      out[sha] = noteId;
    }
  }
  return out;
}

export async function createPaperNote(paperId: string, bodyMd: string): Promise<boolean> {
  const m = getActiveMessages();
  if (!bodyMd.trim()) return false;
  try {
    await getOpClient().note.create({
      selector: { id: paperId },
      bodyMd,
    });
    showToast(m.readerNotesSaved(), "ok");
    await reloadDetailIfSelected(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function savePaperNote(
  noteId: string,
  paperId: string,
  expectedRevision: number,
  bodyMd: string,
): Promise<boolean> {
  const m = getActiveMessages();
  if (!bodyMd.trim()) return false;
  try {
    await getOpClient().note.update({
      id: noteId,
      expectedRevision,
      bodyMd,
    });
    showToast(m.readerNotesSaved(), "ok");
    await reloadDetailIfSelected(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function deletePaperNote(noteId: string, paperId: string): Promise<boolean> {
  try {
    await getOpClient().note.delete({ id: noteId });
    await reloadDetailIfSelected(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function convertAttachmentToNote(
  attachmentId: string,
  paperId: string,
): Promise<boolean> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().note.fromAttachment({ attachmentId });
    showToast(
      res.alreadyImported ? m.attachmentAlreadyConvertedToast() : m.attachmentConvertedToast(),
      "ok",
    );
    await reloadDetailIfSelected(paperId);
    if (libraryStore.get().selectedPaperId === paperId) {
      setDetailTab("notes");
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function downloadOpenAccessPDF(paperId: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().paper.downloadPdf({ selector: { id: paperId } });
    if (res.queued && res.evidence) {
      showToast(m.oaDownloadQueuedToast(res.evidence.source || "open-access"), "ok");
    } else if (res.reason) {
      showToast(formatDownloadPdfReasonLabel(res.reason, m), "info");
    }
    await reloadDetailIfSelected(paperId);
    return res.queued;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function confirmPaperAsOK(
  paperId: string,
  expectedRevision: number,
): Promise<boolean> {
  const m = getActiveMessages();
  try {
    await getOpClient().paper.confirm({
      selector: { id: paperId },
      expectedRevision,
    });
    showToast(m.needsReviewConfirmedToast(), "ok");
    await Promise.all([reloadDetailIfSelected(paperId), loadLibrary(true, { preserveSelection: true })]);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function rejectPaperCandidates(
  paperId: string,
  expectedRevision: number,
): Promise<boolean> {
  const m = getActiveMessages();
  try {
    await getOpClient().paper.update({
      selector: { id: paperId },
      expectedRevision,
      extra: {
        needs_review_candidates: null,
        needs_review_reason: null,
      },
    });
    showToast(m.candidatesRejectedToast(), "info");
    await reloadDetailIfSelected(paperId);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function attachSupplementFiles(
  paperId: string,
  paths: string[],
): Promise<number> {
  if (!paths || paths.length === 0) return 0;
  let attached = 0;
  for (const path of paths) {
    try {
      await getOpClient().attachment.import({
        selector: { id: paperId },
        path,
        role: "supplement",
        linkMode: "managed",
      });
      attached++;
    } catch (err) {
      showOpError(err, "danger");
    }
  }
  if (attached > 0) {
    await reloadDetailIfSelected(paperId);
  }
  return attached;
}

export type PaperUpdatePatch = Omit<PaperUpdateIn, "selector" | "expectedRevision" | "requestId" | "dryRun">;

export async function updatePaperMetadata(
  paperId: string,
  expectedRevision: number,
  patch: PaperUpdatePatch,
  opts: { showSavedToast?: boolean } = {},
): Promise<{ ok: boolean; paper?: PaperGetOut }> {
  const m = getActiveMessages();
  try {
    const updated = await getOpClient().paper.update({
      selector: { id: paperId },
      expectedRevision,
      ...patch,
    });
    if (libraryStore.get().selectedPaperId === paperId && libraryStore.get().detailPaper?.id === paperId) {
      libraryStore.update((s) => ({ ...s, detailPaper: updated }));
    }
    if (opts.showSavedToast) {
      showToast(m.detailSavedToast(), "ok");
    }
    await Promise.all([
      loadLibrary(true, { preserveSelection: true }),
      reloadDetailIfSelected(paperId),
    ]);
    return { ok: true, paper: updated };
  } catch (err) {
    if (isRevisionConflictError(err)) {
      showToast(m.detailRevisionConflictToast(), "warn");
      await reloadDetailIfSelected(paperId);
      return { ok: false };
    }
    showOpError(err, "danger");
    return { ok: false };
  }
}


export async function batchRefreshMetadata(ids: string[]): Promise<number> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return 0;
  const m = getActiveMessages();
  try {
    const res = await getOpClient().paper.refresh({
      scope: { ids: cleanIds },
    });
    showToast(m.batchRefreshQueuedToast(res.queuedCount), "ok");
    return res.queuedCount;
  } catch (err) {
    showOpError(err, "danger");
    return 0;
  }
}

export async function batchUpdatePaperAttributes(
  ids: string[],
  patch: Pick<PaperUpdatePatch, "readStatus" | "flagged" | "private" | "rating">,
): Promise<number> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return 0;
  const m = getActiveMessages();
  const client = getOpClient();
  const byId = new Map(libraryStore.get().items.map((p) => [p.id, p]));
  let updated = 0;

  for (const id of cleanIds) {
    try {
      let rev = byId.get(id)?.revision;
      if (rev === undefined) {
        const fetched = await client.paper.get({ selector: { id } });
        rev = fetched.revision;
      }
      await client.paper.update({
        selector: { id },
        expectedRevision: rev,
        ...patch,
      });
      updated++;
    } catch (err) {
      if (isRevisionConflictError(err)) {
        try {
          const fresh = await client.paper.get({ selector: { id } });
          await client.paper.update({
            selector: { id },
            expectedRevision: fresh.revision,
            ...patch,
          });
          updated++;
        } catch (retryErr) {
          showOpError(retryErr, "danger");
        }
      } else {
        showOpError(err, "danger");
      }
    }
  }

  if (updated > 0) {
    showToast(m.batchUpdatedToast(updated), "ok");
    await Promise.all([
      loadLibrary(true, { preserveSelection: true }),
      cleanIds.includes(libraryStore.get().selectedPaperId ?? "")
        ? reloadDetailIfSelected(libraryStore.get().selectedPaperId!)
        : Promise.resolve(),
    ]);
  }
  return updated;
}
