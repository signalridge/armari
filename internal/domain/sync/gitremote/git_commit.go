package gitremote

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
)

func formatLFSPointer(shaHex string, size int64) []byte {
	return []byte(fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n",
		strings.ToLower(strings.TrimSpace(shaHex)), size))
}

func ensureLFSObjectCached(gitRepoDir, srcPath, shaHex string) error {
	shaHex = strings.ToLower(strings.TrimSpace(shaHex))
	if len(shaHex) != 64 {
		return fmt.Errorf("invalid lfs object sha256 %q", shaHex)
	}
	objPath := filepath.Join(gitRepoDir, ".git", "lfs", "objects", shaHex[:2], shaHex[2:4], shaHex)
	if _, err := os.Stat(objPath); err == nil {
		return nil
	}
	return armsync.CopyFileAtomicFsync(srcPath, objPath)
}

// commitLocalGitSnapshot builds a Git commit inside gitRepoDir directly from
// SQLite's exported metadata (in exportMetaDir) and verified managed
// attachments in libraryDir (read-only), using a temporary GIT_INDEX_FILE.
// libraryDir is NEVER modified by this function.
func commitLocalGitSnapshot(
	ctx context.Context,
	gitRepoDir, libraryDir, exportMetaDir, branch, parentRev string,
	localPaths []string,
	managedAtts []armsync.SyncableManagedAttachment,
	preserveEntries map[string]gitTreeEntry,
	committerName, committerEmail, msg string,
	skipPDFs bool,
) (string, bool, error) {
	if committerName == "" {
		committerName = "armari"
	}
	if committerEmail == "" {
		committerEmail = "armari@local"
	}
	if branch == "" {
		branch = armsync.DefaultBranch
	}

	var parentEntries map[string]gitTreeEntry
	if parentRev != "" {
		var err error
		parentEntries, err = listGitTreeEntries(ctx, gitRepoDir, parentRev)
		if err != nil {
			return "", false, fmt.Errorf("list parent git tree %s: %w", parentRev, err)
		}
	}

	gObj := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	indexEntries := make(map[string]gitTreeEntry, len(localPaths)+len(managedAtts))
	opaquePaperIDs := paperIDsFromGitTreeEntries(preserveEntries)

	allowedSet := make(map[string]bool, len(localPaths))
	for _, rel := range localPaths {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		allowedSet[rel] = true
		if !armsync.IsSyncMetaPath(rel) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(exportMetaDir, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("read exported %s: %w", rel, err)
		}
		expectedOID := gitBlobOID(data)
		if pe, ok := parentEntries[rel]; ok && pe.oid == expectedOID {
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: pe.oid}
			continue
		}
		oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(data), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", false, fmt.Errorf("hash exported %s: %w", rel, err)
		}
		indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
	}

	for _, att := range managedAtts {
		rel := att.Path
		if rel == "" || !allowedSet[rel] {
			continue
		}
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		isPDF := strings.EqualFold(filepath.Ext(rel), ".pdf")
		if skipPDFs && isPDF {
			continue
		}
		full := filepath.Join(libraryDir, filepath.FromSlash(rel))
		if isPDF {
			shaHex := att.SHA256
			size := att.Size
			// The parent commit already carries this pointer and the file has not
			// changed since it was hashed: its LFS object needs no new copy.
			if pe, ok := parentEntries[rel]; ok && att.UnchangedOnDisk(full) &&
				pe.oid == gitBlobOID(formatLFSPointer(shaHex, size)) {
				indexEntries[rel] = gitTreeEntry{mode: "100644", oid: pe.oid}
				continue
			}
			if _, statErr := os.Stat(full); statErr == nil {
				if isPtr, pErr := armsync.FileIsLFSPointer(full); pErr == nil && !isPtr {
					diskSHA, diskSize, hErr := armsync.FileSHA256AndSize(full)
					if hErr != nil {
						return "", false, fmt.Errorf("hash managed attachment %s: %w", rel, hErr)
					}
					if shaHex == "" || strings.EqualFold(diskSHA, shaHex) {
						shaHex = diskSHA
						size = diskSize
						if err := ensureLFSObjectCached(gitRepoDir, full, shaHex); err != nil {
							return "", false, fmt.Errorf("cache lfs object for %s: %w", rel, err)
						}
					}
				}
			}
			if shaHex == "" {
				continue
			}
			ptrBytes := formatLFSPointer(shaHex, size)
			expectedOID := gitBlobOID(ptrBytes)
			if pe, ok := parentEntries[rel]; ok && pe.oid == expectedOID {
				indexEntries[rel] = gitTreeEntry{mode: "100644", oid: pe.oid}
				continue
			}
			oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(ptrBytes), "hash-object", "-w", "--stdin")
			if err != nil {
				return "", false, fmt.Errorf("hash lfs pointer %s: %w", rel, err)
			}
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
			continue
		}

		// Non-PDF managed attachment: store directly as git blob.
		if data, rErr := os.ReadFile(full); rErr == nil {
			expectedOID := gitBlobOID(data)
			if pe, ok := parentEntries[rel]; ok && pe.oid == expectedOID {
				indexEntries[rel] = gitTreeEntry{mode: "100644", oid: pe.oid}
				continue
			}
			oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(data), "hash-object", "-w", "--stdin")
			if err != nil {
				return "", false, fmt.Errorf("hash managed attachment %s: %w", rel, err)
			}
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
		} else if pe, ok := parentEntries[rel]; ok {
			indexEntries[rel] = pe
		}
	}

	// J3: Preserve opaque remote-private paper entries verbatim from parentRev
	// so peers with IncludePrivate=false never delete another peer's private papers
	// or push a hybrid tree mixing local files with remote private metadata.
	replaceOpaqueGitIndexEntries(indexEntries, opaquePaperIDs, preserveEntries)

	tmpFile, err := os.CreateTemp("", "armari-git-local-idx-*")
	if err != nil {
		return "", false, fmt.Errorf("create temp local git index: %w", err)
	}
	tmpIdx := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Remove(tmpIdx)
	defer func() {
		_ = os.Remove(tmpIdx)
	}()

	var idxBuf bytes.Buffer
	sortedIndexPaths := make([]string, 0, len(indexEntries))
	for rel := range indexEntries {
		sortedIndexPaths = append(sortedIndexPaths, rel)
	}
	sort.Strings(sortedIndexPaths)
	for _, rel := range sortedIndexPaths {
		e := indexEntries[rel]
		mode := e.mode
		if mode == "" {
			mode = "100644"
		}
		_, _ = fmt.Fprintf(&idxBuf, "%s blob %s\t%s\x00", mode, e.oid, rel)
	}

	gIdx := &gitRunner{
		repoDir:  gitRepoDir,
		skipLFS:  true,
		extraEnv: []string{"GIT_INDEX_FILE=" + tmpIdx},
	}
	if idxBuf.Len() > 0 {
		if _, err := gIdx.runWithInput(ctx, &idxBuf, "update-index", "-z", "--index-info"); err != nil {
			return "", false, fmt.Errorf("populate temp local git index: %w", err)
		}
	}
	treeOut, err := gIdx.run(ctx, "write-tree")
	if err != nil {
		return "", false, fmt.Errorf("write local git tree: %w", err)
	}
	treeOID := strings.TrimSpace(treeOut)

	if parentRev != "" {
		if parentTreeOut, tErr := gObj.run(ctx, "rev-parse", parentRev+"^{tree}"); tErr == nil && strings.TrimSpace(parentTreeOut) == treeOID {
			return parentRev, false, nil
		}
	}

	commitArgs := []string{"commit-tree", treeOID}
	if parentRev != "" {
		commitArgs = append(commitArgs, "-p", parentRev)
	}
	gCommit := &gitRunner{
		repoDir: gitRepoDir,
		skipLFS: true,
		extraEnv: []string{
			"GIT_AUTHOR_NAME=" + committerName,
			"GIT_AUTHOR_EMAIL=" + committerEmail,
			"GIT_COMMITTER_NAME=" + committerName,
			"GIT_COMMITTER_EMAIL=" + committerEmail,
		},
	}
	revOut, err := gCommit.runWithInput(ctx, strings.NewReader(msg+"\n"), commitArgs...)
	if err != nil {
		return "", false, fmt.Errorf("commit local git tree: %w", err)
	}
	newRev := strings.TrimSpace(revOut)
	if err := updateGitRepoHead(ctx, gitRepoDir, branch, newRev); err != nil {
		return "", false, err
	}
	return newRev, true, nil
}

