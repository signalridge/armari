package sync

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

func (e *Engine) tombstoneCutoffMS(nowMS int64) int64 {
	retentionDays := e.tombstoneRetentionDays
	if retentionDays <= 0 {
		retentionDays = DefaultTombstoneRetentionDays
	}
	return nowMS - int64(retentionDays)*24*int64(time.Hour/time.Millisecond)
}

// PruneExpiredTombstonesFromSnapshot removes papers whose merged deleted_at
// timestamp is at or before cutoff (spec.md §19.3, G2). Papers restored on
// either side have DeletedAt == nil in the merged snapshot and are never purged.
func PruneExpiredTombstonesFromSnapshot(snap *SyncDirSnapshot, cutoff int64) []string {
	if snap == nil || len(snap.Papers) == 0 {
		return nil
	}
	var purged []string
	for _, pid := range SortedMapKeys(snap.Papers) {
		bundle := snap.Papers[pid]
		if bundle == nil || bundle.Paper.DeletedAt == nil {
			continue
		}
		if *bundle.Paper.DeletedAt <= cutoff {
			delete(snap.Papers, pid)
			purged = append(purged, pid)
		}
	}
	sort.Strings(purged)
	return purged
}

// PruneMergedResultPapers removes file and attachment entries belonging to
// purgedIDs from mergeRes so the post-merge Git commit or WebDAV manifest does
// not resurrect purged papers.
func PruneMergedResultPapers(mergeRes *MergeResult, purgedIDs []string) {
	if mergeRes == nil || len(purgedIDs) == 0 {
		return
	}
	purgedSet := make(map[string]bool, len(purgedIDs))
	prefixes := make([]string, 0, len(purgedIDs))
	for _, pid := range purgedIDs {
		purgedSet[pid] = true
		prefixes = append(prefixes, PaperRelDir(pid)+"/")
	}
	for rel := range mergeRes.MergedFiles {
		for _, pfx := range prefixes {
			if strings.HasPrefix(rel, pfx) {
				delete(mergeRes.MergedFiles, rel)
				mergeRes.DeletedFiles = append(mergeRes.DeletedFiles, rel)
				break
			}
		}
	}
	keptCopies := mergeRes.AttachmentCopies[:0]
	for _, ac := range mergeRes.AttachmentCopies {
		if purgedSet[ac.PaperID] {
			continue
		}
		keptCopies = append(keptCopies, ac)
	}
	mergeRes.AttachmentCopies = keptCopies
	if len(mergeRes.Conflicts) > 0 {
		keptConflicts := mergeRes.Conflicts[:0]
		for _, c := range mergeRes.Conflicts {
			if c.Entity == "paper" && purgedSet[c.EntityID] {
				continue
			}
			keptConflicts = append(keptConflicts, c)
		}
		mergeRes.Conflicts = keptConflicts
	}
}

