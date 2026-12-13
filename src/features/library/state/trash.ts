import { getOpClient, opErrorHeadline } from "../../../api/client";
import { getActiveMessages } from "../../../i18n/localeState";
import { showToast, showOpError } from "../../../shell/app";
import { loadLibrary } from "./loading";
import { libraryStore } from "./store";

export async function previewSoftDeletePapers(
  ids: string[],
): Promise<{ deletedIds: string[]; planToken?: string } | null> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return null;
  try {
    const res = await getOpClient().paper.delete({
      scope: { ids: cleanIds },
      dryRun: true,
    });
    return { deletedIds: res.deletedIds ?? cleanIds, planToken: res.planToken };
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function commitSoftDeletePapers(
  ids: string[],
  planToken?: string,
): Promise<boolean> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return false;
  const m = getActiveMessages();
  try {
    await getOpClient().paper.delete({
      scope: { ids: cleanIds },
      planToken,
    });
    const cur = libraryStore.get();
    if (cur.selectedPaperId && cleanIds.includes(cur.selectedPaperId)) {
      libraryStore.update((s) => ({
        ...s,
        selectedPaperId: null,
        detailPaper: null,
        selectedPaperIds: [],
        multiSelectMode: false,
      }));
    } else {
      libraryStore.update((s) => ({
        ...s,
        selectedPaperIds: [],
        multiSelectMode: false,
      }));
    }
    showToast(m.trashMovedToast(), "info");
    await loadLibrary(true);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function commitRestorePapers(ids: string[]): Promise<boolean> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return false;
  const m = getActiveMessages();
  try {
    const res = await getOpClient().paper.restore({
      scope: { ids: cleanIds },
    });
    const restoredItems = res.restored ?? [];
    const hasDuplicates = restoredItems.some((it) => (it.duplicates?.length ?? 0) > 0);
    const keyReassigned = restoredItems.some((it) => Boolean(it.citationKeyReassigned));
    if (hasDuplicates) {
      showToast(m.trashRestoredDuplicateToast(), "warn");
    } else if (keyReassigned) {
      showToast(m.trashRestoredKeyReassignedToast(), "info");
    } else {
      showToast(m.trashRestoredToast(), "ok");
    }
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: null,
      detailPaper: null,
      selectedPaperIds: [],
      multiSelectMode: false,
    }));
    await loadLibrary(true);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export interface PurgePaperPlan {
  id: string;
  planToken?: string;
}

export interface PurgeCommitResult {
  ok: boolean;
  purgedCount: number;
  remaining: PurgePaperPlan[];
  failures: Array<{ id: string; message: string }>;
}

export async function previewPurgePapers(ids: string[]): Promise<PurgePaperPlan[] | null> {
  const cleanIds = Array.from(new Set(ids.filter(Boolean)));
  if (cleanIds.length === 0) return null;
  try {
    const plans: PurgePaperPlan[] = [];
    for (const id of cleanIds) {
      const res = await getOpClient().paper.purge({
        selector: { id },
        dryRun: true,
      });
      plans.push({ id, planToken: res.planToken });
    }
    return plans;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function commitPurgePapers(plans: PurgePaperPlan[]): Promise<PurgeCommitResult> {
  if (plans.length === 0) {
    return { ok: false, purgedCount: 0, remaining: [], failures: [] };
  }
  const m = getActiveMessages();
  const purgedSet = new Set<string>();
  const remaining: PurgePaperPlan[] = [];
  const failures: Array<{ id: string; message: string }> = [];

  for (const plan of plans) {
    try {
      await getOpClient().paper.purge({
        selector: { id: plan.id },
        planToken: plan.planToken,
      });
      purgedSet.add(plan.id);
    } catch (err) {
      const msg = opErrorHeadline(err);
      remaining.push(plan);
      failures.push({ id: plan.id, message: msg });
    }
  }

  if (purgedSet.size > 0) {
    libraryStore.update((s) => {
      const selectedCleared = s.selectedPaperId !== null && purgedSet.has(s.selectedPaperId);
      const nextSelectedIds = s.selectedPaperIds.filter((id) => !purgedSet.has(id));
      return {
        ...s,
        selectedPaperId: selectedCleared ? null : s.selectedPaperId,
        detailPaper: selectedCleared ? null : s.detailPaper,
        selectedPaperIds: nextSelectedIds,
        multiSelectMode: nextSelectedIds.length > 0 && s.multiSelectMode,
      };
    });
    await loadLibrary(true);
  }

  if (failures.length === 0) {
    showToast(m.trashPurgedToast(), "info");
    return { ok: true, purgedCount: purgedSet.size, remaining: [], failures: [] };
  }

  const firstErr = failures[0]!.message;
  if (purgedSet.size > 0) {
    showToast(m.trashPurgePartialToast(purgedSet.size, failures.length, firstErr), "warn");
  } else {
    showToast(firstErr, "danger");
  }
  return { ok: false, purgedCount: purgedSet.size, remaining, failures };
}

export async function previewEmptyTrash(): Promise<{
  purgedPaperIds: string[];
  planToken?: string;
} | null> {
  try {
    const res = await getOpClient().paper.purge({
      emptyTrash: true,
      dryRun: true,
    });
    return {
      purgedPaperIds: res.purgedPaperIds ?? [],
      planToken: res.planToken,
    };
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function commitEmptyTrash(planToken?: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    await getOpClient().paper.purge({
      emptyTrash: true,
      planToken,
    });
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: null,
      detailPaper: null,
      selectedPaperIds: [],
      multiSelectMode: false,
    }));
    showToast(m.trashPurgedToast(), "info");
    await loadLibrary(true);
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}