// smudgeGitBlobToFile extracts relPath from git commit rev inside gitRepoDir
// into dstPath (temp file + fsync + rename), running `git lfs smudge` when the
// blob is an LFS pointer. Never mutates gitRepoDir's working tree or HEAD.
func smudgeGitBlobToFile(ctx context.Context, gitRepoDir, rev, relPath, dstPath string, creds armsync.Credentials) error {
	gCat := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	var rawBuf bytes.Buffer
	if err := gCat.runWithIO(ctx, nil, &rawBuf, "cat-file", "blob", rev+":"+relPath); err != nil {
		return fmt.Errorf("read git blob %s:%s: %w", rev, relPath, err)
	}
	raw := rawBuf.Bytes()
	if _, _, isPtr := armsync.ParseLFSPointer(raw); !isPtr {
		return armsync.WriteFileAtomicFsync(dstPath, raw)
	}

	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".armari-lfs-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	gSmudge := &gitRunner{
		repoDir: gitRepoDir,
		creds:   creds,
	}
	if err := gSmudge.runWithIO(ctx, bytes.NewReader(raw), tmp, "lfs", "smudge"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	armsync.SyncDir(dir)
	return nil
}

// stageGitMaterializationPlan stages all binary files needed by targetRev into
// stageDir and builds a durable MaterializationPlan WITHOUT writing, renaming,
// or deleting anything in libraryDir.
func stageGitMaterializationPlan(
	ctx context.Context,
	gitRepoDir, libraryDir, stageDir, targetRev, fetchRev string,
	snap *armsync.SyncDirSnapshot,
	mergeRes *armsync.MergeResult,
	localManagedSHAs map[string]string,
	localVerifiedBySHA map[string]string,
	preStagedCopies []armsync.MaterializationCopy,
	preStagedFiles map[string]string,
	excludeLFSPaperIDs map[string]bool,
	creds armsync.Credentials,
	onDemandPDF, skipPDFs bool,
) (plan armsync.MaterializationPlan, stagedFiles map[string]string, remoteOnly map[string]bool, err error) {
	plan = armsync.MaterializationPlan{Revision: targetRev}
	stagedFiles = make(map[string]string, len(preStagedFiles))
	remoteOnly = make(map[string]bool)
	for rel, p := range preStagedFiles {
		stagedFiles[rel] = p
	}
	plan.Copies = append(plan.Copies, preStagedCopies...)

	cleanupOnErr := func() {
		_ = os.RemoveAll(stageDir)
	}

	// Pre-fetch remote LFS objects into gitRepoDir/.git/lfs/objects before
	// staging so network failures leave libraryDir and SQLite untouched.
	// Exclude private paper directories when IncludePrivate=false (J3).
	if !onDemandPDF && !skipPDFs && fetchRev != "" {
		gFetch := &gitRunner{
			repoDir: gitRepoDir,
			creds:   creds,
			skipLFS: false,
		}
		if len(excludeLFSPaperIDs) > 0 {
			excludeCfgPath, cfgErr := writeLFSExcludeConfig(stageDir, excludeLFSPaperIDs)
			if cfgErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("write lfs exclude config: %w", cfgErr)
			}
			defer func() { _ = os.Remove(excludeCfgPath) }()
			gFetch.globalConfig = excludeCfgPath
		}
		if _, fErr := gFetch.run(ctx, "lfs", "fetch", "origin", fetchRev); fErr != nil {
			cleanupOnErr()
			return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("git lfs fetch %s: %w", fetchRev, fErr)
		}
	}

	// 1. Preserve locally-owned real PDFs that are conflict-renamed in mergeRes
	// (applies to BOTH OnDemandPDF=true and OnDemandPDF=false so local state='ok'
	// PDFs are never replaced with LFS pointers or lost).
	savedLocalConflictSources := make(map[string]string) // sourceRel -> sha256 saved to conflict copy
	if mergeRes != nil {
		for _, ac := range mergeRes.AttachmentCopies {
			if ac.TargetPath == "" || ac.SourceSide != "local" || ac.SourcePath == ac.TargetPath {
				continue
			}
			srcFull, sErr := armsync.SafeJoinUnderRoot(libraryDir, ac.SourcePath)
			if sErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid renamed local attachment source %q: %w", ac.SourcePath, sErr)
			}
			if isPtr, pErr := armsync.FileIsLFSPointer(srcFull); pErr == nil && !isPtr {
				gotSHA, _, hErr := armsync.FileSHA256AndSize(srcFull)
				if hErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("hash renamed local attachment %s: %w", ac.SourcePath, hErr)
				}
				targetRel, tErr := armsync.ValidateSyncRelPath(ac.TargetPath)
				if tErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid renamed local attachment target %q: %w", ac.TargetPath, tErr)
				}
				stagedDst, dErr := armsync.SafeJoinUnderRoot(stageDir, targetRel)
				if dErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid renamed local staged target %q: %w", targetRel, dErr)
				}
				if cErr := armsync.CopyFileAtomicFsync(srcFull, stagedDst); cErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("stage renamed local attachment %s -> %s: %w", ac.SourcePath, targetRel, cErr)
				}
				stagedFiles[targetRel] = stagedDst
				savedLocalConflictSources[filepath.ToSlash(ac.SourcePath)] = strings.ToLower(gotSHA)
				plan.Copies = append(plan.Copies, armsync.MaterializationCopy{
					TargetRel:      targetRel,
					StagedRel:      targetRel,
					ExpectedSHA256: gotSHA,
					KnownOldSHA256: localManagedSHAs[targetRel],
				})
			}
		}
	}

	// 1b. H7: Match any attachment in snap (fast-forward OR merge, including
	// peer-created conflict copies or renames) against locally verified files on
	// disk by SHA-256 so verified local PDFs are staged directly into the new
	// target path and imported as state='ok' (never downgraded to 'remote').
	if len(localVerifiedBySHA) > 0 && snap != nil {
		for _, pid := range armsync.SortedMapKeys(snap.Papers) {
			bundle := snap.Papers[pid]
			if bundle == nil {
				continue
			}
			for _, att := range bundle.Paper.Attachments {
				if att.LinkMode != model.LinkManaged || strings.TrimSpace(att.Path) == "" {
					continue
				}
				rel, rErr := armsync.ValidateSyncRelPath(att.Path)
				if rErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git attachment path %q: %w", att.Path, rErr)
				}
				if _, already := stagedFiles[rel]; already {
					continue
				}
				wantSHA := strings.ToLower(strings.TrimSpace(att.SHA256))
				if len(wantSHA) != 64 {
					continue
				}
				full, fErr := armsync.SafeJoinUnderRoot(libraryDir, rel)
				if fErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git attachment path %q: %w", rel, fErr)
				}
				if isPtr, pErr := armsync.FileIsLFSPointer(full); pErr == nil && !isPtr {
					if diskSHA, _, hErr := armsync.FileSHA256AndSize(full); hErr == nil && strings.EqualFold(diskSHA, wantSHA) {
						continue
					}
				}
				srcRel, ok := localVerifiedBySHA[wantSHA]
				if !ok || srcRel == "" {
					continue
				}
				srcFull, sErr := armsync.SafeJoinUnderRoot(libraryDir, srcRel)
				if sErr != nil {
					continue
				}
				stagedDst, dErr := armsync.SafeJoinUnderRoot(stageDir, rel)
				if dErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git staged path %q: %w", rel, dErr)
				}
				if cErr := armsync.CopyFileAtomicFsync(srcFull, stagedDst); cErr != nil {
					cleanupOnErr()
					return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("stage locally verified file %s -> %s: %w", srcRel, rel, cErr)
				}
				stagedFiles[rel] = stagedDst
				if srcRel != rel {
					savedLocalConflictSources[srcRel] = wantSHA
				}
				plan.Copies = append(plan.Copies, armsync.MaterializationCopy{
					TargetRel:      rel,
					StagedRel:      rel,
					ExpectedSHA256: wantSHA,
					KnownOldSHA256: localManagedSHAs[rel],
				})
			}
		}
	}

	targetEntries, err := listGitTreeEntries(ctx, gitRepoDir, targetRev)
	if err != nil {
		cleanupOnErr()
		return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("inspect git commit %s for staging: %w", targetRev, err)
	}

	// 2. Stage remote attachments (when !onDemandPDF) or mark remote-only paths
	// (when onDemandPDF) so Import computes exact states before touching libraryDir.
	for _, pid := range armsync.SortedMapKeys(snap.Papers) {
		bundle := snap.Papers[pid]
		for _, att := range bundle.Paper.Attachments {
			if att.LinkMode != model.LinkManaged || strings.TrimSpace(att.Path) == "" {
				continue
			}
			rel, rErr := armsync.ValidateSyncRelPath(att.Path)
			if rErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git attachment path %q: %w", att.Path, rErr)
			}
			if skipPDFs && strings.EqualFold(filepath.Ext(rel), ".pdf") {
				continue
			}
			if _, already := stagedFiles[rel]; already {
				continue
			}

			// If libraryDir already holds the exact verified real file, keep it untouched.
			full, fErr := armsync.SafeJoinUnderRoot(libraryDir, rel)
			if fErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git attachment path %q: %w", rel, fErr)
			}
			if isPtr, pErr := armsync.FileIsLFSPointer(full); pErr == nil && !isPtr {
				if att.SHA256 == "" {
					continue
				}
				if diskSHA, _, hErr := armsync.FileSHA256AndSize(full); hErr == nil && strings.EqualFold(diskSHA, att.SHA256) {
					continue
				}
			}

			if onDemandPDF {
				// Never download new remote PDFs when OnDemandPDF=true; mark remote-only
				// so Import records state='remote', and schedule stale-collision cleanup
				// (which conflict-renames any unindexed or externally modified local file).
				remoteOnly[rel] = true
				if _, statErr := os.Stat(full); statErr == nil {
					plan.RemoveStaleCollisions = append(plan.RemoveStaleCollisions, armsync.MaterializationStaleCollision{
						Rel:                 rel,
						RejectIfSHA256:      strings.ToLower(strings.TrimSpace(att.SHA256)),
						ExpectedStaleSHA256: savedLocalConflictSources[rel],
					})
				}
				continue
			}

			if _, inTarget := targetEntries[rel]; !inTarget {
				continue
			}
			stagedDst, dErr := armsync.SafeJoinUnderRoot(stageDir, rel)
			if dErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("invalid git staged attachment path %q: %w", rel, dErr)
			}
			if sErr := smudgeGitBlobToFile(ctx, gitRepoDir, targetRev, rel, stagedDst, creds); sErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("stage git attachment %s: %w", rel, sErr)
			}
			if isPtr, pErr := armsync.FileIsLFSPointer(stagedDst); pErr != nil || isPtr {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("staged git attachment %s is still an LFS pointer", rel)
			}
			wantSHA := strings.ToLower(strings.TrimSpace(att.SHA256))
			gotSHA, _, hErr := armsync.FileSHA256AndSize(stagedDst)
			if hErr != nil {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("hash staged git attachment %s: %w", rel, hErr)
			}
			if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
				cleanupOnErr()
				return armsync.MaterializationPlan{}, nil, nil, fmt.Errorf("staged git attachment %s sha256 mismatch: got %s, want %s", rel, gotSHA, wantSHA)
			}
			stagedFiles[rel] = stagedDst
			plan.Copies = append(plan.Copies, armsync.MaterializationCopy{
				TargetRel:      rel,
				StagedRel:      rel,
				ExpectedSHA256: gotSHA,
				KnownOldSHA256: localManagedSHAs[rel],
			})
		}
	}

	if !plan.IsEmpty() {
		if err := armsync.PersistPlanToStageDir(stageDir, plan); err != nil {
			cleanupOnErr()
			return armsync.MaterializationPlan{}, nil, nil, err
		}
	}
	return plan, stagedFiles, remoteOnly, nil
}