// StageLinkedToManagedInSnapshot converts eligible linked attachments on
// non-deleted papers in snap into managed attachments AFTER fetch & merge (G2).
// Source files are copied ONLY into stageDir (never libraryDir before SQLite
// Import commits); snap is updated in place and updatedPaperJSON carries the
// re-marshaled paper.json payloads for the post-merge commit/manifest.
func StageLinkedToManagedInSnapshot(
	ctx context.Context,
	q SQLQuerier,
	libraryDir, stageDir string,
	snap *SyncDirSnapshot,
	nowMS int64,
	includePrivate bool,
) (updatedPaperJSON map[string][]byte, copies []MaterializationCopy, stagedFiles map[string]string, convertedPaperIDs map[string]bool, err error) {
	if snap == nil || len(snap.Papers) == 0 {
		return nil, nil, nil, nil, nil
	}

	// Load local absolute paths for linked attachments from SQLite.
	localLinked := make(map[string]string)
	lRows, err := q.QueryContext(ctx, `
		SELECT a.id, a.path
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.link_mode = 'linked'
		  AND (? = 1 OR p.private = 0)
	`, BoolToInt(includePrivate))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("query linked attachments for post-merge conversion: %w", err)
	}
	for lRows.Next() {
		var id, p string
		if sErr := lRows.Scan(&id, &p); sErr != nil {
			lRows.Close()
			return nil, nil, nil, nil, sErr
		}
		if p != "" {
			localLinked[id] = p
		}
	}
	lRows.Close()
	if err := lRows.Err(); err != nil {
		return nil, nil, nil, nil, err
	}

	// Track all existing managed paths (SQLite + snapshot) so generated names stay unique.
	usedPaths := make(map[string]bool)
	pRows, err := q.QueryContext(ctx, `SELECT path FROM attachments WHERE link_mode = 'managed'`)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	for pRows.Next() {
		var p string
		if pRows.Scan(&p) == nil && p != "" {
			usedPaths[filepath.ToSlash(strings.TrimSpace(p))] = true
		}
	}
	pRows.Close()
	for _, bundle := range snap.Papers {
		if bundle == nil {
			continue
		}
		for _, att := range bundle.Paper.Attachments {
			if att.LinkMode == model.LinkManaged && strings.TrimSpace(att.Path) != "" {
				usedPaths[filepath.ToSlash(strings.TrimSpace(att.Path))] = true
			}
		}
	}

	updatedPaperJSON = make(map[string][]byte)
	stagedFiles = make(map[string]string)
	convertedPaperIDs = make(map[string]bool)

	for _, pid := range SortedMapKeys(snap.Papers) {
		bundle := snap.Papers[pid]
		if bundle == nil || bundle.Paper.DeletedAt != nil {
			continue
		}
		paperChanged := false
		for i := range bundle.Paper.Attachments {
			att := &bundle.Paper.Attachments[i]
			if att.LinkMode != model.LinkLinked {
				continue
			}
			srcPath := localLinked[att.ID]
			if srcPath == "" || !filepath.IsAbs(srcPath) {
				continue
			}
			info, statErr := os.Stat(srcPath)
			if statErr != nil || info.IsDir() {
				continue
			}

			baseName := filepath.Base(srcPath)
			if baseName == "" || baseName == "." || baseName == string(filepath.Separator) {
				baseName = att.ID + ".pdf"
			}
			relDir := PaperRelDir(pid)
			candidate := path.Join(relDir, baseName)
			if usedPaths[candidate] || fileExists(filepath.Join(libraryDir, filepath.FromSlash(candidate))) {
				ext := path.Ext(baseName)
				stem := strings.TrimSuffix(baseName, ext)
				for idx := 2; idx < 10000; idx++ {
					cand := path.Join(relDir, fmt.Sprintf("%s-%d%s", stem, idx, ext))
					if !usedPaths[cand] && !fileExists(filepath.Join(libraryDir, filepath.FromSlash(cand))) {
						candidate = cand
						break
					}
				}
			}
			usedPaths[candidate] = true

			stagedDst := filepath.Join(stageDir, filepath.FromSlash(candidate))
			if cErr := CopyFileAtomicFsync(srcPath, stagedDst); cErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("stage converted linked attachment %s: %w", att.ID, cErr)
			}
			shaHex, size, hErr := FileSHA256AndSize(stagedDst)
			if hErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("hash staged converted attachment %s: %w", att.ID, hErr)
			}

			att.LinkMode = model.LinkManaged
			att.Path = candidate
			att.SHA256 = shaHex
			att.Size = size
			paperChanged = true

			stagedFiles[candidate] = stagedDst
			copies = append(copies, MaterializationCopy{
				TargetRel:      candidate,
				StagedRel:      candidate,
				ExpectedSHA256: shaHex,
			})
		}

		if paperChanged {
			if bundle.Paper.UpdatedAt < nowMS {
				bundle.Paper.UpdatedAt = nowMS
			} else {
				bundle.Paper.UpdatedAt++
			}
			paperBytes, mErr := MarshalDeterministicJSON(bundle.Paper)
			if mErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("marshal converted paper %s: %w", pid, mErr)
			}
			updatedPaperJSON[path.Join(PaperRelDir(pid), "paper.json")] = paperBytes
			convertedPaperIDs[pid] = true
		}
	}

	return updatedPaperJSON, copies, stagedFiles, convertedPaperIDs, nil
}