// buildGitMergeCommit constructs the 2-parent merge commit inside gitRepoDir
// using a temporary GIT_INDEX_FILE without modifying libraryDir, .git/index,
// or refs/heads/<branch>.
func buildGitMergeCommit(
	ctx context.Context,
	gitRepoDir, libraryDir, localRev, remoteRev string,
	mergeRes *armsync.MergeResult,
	extraStagedFiles map[string]string,
	preserveEntries map[string]gitTreeEntry,
	skipPDFs bool,
	committerName, committerEmail string,
	onPhase func(phase string) error,
) (string, error) {
	localEntries, err := listGitTreeEntries(ctx, gitRepoDir, localRev)
	if err != nil {
		return "", fmt.Errorf("list local git tree %s: %w", localRev, err)
	}
	remoteEntries, err := listGitTreeEntries(ctx, gitRepoDir, remoteRev)
	if err != nil {
		return "", fmt.Errorf("list remote git tree %s: %w", remoteRev, err)
	}

	tmpFile, err := os.CreateTemp("", "armari-git-idx-*")
	if err != nil {
		return "", fmt.Errorf("create temp git index: %w", err)
	}
	tmpIdx := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Remove(tmpIdx)
	defer func() {
		_ = os.Remove(tmpIdx)
	}()

	gObj := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	indexEntries := make(map[string]gitTreeEntry, len(mergeRes.MergedFiles)+len(mergeRes.AttachmentCopies))

	// Stage deterministic JSON, Markdown, and config files into the object store.
	mergedPaths := make([]string, 0, len(mergeRes.MergedFiles))
	for rel := range mergeRes.MergedFiles {
		mergedPaths = append(mergedPaths, rel)
	}
	opaquePaperIDs := paperIDsFromGitTreeEntries(preserveEntries)

	sort.Strings(mergedPaths)
	for _, rel := range mergedPaths {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		data := mergeRes.MergedFiles[rel]
		expectedOID := gitBlobOID(data)
		if le, ok := localEntries[rel]; ok && le.oid == expectedOID {
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: le.oid}
			continue
		}
		if re, ok := remoteEntries[rel]; ok && re.oid == expectedOID {
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: re.oid}
			continue
		}
		oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(data), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", fmt.Errorf("hash merged file %s: %w", rel, err)
		}
		indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
	}

	// Stage attachment blobs directly by git tree entry (preserving LFS pointers
	// without invoking clean/smudge filters or touching libraryDir).
	for _, ac := range mergeRes.AttachmentCopies {
		if ac.TargetPath == "" {
			continue
		}
		if pid := armsync.PaperIDFromRelPath(ac.TargetPath); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		if skipPDFs && strings.EqualFold(filepath.Ext(ac.TargetPath), ".pdf") {
			continue
		}
		if ac.SourceSide == "remote" {
			re, ok := remoteEntries[ac.SourcePath]
			if !ok {
				return "", fmt.Errorf("remote attachment %s missing from commit %s", ac.SourcePath, remoteRev)
			}
			indexEntries[ac.TargetPath] = re
			continue
		}
		if le, ok := localEntries[ac.SourcePath]; ok {
			indexEntries[ac.TargetPath] = le
			continue
		}
		// Fallback if local attachment exists on disk in libraryDir.
		srcFull := filepath.Join(libraryDir, filepath.FromSlash(ac.SourcePath))
		if _, statErr := os.Stat(srcFull); statErr == nil {
			if strings.EqualFold(filepath.Ext(ac.TargetPath), ".pdf") {
				shaHex, sz, hErr := armsync.FileSHA256AndSize(srcFull)
				if hErr != nil {
					return "", fmt.Errorf("hash local pdf %s: %w", ac.SourcePath, hErr)
				}
				if err := ensureLFSObjectCached(gitRepoDir, srcFull, shaHex); err != nil {
					return "", err
				}
				ptr := formatLFSPointer(shaHex, sz)
				oidOut, hErr := gObj.runWithInput(ctx, bytes.NewReader(ptr), "hash-object", "-w", "--stdin")
				if hErr != nil {
					return "", fmt.Errorf("hash local lfs pointer %s: %w", ac.SourcePath, hErr)
				}
				indexEntries[ac.TargetPath] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
			} else if raw, rErr := os.ReadFile(srcFull); rErr == nil {
				oidOut, hErr := gObj.runWithInput(ctx, bytes.NewReader(raw), "hash-object", "-w", "--stdin")
				if hErr != nil {
					return "", fmt.Errorf("hash local attachment %s: %w", ac.SourcePath, hErr)
				}
				indexEntries[ac.TargetPath] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
			}
		}
	}

	// Stage post-merge converted linked attachments (staged in stageDir, never libraryDir).
	if len(extraStagedFiles) > 0 {
		for _, rel := range armsync.SortedMapKeys(extraStagedFiles) {
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
				continue
			}
			stagedPath := extraStagedFiles[rel]
			if skipPDFs && strings.EqualFold(filepath.Ext(rel), ".pdf") {
				continue
			}
			if err := addStagedFileToGitIndexEntries(ctx, gObj, gitRepoDir, rel, stagedPath, indexEntries); err != nil {
				return "", err
			}
		}
	}

	// J3: Preserve opaque remote-private paper entries verbatim so peers with
	// IncludePrivate=false never delete another peer's private papers on merge.
	replaceOpaqueGitIndexEntries(indexEntries, opaquePaperIDs, preserveEntries)

	var idxBuf bytes.Buffer
	sortedIndexPaths := make([]string, 0, len(indexEntries))
	for rel := range indexEntries {
		sortedIndexPaths = append(sortedIndexPaths, rel)
	}
	sort.Strings(sortedIndexPaths)
	for _, rel := range sortedIndexPaths {
		e := indexEntries[rel]
		mode := e.mode
		if mode == "" {
			mode = "100644"
		}
		_, _ = fmt.Fprintf(&idxBuf, "%s blob %s\t%s\x00", mode, e.oid, rel)
	}

	gIdx := &gitRunner{
		repoDir:  gitRepoDir,
		skipLFS:  true,
		extraEnv: []string{"GIT_INDEX_FILE=" + tmpIdx},
	}
	if idxBuf.Len() > 0 {
		if _, err := gIdx.runWithInput(ctx, &idxBuf, "update-index", "-z", "--index-info"); err != nil {
			return "", fmt.Errorf("populate temp git merge index: %w", err)
		}
	}
	treeOut, err := gIdx.run(ctx, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write merged git tree: %w", err)
	}
	treeOID := strings.TrimSpace(treeOut)

	if committerName == "" {
		committerName = "armari"
	}
	if committerEmail == "" {
		committerEmail = "armari@local"
	}
	gCommit := &gitRunner{
		repoDir: gitRepoDir,
		skipLFS: true,
		extraEnv: []string{
			"GIT_AUTHOR_NAME=" + committerName,
			"GIT_AUTHOR_EMAIL=" + committerEmail,
			"GIT_COMMITTER_NAME=" + committerName,
			"GIT_COMMITTER_EMAIL=" + committerEmail,
		},
	}
	mergeRevOut, err := gCommit.runWithInput(
		ctx,
		strings.NewReader("Merge remote library sync\n"),
		"commit-tree", treeOID, "-p", localRev, "-p", remoteRev,
	)
	if err != nil {
		return "", fmt.Errorf("commit merged git tree: %w", err)
	}
	mergeRev := strings.TrimSpace(mergeRevOut)

	if onPhase != nil {
		if err := onPhase("after_merge_tree_before_ref"); err != nil {
			return "", err
		}
	}
	return mergeRev, nil
}

func addStagedFileToGitIndexEntries(ctx context.Context, gObj *gitRunner, gitRepoDir, rel, stagedPath string, indexEntries map[string]gitTreeEntry) error {
	if strings.EqualFold(filepath.Ext(rel), ".pdf") {
		shaHex, sz, err := armsync.FileSHA256AndSize(stagedPath)
		if err != nil {
			return fmt.Errorf("hash staged pdf %s: %w", rel, err)
		}
		if err := ensureLFSObjectCached(gitRepoDir, stagedPath, shaHex); err != nil {
			return err
		}
		ptr := formatLFSPointer(shaHex, sz)
		oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(ptr), "hash-object", "-w", "--stdin")
		if err != nil {
			return fmt.Errorf("hash staged lfs pointer %s: %w", rel, err)
		}
		indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
		return nil
	}
	raw, err := os.ReadFile(stagedPath)
	if err != nil {
		return fmt.Errorf("read staged file %s: %w", rel, err)
	}
	oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(raw), "hash-object", "-w", "--stdin")
	if err != nil {
		return fmt.Errorf("hash staged attachment %s: %w", rel, err)
	}
	indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
	return nil
}

// buildGitPostMergeCommit constructs a single-parent commit on top of parentRev
// applying post-merge tombstone purges and linked-to-managed conversions
// without modifying libraryDir or refs/heads/<branch>.
func buildGitPostMergeCommit(
	ctx context.Context,
	gitRepoDir, parentRev string,
	purgedPaperIDs []string,
	updatedFiles map[string][]byte,
	extraStagedFiles map[string]string,
	preserveEntries map[string]gitTreeEntry,
	skipPDFs bool,
	committerName, committerEmail string,
) (string, error) {
	parentEntries, err := listGitTreeEntries(ctx, gitRepoDir, parentRev)
	if err != nil {
		return "", fmt.Errorf("list parent git tree %s: %w", parentRev, err)
	}
	indexEntries := make(map[string]gitTreeEntry, len(parentEntries)+len(updatedFiles)+len(extraStagedFiles))
	prefixes := make([]string, 0, len(purgedPaperIDs))
	for _, pid := range purgedPaperIDs {
		prefixes = append(prefixes, armsync.PaperRelDir(pid)+"/")
	}
	for rel, entry := range parentEntries {
		drop := false
		for _, pfx := range prefixes {
			if strings.HasPrefix(rel, pfx) {
				drop = true
				break
			}
		}
		if !drop {
			indexEntries[rel] = entry
		}
	}

	opaquePaperIDs := paperIDsFromGitTreeEntries(preserveEntries)
	gObj := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	for _, rel := range armsync.SortedMapKeys(updatedFiles) {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		data := updatedFiles[rel]
		expectedOID := gitBlobOID(data)
		if pe, ok := parentEntries[rel]; ok && pe.oid == expectedOID {
			indexEntries[rel] = gitTreeEntry{mode: "100644", oid: pe.oid}
			continue
		}
		oidOut, err := gObj.runWithInput(ctx, bytes.NewReader(data), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", fmt.Errorf("hash post-merge file %s: %w", rel, err)
		}
		indexEntries[rel] = gitTreeEntry{mode: "100644", oid: strings.TrimSpace(oidOut)}
	}
	for _, rel := range armsync.SortedMapKeys(extraStagedFiles) {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			continue
		}
		if skipPDFs && strings.EqualFold(filepath.Ext(rel), ".pdf") {
			continue
		}
		if err := addStagedFileToGitIndexEntries(ctx, gObj, gitRepoDir, rel, extraStagedFiles[rel], indexEntries); err != nil {
			return "", err
		}
	}

	// J3: Preserve opaque remote-private paper entries verbatim across post-merge commits.
	replaceOpaqueGitIndexEntries(indexEntries, opaquePaperIDs, preserveEntries)

	tmpFile, err := os.CreateTemp("", "armari-git-pm-idx-*")
	if err != nil {
		return "", fmt.Errorf("create temp post-merge git index: %w", err)
	}
	tmpIdx := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Remove(tmpIdx)
	defer func() { _ = os.Remove(tmpIdx) }()

	var idxBuf bytes.Buffer
	sortedPaths := make([]string, 0, len(indexEntries))
	for rel := range indexEntries {
		sortedPaths = append(sortedPaths, rel)
	}
	sort.Strings(sortedPaths)
	for _, rel := range sortedPaths {
		e := indexEntries[rel]
		mode := e.mode
		if mode == "" {
			mode = "100644"
		}
		_, _ = fmt.Fprintf(&idxBuf, "%s blob %s\t%s\x00", mode, e.oid, rel)
	}

	gIdx := &gitRunner{
		repoDir:  gitRepoDir,
		skipLFS:  true,
		extraEnv: []string{"GIT_INDEX_FILE=" + tmpIdx},
	}
	if idxBuf.Len() > 0 {
		if _, err := gIdx.runWithInput(ctx, &idxBuf, "update-index", "-z", "--index-info"); err != nil {
			return "", fmt.Errorf("populate temp post-merge git index: %w", err)
		}
	}
	treeOut, err := gIdx.run(ctx, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write post-merge git tree: %w", err)
	}
	treeOID := strings.TrimSpace(treeOut)

	if committerName == "" {
		committerName = "armari"
	}
	if committerEmail == "" {
		committerEmail = "armari@local"
	}
	gCommit := &gitRunner{
		repoDir: gitRepoDir,
		skipLFS: true,
		extraEnv: []string{
			"GIT_AUTHOR_NAME=" + committerName,
			"GIT_AUTHOR_EMAIL=" + committerEmail,
			"GIT_COMMITTER_NAME=" + committerName,
			"GIT_COMMITTER_EMAIL=" + committerEmail,
		},
	}
	revOut, err := gCommit.runWithInput(
		ctx,
		strings.NewReader("Sync post-merge cleanup\n"),
		"commit-tree", treeOID, "-p", parentRev,
	)
	if err != nil {
		return "", fmt.Errorf("commit post-merge git tree: %w", err)
	}
	return strings.TrimSpace(revOut), nil
}