// StripExcludedPrivatePapersFromSnapshot removes any locally private paper IDs
// from snap when IncludePrivate=false so remote edits to locally private papers
// are ignored locally and never re-added to the remote manifest/tree (H5).
func StripExcludedPrivatePapersFromSnapshot(snap *SyncDirSnapshot, privateIDs map[string]bool) []string {
	if snap == nil || len(privateIDs) == 0 || len(snap.Papers) == 0 {
		return nil
	}
	var stripped []string
	for pid := range privateIDs {
		if _, ok := snap.Papers[pid]; ok {
			delete(snap.Papers, pid)
			stripped = append(stripped, pid)
		}
	}
	sort.Strings(stripped)
	return stripped
}

// FindOpaqueRemotePrivatePaperIDs returns paper IDs present in tree whose
// paper.json has private=true and that are not locally private on this peer
// (J3). When IncludePrivate=false, these remote private papers must never be
// imported or materialized locally, and must be preserved verbatim in the
// remote Git tree / WebDAV manifest so this peer never deletes another peer's
// private papers. Fails closed on snapshot read/parse errors.
func FindOpaqueRemotePrivatePaperIDs(tree TreeReader, localPrivateIDs map[string]bool) (map[string]bool, error) {
	if tree == nil {
		return nil, nil
	}
	snap, err := ParseSnapshot(tree)
	if err != nil {
		return nil, fmt.Errorf("parse snapshot for opaque private papers: %w", err)
	}
	if snap == nil || len(snap.Papers) == 0 {
		return nil, nil
	}
	out := make(map[string]bool)
	for pid, bundle := range snap.Papers {
		if bundle != nil && bundle.Paper.Private && !localPrivateIDs[pid] {
			out[pid] = true
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ClassifyRemotePrivatePapers splits remote papers whose paper.json has
// private=true (and that are not locally private on this peer) into:
//   - opaqueIDs: absent in localTree OR unchanged between baseTree and localTree
//     (fast path: carry remoteTree entries forward verbatim, never import locally).
//   - transitionedIDs: present in localTree AND modified locally relative to
//     baseTree (or absent from baseTree). Their merged private=true bundle is
//     published to the remote so offline edits/notes/annotations/attachments are
//     never lost, while the paper is stripped from local Import and a
//     sync_conflicts notice is recorded.
//
// Fails closed on snapshot read/parse errors.
func ClassifyRemotePrivatePapers(
	baseTree, localTree, remoteTree TreeReader,
	localPrivateIDs map[string]bool,
) (opaqueIDs, transitionedIDs map[string]bool, err error) {
	if remoteTree == nil {
		return nil, nil, nil
	}
	remoteSnap, err := ParseSnapshot(remoteTree)
	if err != nil {
		return nil, nil, fmt.Errorf("parse remote snapshot for private classification: %w", err)
	}
	if remoteSnap == nil || len(remoteSnap.Papers) == 0 {
		return nil, nil, nil
	}
	candidates := make(map[string]bool)
	for pid, bundle := range remoteSnap.Papers {
		if bundle != nil && bundle.Paper.Private && !localPrivateIDs[pid] {
			candidates[pid] = true
		}
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	if localTree == nil {
		return candidates, nil, nil
	}
	localSnap, err := ParseSnapshot(localTree)
	if err != nil {
		return nil, nil, fmt.Errorf("parse local snapshot for private classification: %w", err)
	}
	if localSnap == nil || len(localSnap.Papers) == 0 {
		return candidates, nil, nil
	}
	var baseSnap *SyncDirSnapshot
	if baseTree != nil {
		bs, bErr := ParseSnapshot(baseTree)
		if bErr != nil {
			return nil, nil, fmt.Errorf("parse base snapshot for private classification: %w", bErr)
		}
		baseSnap = bs
	}
	opaqueIDs = make(map[string]bool)
	transitionedIDs = make(map[string]bool)
	for pid := range candidates {
		localB, inLocal := localSnap.Papers[pid]
		if !inLocal || localB == nil {
			opaqueIDs[pid] = true
			continue
		}
		if baseSnap != nil {
			if baseB := baseSnap.Papers[pid]; baseB != nil && bundlesEqual(baseB, localB) {
				opaqueIDs[pid] = true
				continue
			}
		}
		transitionedIDs[pid] = true
	}
	if len(opaqueIDs) == 0 {
		opaqueIDs = nil
	}
	if len(transitionedIDs) == 0 {
		transitionedIDs = nil
	}
	return opaqueIDs, transitionedIDs, nil
}

// PrepareTransitionedRemotePrivatePapers ensures every transitioned paper in
// mergeRes/snap stays private=true in the merged files published to the remote,
// records a sync_conflicts notice (entity="paper", field="private") on mergeRes
// so the user learns the paper became private elsewhere, and strips the paper
// from snap so local Import removes it from this IncludePrivate=false peer.
// It returns the stripped bundles so WebDAV can still include their attachments
// in the published remote manifest.
func PrepareTransitionedRemotePrivatePapers(
	mergeRes *MergeResult,
	snap *SyncDirSnapshot,
	transitionedIDs map[string]bool,
	localDev string,
	nowMS int64,
) ([]*SyncPaperBundle, error) {
	if len(transitionedIDs) == 0 || snap == nil {
		return nil, nil
	}
	localDev = strings.TrimSpace(localDev)
	if localDev == "" {
		localDev = "local"
	}
	var bundles []*SyncPaperBundle
	for _, pid := range SortedMapKeys(transitionedIDs) {
		if bundle, ok := snap.Papers[pid]; ok && bundle != nil {
			if !bundle.Paper.Private {
				bundle.Paper.Private = true
				if mergeRes != nil && mergeRes.MergedFiles != nil {
					b, err := MarshalDeterministicJSON(bundle.Paper)
					if err != nil {
						return nil, fmt.Errorf("marshal transitioned private paper %s: %w", pid, err)
					}
					mergeRes.MergedFiles[path.Join(PaperRelDir(pid), "paper.json")] = b
				}
			}
			bundles = append(bundles, bundle)
			delete(snap.Papers, pid)
		}
		if mergeRes != nil {
			hasPrivateConflict := false
			for _, c := range mergeRes.Conflicts {
				if c.Entity == "paper" && c.EntityID == pid && c.Field == "private" {
					hasPrivateConflict = true
					break
				}
			}
			if !hasPrivateConflict {
				mergeRes.Conflicts = append(mergeRes.Conflicts, SyncConflict{
					Entity:        "paper",
					EntityID:      pid,
					Field:         "private",
					Kept:          "true",
					Discarded:     "false",
					DiscardedFrom: localDev,
					CreatedAt:     nowMS,
				})
			}
		}
	}
	return bundles, nil
}

// FilterAttachmentCopiesExcluding returns a copy of copies with entries whose
// PaperID is in excludeIDs removed.
func FilterAttachmentCopiesExcluding(copies []AttachmentCopyInstruction, excludeIDs map[string]bool) []AttachmentCopyInstruction {
	if len(copies) == 0 || len(excludeIDs) == 0 {
		return copies
	}
	out := make([]AttachmentCopyInstruction, 0, len(copies))
	for _, ac := range copies {
		if excludeIDs[ac.PaperID] {
			continue
		}
		out = append(out, ac)
	}
	return out
}

// IndexLocalVerifiedFilesBySHA maps lowercase SHA-256 -> relative path in
// libraryDir for every local managed attachment whose file exists on disk, is
// not an LFS pointer, and matches its DB hash (H7). Used to materialize
// peer-created conflict copies directly from local verified files as state='ok'.
func IndexLocalVerifiedFilesBySHA(libraryDir string, localManagedAtts []SyncableManagedAttachment) map[string]string {
	if libraryDir == "" || len(localManagedAtts) == 0 {
		return nil
	}
	bySHA := make(map[string]string, len(localManagedAtts))
	for _, att := range localManagedAtts {
		rel := filepath.ToSlash(strings.TrimSpace(att.Path))
		if rel == "" {
			continue
		}
		full := filepath.Join(libraryDir, filepath.FromSlash(rel))
		if isPtr, pErr := FileIsLFSPointer(full); pErr != nil || isPtr {
			continue
		}
		diskSHA := att.SHA256
		if !att.UnchangedOnDisk(full) {
			var hErr error
			if diskSHA, _, hErr = FileSHA256AndSize(full); hErr != nil {
				continue
			}
		}
		normDisk := strings.ToLower(strings.TrimSpace(diskSHA))
		if len(normDisk) != 64 {
			continue
		}
		if att.SHA256 != "" && !strings.EqualFold(normDisk, att.SHA256) {
			continue
		}
		if _, exists := bySHA[normDisk]; !exists {
			bySHA[normDisk] = rel
		}
	}
	return bySHA
}