func paperIDsFromGitTreeEntries(entries map[string]gitTreeEntry) map[string]bool {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]bool)
	for rel := range entries {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" {
			out[pid] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func replaceOpaqueGitIndexEntries(indexEntries map[string]gitTreeEntry, opaquePaperIDs map[string]bool, preserveEntries map[string]gitTreeEntry) {
	if len(opaquePaperIDs) > 0 {
		for rel := range indexEntries {
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
				delete(indexEntries, rel)
			}
		}
	}
	for rel, entry := range preserveEntries {
		indexEntries[rel] = entry
	}
}

// writeLFSExcludeConfig writes a temporary git config file setting
// lfs.fetchexclude so large exclusion sets never exceed OS command-line limits.
func writeLFSExcludeConfig(dir string, excludePaperIDs map[string]bool) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sorted := armsync.SortedMapKeys(excludePaperIDs)
	var b strings.Builder
	b.WriteString("[lfs]\n\tfetchexclude = ")
	for i, pid := range sorted {
		if i > 0 {
			b.WriteString(",\\\n\t\t")
		}
		b.WriteString(armsync.PaperRelDir(pid))
		b.WriteString("/**")
	}
	b.WriteByte('\n')
	p := filepath.Join(dir, "lfs-exclude.gitconfig")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		return "", err
	}
	return p, nil
}
