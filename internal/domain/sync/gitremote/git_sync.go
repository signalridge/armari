package gitremote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	armsync "github.com/signalridge/armari/internal/domain/sync"
)

func (e *runner) syncGit(ctx context.Context, remote armsync.Remote, creds armsync.Credentials) (*armsync.SyncResult, error) {
	tools := ProbeTools(ctx)
	if !tools.GitAvailable || !tools.LFSAvailable {
		return nil, armsync.ErrToolUnavailable
	}

	// Visibility check before syncing PDFs to hosted services.
	skipPDFs := false
	if e.VisibilityChecker() != nil {
		visCtx := e.PrepareHTTP(ctx)
		vis, err := e.VisibilityChecker().Check(visCtx, remote.URL, creds.Token)
		if err != nil {
			return nil, fmt.Errorf("check repository visibility: %w", err)
		}
		switch vis {
		case armsync.VisibilityPublic:
			if !remote.Options.AllowPublicMetadataOnly {
				return nil, armsync.ErrPublicRepoPDFRefused
			}
			skipPDFs = true
		case armsync.VisibilityUnknown:
			if !armsync.IsLocalFileURL(remote.URL) && (armsync.IsKnownVisibilityHost(remote.URL) || !remote.Options.ConfirmedNotPublic) {
				return nil, armsync.ErrUnconfirmedVisibility
			}
		case armsync.VisibilityPrivate:
			// Safe to sync PDFs.
		}
	}

	stateDir := e.StateDir(remote.ID)
	gitRepoDir := e.gitRepoDir(remote.ID)

	// Step 0: Replay this remote's committed materialization journal from any
	// prior crash (then other remotes' journals under their own locks) before
	// inspecting SQLite or libraryDir, and discard uncommitted staging dirs.
	if err := e.ReplayJournals(ctx, remote.ID); err != nil {
		return nil, fmt.Errorf("replay pending materialization journals: %w", err)
	}
	armsync.CleanupOrphanStagingDirs(ctx, e.DB().Reader(), stateDir)

	if err := ensureGitRepo(ctx, gitRepoDir, remote.URL, remote.Branch); err != nil {
		return nil, fmt.Errorf("ensure git repo: %w", err)
	}

	syncStartAt := e.NowMS()
	tmpRoot := filepath.Join(stateDir, "tmp")
	_ = os.MkdirAll(tmpRoot, 0o755)

	committerName := remote.Options.CommitterName
	if committerName == "" {
		committerName = "armari (" + e.DeviceName() + ")"
	}
	committerEmail := remote.Options.CommitterEmail
	if committerEmail == "" {
		committerEmail = "armari@local"
	}

	result := &armsync.SyncResult{
		RemoteID: remote.ID,
	}

	baseRev := remote.LastSyncRev
	tombstoneCutoff := e.TombstoneCutoffMS(syncStartAt)
	skippedAnyPaper := false

	// Steps 1..5: fresh Export, local snapshot commit, fetch, 3-way merge,
	// post-merge tombstone purge & linked->managed conversion, import+journal,
	// materialize, pre-push version re-validation, push (retrying up to
	// MaxPushRetries on push rejection or concurrent SQLite mutation, J1/J2).
	for attempt := 0; attempt <= armsync.MaxPushRetries; attempt++ {
		if attempt > 0 {
			result.Retries = attempt
		}
		skippedAnyPaper = false

		parentRev, err := recoverGitRepo(ctx, e.DB().Reader(), remote.ID, gitRepoDir, remote.Branch)
		if err != nil {
			return nil, fmt.Errorf("recover git state repo: %w", err)
		}
		// L3/N1: Never parent a new local commit on an unpushed GitImportedRev;
		// always re-parent onto a remote-known ancestor so unpushed commits
		// (e.g. containing a paper later marked private) never reach remote
		// history or remote LFS. Fail closed on ref-reset errors.
		parentRev, err = resolveRemoteKnownGitParent(ctx, gitRepoDir, remote.Branch, parentRev, remote.LastSyncRev)
		if err != nil {
			return nil, fmt.Errorf("resolve remote-known git parent: %w", err)
		}

		// Step 1: Export SQLite metadata into a temporary dir and commit to the
		// internal state-dir git repository. Tombstone purge and linked->managed
		// conversion happen ONLY after fetching and merging the remote (G2).
		exportMetaDir, err := os.MkdirTemp(tmpRoot, "git-export-*")
		if err != nil {
			return nil, fmt.Errorf("create temp git export dir: %w", err)
		}
		expRep, err := armsync.Export(ctx, e.DB().Writer(), armsync.ExportOptions{
			LibraryDir:     e.LibraryDir(),
			MetaOutputDir:  exportMetaDir,
			StateDir:       stateDir,
			IncludePrivate: remote.Options.IncludePrivate,
			SkipPDFs:       skipPDFs,
			Full:           true,
		})
		if err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("export: %w", err)
		}
		if attempt == 0 {
			result.ExportedPapers = expRep.ExportedPapers
		}
		localManagedAtts, err := armsync.QuerySyncableManagedAttachments(ctx, e.DB().Reader(), remote.Options.IncludePrivate)
		if err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("query local managed attachments: %w", err)
		}
		localManagedSHAs := make(map[string]string, len(localManagedAtts))
		for _, a := range localManagedAtts {
			rel := filepath.ToSlash(strings.TrimSpace(a.Path))
			if rel != "" && strings.TrimSpace(a.SHA256) != "" {
				localManagedSHAs[rel] = strings.ToLower(strings.TrimSpace(a.SHA256))
			}
		}
		localVerifiedBySHA := armsync.IndexLocalVerifiedFilesBySHA(e.LibraryDir(), localManagedAtts)
		var localPrivatePapers map[string]bool
		if !remote.Options.IncludePrivate {
			localPrivatePapers, err = armsync.QueryLocalPrivatePaperIDs(ctx, e.DB().Reader())
			if err != nil {
				_ = os.RemoveAll(exportMetaDir)
				return nil, fmt.Errorf("query local private paper ids: %w", err)
			}
		}
		localPaths, err := armsync.BuildLocalSyncedFileSet(expRep.SyncedFiles, expRep.PrivatePaperDirs, exportMetaDir, localManagedAtts)
		if err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("build local git file set: %w", err)
		}
		if err := e.HitGitSyncPhase("after_export"); err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, err
		}

		// J1/L1: Re-validate exported PaperVersions + private flags + GlobalsSig
		// before building a Git commit so papers or globals modified mid-sync are
		// never committed or overwritten.
		if ok, vErr := armsync.VerifySyncSnapshotUnchanged(ctx, e.DB().Reader(), expRep.PaperVersions, expRep.GlobalsSig); vErr != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("re-validate snapshot before git commit: %w", vErr)
		} else if !ok {
			_ = os.RemoveAll(exportMetaDir)
			if attempt < armsync.MaxPushRetries {
				continue
			}
			return nil, armsync.ErrRevisionConflict
		}

		var parentOpaquePrivate map[string]bool
		var parentPreserveEntries map[string]gitTreeEntry
		if !remote.Options.IncludePrivate && parentRev != "" {
			parentTree, ptErr := newGitTreeReader(ctx, gitRepoDir, parentRev)
			if ptErr != nil {
				_ = os.RemoveAll(exportMetaDir)
				return nil, fmt.Errorf("read parent git tree %s: %w", parentRev, ptErr)
			}
			parentOpaquePrivate, err = armsync.FindOpaqueRemotePrivatePaperIDs(parentTree, localPrivatePapers)
			if err != nil {
				_ = os.RemoveAll(exportMetaDir)
				return nil, fmt.Errorf("inspect parent commit %s for opaque private papers: %w", parentRev, err)
			}
			if len(parentOpaquePrivate) > 0 {
				parentPreserveEntries, err = extractOpaqueGitTreeEntries(ctx, gitRepoDir, parentRev, parentOpaquePrivate)
				if err != nil {
					_ = os.RemoveAll(exportMetaDir)
					return nil, fmt.Errorf("extract opaque private entries from parent commit: %w", err)
				}
			}
		}

		localRev, _, err := commitLocalGitSnapshot(
			ctx, gitRepoDir, e.LibraryDir(), exportMetaDir, remote.Branch, parentRev,
			localPaths, localManagedAtts, parentPreserveEntries, committerName, committerEmail, "Sync library state", skipPDFs,
		)
		if err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("commit local export: %w", err)
		}
		if err := e.HitGitSyncPhase("after_commit_before_meta"); err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, err
		}
		if err := e.HitGitSyncPhase("after_commit"); err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, err
		}

		// Step 2: Fetch remote branch into gitRepoDir.
		remoteRev, remoteExists, err := fetchRemoteBranch(ctx, gitRepoDir, remote.Branch, creds, remote.Options.OnDemandPDF)
		if err != nil {
			_ = os.RemoveAll(exportMetaDir)
			return nil, fmt.Errorf("fetch remote: %w", err)
		}

		// If the fetched remote commit un-privatized any paper that was
		// suppressed via parentPreserveEntries in Step 1 and that paper exists
		// locally as private=0, rebuild localRev without suppressing it so
		// ThreeWayMerge merges local edits/notes with the newly public remote paper.
		if !remote.Options.IncludePrivate && remoteExists && remoteRev != localRev && len(parentOpaquePrivate) > 0 {
			rt, rtErr := newGitTreeReader(ctx, gitRepoDir, remoteRev)
			if rtErr != nil {
				_ = os.RemoveAll(exportMetaDir)
				return nil, fmt.Errorf("read remote git tree %s: %w", remoteRev, rtErr)
			}
			remoteStillPrivate, rspErr := armsync.FindOpaqueRemotePrivatePaperIDs(rt, localPrivatePapers)
			if rspErr != nil {
				_ = os.RemoveAll(exportMetaDir)
				return nil, fmt.Errorf("inspect remote commit %s for opaque private papers: %w", remoteRev, rspErr)
			}
			rebuildLocal := false
			for pid := range parentOpaquePrivate {
				if !remoteStillPrivate[pid] {
					if _, inLocal := expRep.PaperVersions[pid]; inLocal && !localPrivatePapers[pid] {
						rebuildLocal = true
						break
					}
				}
			}
			if rebuildLocal {
				filteredPreserve := make(map[string]gitTreeEntry, len(parentPreserveEntries))
				for rel, entry := range parentPreserveEntries {
					if pid := armsync.PaperIDFromRelPath(rel); pid != "" && !remoteStillPrivate[pid] {
						continue
					}
					filteredPreserve[rel] = entry
				}
				localRev, _, err = commitLocalGitSnapshot(
					ctx, gitRepoDir, e.LibraryDir(), exportMetaDir, remote.Branch, parentRev,
					localPaths, localManagedAtts, filteredPreserve, committerName, committerEmail, "Sync library state", skipPDFs,
				)
				if err != nil {
					_ = os.RemoveAll(exportMetaDir)
					return nil, fmt.Errorf("rebuild local export for un-privatized papers: %w", err)
				}
			}
		}
		_ = os.RemoveAll(exportMetaDir)

		var headRev = localRev
		remoteChanged := remoteExists && remoteRev != localRev && !isAncestorCommit(ctx, gitRepoDir, remoteRev, localRev)
		isFastForward := remoteChanged && (localRev == "" || isAncestorCommit(ctx, gitRepoDir, localRev, remoteRev))

		var snap *armsync.SyncDirSnapshot
		var mergeRes *armsync.MergeResult
		var baseCommitForPostMerge string
		var fetchRevForStaging string
		var remoteTreeForOpaque armsync.TreeReader
		var baseTreeForOpaque armsync.TreeReader
		var localTreeForOpaque armsync.TreeReader

		if remoteChanged {
			if isFastForward {
				remoteTree, err := newGitTreeReader(ctx, gitRepoDir, remoteRev)
				if err != nil {
					return nil, err
				}
				remoteTreeForOpaque = remoteTree
				snap, err = armsync.ParseSnapshot(remoteTree)
				if err != nil {
					return nil, fmt.Errorf("parse remote snapshot: %w", err)
				}
				baseCommitForPostMerge = remoteRev
				fetchRevForStaging = remoteRev
			} else {
				var baseTree armsync.TreeReader
				// The recorded last-sync revision is a trustworthy merge base only
				// while it is an ancestor of the remote commit (not after the
				// remote branch was switched). It need not be an ancestor of
				// localRev: the state repo may have been re-rooted, and the local
				// commit is still derived from the library state it describes.
				// Otherwise treat it as no base so the merge never deletes on a
				// stale base.
				effectiveBase := baseRev
				if effectiveBase != "" && !isAncestorCommit(ctx, gitRepoDir, effectiveBase, remoteRev) {
					effectiveBase = ""
				}
				mb := mergeBaseCommit(ctx, gitRepoDir, localRev, remoteRev)
				if mb != "" && (effectiveBase == "" || isAncestorCommit(ctx, gitRepoDir, effectiveBase, mb)) {
					effectiveBase = mb
				}
				if effectiveBase != "" {
					if bt, err := newGitTreeReader(ctx, gitRepoDir, effectiveBase); err == nil {
						baseTree = bt
					} else if mb != "" && mb != effectiveBase {
						if bt2, err2 := newGitTreeReader(ctx, gitRepoDir, mb); err2 == nil {
							baseTree = bt2
						}
					}
				}
				localTree, err := newGitTreeReader(ctx, gitRepoDir, localRev)
				if err != nil {
					return nil, err
				}
				remoteTree, err := newGitTreeReader(ctx, gitRepoDir, remoteRev)
				if err != nil {
					return nil, err
				}
				baseTreeForOpaque = baseTree
				localTreeForOpaque = localTree
				remoteTreeForOpaque = remoteTree

				remoteDev := remoteDeviceNameFromCommit(ctx, gitRepoDir, remoteRev)
				mergeRes, err = armsync.ThreeWayMerge(baseTree, localTree, remoteTree, e.DeviceName(), remoteDev)
				if err != nil {
					return nil, fmt.Errorf("three-way merge: %w", err)
				}
				snap = mergeRes.Snapshot
				fetchRevForStaging = remoteRev
			}
		} else if localRev != "" {
			localTree, err := newGitTreeReader(ctx, gitRepoDir, localRev)
			if err != nil {
				return nil, err
			}
			snap, err = armsync.ParseSnapshot(localTree)
			if err != nil {
				return nil, fmt.Errorf("parse local git snapshot: %w", err)
			}
			baseCommitForPostMerge = localRev
		}

		// J3: Identify remote private papers when IncludePrivate=false, separating
		// truly opaque papers (absent/unchanged locally) from locally modified
		// papers undergoing a remote private: false->true transition.
		opaqueRemotePrivate := parentOpaquePrivate
		var transitionedRemotePrivate map[string]bool
		preserveEntries := parentPreserveEntries
		if !remote.Options.IncludePrivate && remoteChanged && remoteTreeForOpaque != nil {
			opaqueRemotePrivate, transitionedRemotePrivate, err = armsync.ClassifyRemotePrivatePapers(baseTreeForOpaque, localTreeForOpaque, remoteTreeForOpaque, localPrivatePapers)
			if err != nil {
				return nil, fmt.Errorf("classify remote private papers: %w", err)
			}
			if len(opaqueRemotePrivate) > 0 {
				preserveEntries, err = extractOpaqueGitTreeEntries(ctx, gitRepoDir, remoteRev, opaqueRemotePrivate)
				if err != nil {
					return nil, fmt.Errorf("extract opaque private entries from remote commit: %w", err)
				}
			} else {
				preserveEntries = nil
			}
		}

		// Post-merge tombstone purge and linked->managed conversion (G2):
		// runs ONLY after remote fetch & merge so restored tombstones are never
		// purged and linked PDFs are staged in stageDir (never libraryDir before Import).
		stageUUID, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		stageDir := filepath.Join(stateDir, "staging", "git-"+stageUUID.String())
		// H5: Exclude locally private papers from merged/remote snapshot when
		// IncludePrivate=false (local-wins while private: ignore remote edits
		// and never re-add to remote tree or materialization plan).
		strippedPrivateIDs := armsync.StripExcludedPrivatePapersFromSnapshot(snap, localPrivatePapers)
		if mergeRes != nil && len(strippedPrivateIDs) > 0 {
			armsync.PruneMergedResultPapers(mergeRes, strippedPrivateIDs)
		}
		// J3: Strip opaque remote private papers from snap and mergeRes so they
		// are never imported, never purged as tombstones, and never materialized
		// locally (preserveEntries restores their exact blobs into the Git tree).
		if len(opaqueRemotePrivate) > 0 {
			strippedOpaqueIDs := armsync.StripExcludedPrivatePapersFromSnapshot(snap, opaqueRemotePrivate)
			if mergeRes != nil && len(strippedOpaqueIDs) > 0 {
				armsync.PruneMergedResultPapers(mergeRes, strippedOpaqueIDs)
			}
		}
		if len(transitionedRemotePrivate) > 0 {
			if _, err := armsync.PrepareTransitionedRemotePrivatePapers(mergeRes, snap, transitionedRemotePrivate, e.DeviceName(), syncStartAt); err != nil {
				_ = os.RemoveAll(stageDir)
				return nil, fmt.Errorf("prepare transitioned remote private papers: %w", err)
			}
		}
		purgedIDs := armsync.PruneExpiredTombstonesFromSnapshot(snap, tombstoneCutoff)
		if mergeRes != nil && len(purgedIDs) > 0 {
			armsync.PruneMergedResultPapers(mergeRes, purgedIDs)
		}

		var convUpdatedFiles map[string][]byte
		var convCopies []armsync.MaterializationCopy
		var convStagedFiles map[string]string
		if remote.Options.ConvertLinkedToManaged && snap != nil {
			convUpdatedFiles, convCopies, convStagedFiles, _, err = armsync.StageLinkedToManagedInSnapshot(
				ctx, e.DB().Reader(), e.LibraryDir(), stageDir, snap, syncStartAt, remote.Options.IncludePrivate,
			)
			if err != nil {
				_ = os.RemoveAll(stageDir)
				return nil, fmt.Errorf("stage post-merge linked conversions: %w", err)
			}
			if mergeRes != nil {
				for rel, data := range convUpdatedFiles {
					mergeRes.MergedFiles[rel] = data
				}
			}
		}
		removedFromGitIDs := armsync.DedupeSortedStrings(append(append([]string(nil), purgedIDs...), strippedPrivateIDs...))
		hasPostMergeMutations := len(removedFromGitIDs) > 0 || len(convCopies) > 0

		expectedBeforePush := expRep.PaperVersions
		expectedGlobalsBeforePush := expRep.GlobalsSig
		var deferredPrivateConflicts []armsync.SyncConflict
		if remoteChanged || hasPostMergeMutations {
			var targetRev string
			switch {
			case mergeRes != nil:
				targetRev, err = buildGitMergeCommit(
					ctx, gitRepoDir, e.LibraryDir(), localRev, remoteRev, mergeRes, convStagedFiles, preserveEntries, skipPDFs, committerName, committerEmail, e.HitGitSyncPhase,
				)
				if err != nil {
					_ = os.RemoveAll(stageDir)
					return nil, fmt.Errorf("build merge commit: %w", err)
				}
			case hasPostMergeMutations:
				targetRev, err = buildGitPostMergeCommit(
					ctx, gitRepoDir, baseCommitForPostMerge, removedFromGitIDs, convUpdatedFiles, convStagedFiles, preserveEntries, skipPDFs, committerName, committerEmail,
				)
				if err != nil {
					_ = os.RemoveAll(stageDir)
					return nil, fmt.Errorf("build post-merge commit: %w", err)
				}
			default:
				targetRev = remoteRev
			}

			var excludeLFSPaperIDs map[string]bool
			if !remote.Options.IncludePrivate && (len(localPrivatePapers) > 0 || len(opaqueRemotePrivate) > 0 || len(transitionedRemotePrivate) > 0) {
				excludeLFSPaperIDs = make(map[string]bool, len(localPrivatePapers)+len(opaqueRemotePrivate)+len(transitionedRemotePrivate))
				for pid := range localPrivatePapers {
					excludeLFSPaperIDs[pid] = true
				}
				for pid := range opaqueRemotePrivate {
					excludeLFSPaperIDs[pid] = true
				}
				for pid := range transitionedRemotePrivate {
					excludeLFSPaperIDs[pid] = true
				}
			}
			if mergeRes != nil && len(transitionedRemotePrivate) > 0 {
				mergeRes.AttachmentCopies = armsync.FilterAttachmentCopiesExcluding(mergeRes.AttachmentCopies, transitionedRemotePrivate)
			}

			plan, stagedFiles, remoteOnly, err := stageGitMaterializationPlan(
				ctx, gitRepoDir, e.LibraryDir(), stageDir, targetRev, fetchRevForStaging, snap, mergeRes,
				localManagedSHAs, localVerifiedBySHA, convCopies, convStagedFiles, excludeLFSPaperIDs, creds, remote.Options.OnDemandPDF, skipPDFs,
			)
			if err != nil {
				return nil, fmt.Errorf("stage git attachments: %w", err)
			}
			if isFastForward {
				if err := e.HitGitSyncPhase("after_ff_before_import"); err != nil {
					_ = os.RemoveAll(stageDir)
					return nil, err
				}
			} else if mergeRes != nil {
				if err := e.HitGitSyncPhase("after_merge_before_import"); err != nil {
					_ = os.RemoveAll(stageDir)
					return nil, err
				}
			}

			var step4Conflicts []armsync.SyncConflict
			if mergeRes != nil {
				for _, c := range mergeRes.Conflicts {
					if c.Entity == "paper" && transitionedRemotePrivate[c.EntityID] {
						deferredPrivateConflicts = append(deferredPrivateConflicts, c)
						continue
					}
					step4Conflicts = append(step4Conflicts, c)
				}
			}
			gitImportedRevForImport := targetRev
			if len(transitionedRemotePrivate) > 0 {
				gitImportedRevForImport = ""
			}

			// Step 4: Single SQLite commit point (Import + conflicts + sync:git_imported_rev + materialization journal).
			// When transitionedRemotePrivate is non-empty, defer deleting those papers
			// and recording their private-transition conflict notices until AFTER
			// pushRemoteBranch durably publishes the merged private=true commit to origin.
			// Also preserve parentOpaquePrivate locally ONLY while the paper is still
			// opaqueRemotePrivate on the fetched remote (so !remoteChanged post-merge
			// mutations or unrelated remote commits never silently delete a local
			// private=0 paper, while a remotely un-privatized paper IS imported/merged).
			var deferStripIDs map[string]bool
			if len(transitionedRemotePrivate) > 0 || len(parentOpaquePrivate) > 0 {
				deferStripIDs = make(map[string]bool, len(transitionedRemotePrivate)+len(parentOpaquePrivate))
				for pid := range transitionedRemotePrivate {
					deferStripIDs[pid] = true
				}
				for pid := range parentOpaquePrivate {
					if opaqueRemotePrivate[pid] {
						deferStripIDs[pid] = true
					}
				}
				if len(deferStripIDs) == 0 {
					deferStripIDs = nil
				}
			}
			impRep, err := armsync.Import(ctx, e.DB().Writer(), snap, armsync.ImportOptions{
				LibraryDir:            e.LibraryDir(),
				RemoteID:              remote.ID,
				IncludePrivate:        remote.Options.IncludePrivate,
				PruneMissing:          true,
				Conflicts:             step4Conflicts,
				Enqueuer:              e.Enqueuer(),
				OnChunksEvicted:       e.OnChunksEvicted(),
				GitImportedRev:        gitImportedRevForImport,
				ExpectedPaperVersions: expRep.PaperVersions,
				ExpectedGlobalsSig:    expRep.GlobalsSig,
				DeferDiskCleanup:      true,
				DeferPrivateStripIDs:  deferStripIDs,
				StagedManagedFiles:    stagedFiles,
				RemoteOnlyManaged:     remoteOnly,
				PostImportPlanTx: func(tx *sql.Tx, removedManaged []armsync.MaterializationRemoveFile, prunedPaperIDs []string, skippedPlanPapers, _ map[string]bool) error {
					plan.RemoveFiles = armsync.DedupeRemoveFiles(append(plan.RemoveFiles, removedManaged...))
					plan.RemovePaperDirs = armsync.DedupeSortedStrings(append(plan.RemovePaperDirs, prunedPaperIDs...))
					filteredPlan := plan.FilterForSkippedPapers(skippedPlanPapers)
					return armsync.WriteMaterializationJournalTx(ctx, tx, remote.ID, stageDir, filteredPlan, syncStartAt)
				},
			})
			if err != nil {
				_ = os.RemoveAll(stageDir)
				if errors.Is(err, armsync.ErrRevisionConflict) && attempt < armsync.MaxPushRetries {
					continue
				}
				return nil, fmt.Errorf("import git snapshot: %w", err)
			}
			if impRep.SkippedPapers > 0 {
				skippedAnyPaper = true
			} else {
				if err := updateGitRepoHead(ctx, gitRepoDir, remote.Branch, targetRev); err != nil {
					return nil, fmt.Errorf("update git state head: %w", err)
				}
			}
			if err := e.HitGitSyncPhase("after_import_before_checkout"); err != nil {
				return nil, err
			}
			if err := e.HitGitSyncPhase("after_import_before_materialize"); err != nil {
				return nil, err
			}
			if err := e.ReplayJournal(ctx, remote.ID); err != nil {
				return nil, fmt.Errorf("materialize git files: %w", err)
			}
			if impRep.SkippedPapers == 0 {
				headRev = targetRev
				localRev = targetRev
				if impRep.PostImportVersions != nil {
					expectedBeforePush = impRep.PostImportVersions
				}
				if impRep.PostImportGlobalsSig != "" {
					expectedGlobalsBeforePush = impRep.PostImportGlobalsSig
				}
			}
			if remoteChanged {
				result.Merged = true
			}
			result.ImportedPapers += impRep.ImportedPapers
			result.ChangedPaperIDs = append(result.ChangedPaperIDs, impRep.ChangedPaperIDs...)
			result.ConflictsRecorded += impRep.ConflictsRecorded
			result.PurgedTombstones += len(purgedIDs)
		} else {
			_ = os.RemoveAll(stageDir)
		}

		// Step 5: Push from gitRepoDir if local head differs from remote (or remote didn't exist yet),
		// unless Import skipped concurrently-edited local papers (left for the next Sync, G3).
		if !skippedAnyPaper && headRev != "" && (!remoteExists || headRev != remoteRev) {
			if err := e.HitGitSyncPhase("after_import_before_push"); err != nil {
				return nil, err
			}
			// J1/L1: Re-validate PaperVersions + private flags + GlobalsSig against
			// SQLite right before remote publication; on mismatch abort and retry from Export.
			if ok, vErr := armsync.VerifySyncSnapshotUnchanged(ctx, e.DB().Reader(), expectedBeforePush, expectedGlobalsBeforePush); vErr != nil {
				return nil, fmt.Errorf("re-validate snapshot before git push: %w", vErr)
			} else if !ok {
				if attempt < armsync.MaxPushRetries {
					continue
				}
				return nil, armsync.ErrRevisionConflict
			}
			rejected, pushErr := pushRemoteBranch(ctx, gitRepoDir, remote.Branch, creds)
			if pushErr != nil {
				if rejected && attempt < armsync.MaxPushRetries {
					if len(transitionedRemotePrivate) == 0 {
						baseRev = remoteRev
					}
					continue
				}
				return nil, fmt.Errorf("push remote: %w", pushErr)
			}
			result.Pushed = true

			// Clean up pushed LFS object cache inside gitRepoDir strictly under Engine.syncMu (R4).
			_ = pruneLFSCache(ctx, gitRepoDir)
			if err := e.HitGitSyncPhase("after_push_before_cursor"); err != nil {
				return nil, err
			}
		}

		// After pushRemoteBranch succeeds (or headRev already matches remoteRev),
		// run the journaled, CAS-guarded strip transaction for remote-private
		// transitioned papers so local edits/files are never deleted before push.
		if !skippedAnyPaper && len(transitionedRemotePrivate) > 0 {
			stripConflicts, stripSkipped, stripErr := e.finalizeDeferredPrivateStrip(
				ctx, remote.ID, stateDir, headRev, transitionedRemotePrivate, deferredPrivateConflicts, expectedBeforePush, syncStartAt,
			)
			if stripErr != nil {
				return nil, fmt.Errorf("finalize deferred private paper strip: %w", stripErr)
			}
			result.ConflictsRecorded += stripConflicts
			if stripSkipped {
				skippedAnyPaper = true
			}
		}

		result.Revision = headRev
		break
	}

	// If OnDemandPDF was disabled, materialize any existing managed attachments
	// still marked state='remote' even when remoteRev == localRev (#10), using
	// the journaled materialization protocol.
	if !remote.Options.OnDemandPDF && !skipPDFs {
		if err := e.materializePendingGitRemoteAttachments(ctx, remote.ID, gitRepoDir, stateDir, result.Revision, creds, remote.Options.IncludePrivate); err != nil {
			return nil, fmt.Errorf("materialize pending git remote attachments: %w", err)
		}
	}

	if stats, sErr := e.StorageStats(ctx); sErr == nil {
		result.FileCount = stats.FileCount
		result.NearFileLimit = stats.NearFileLimit
	}

	// Record last_sync_at, last_sync_rev, and sync:git_imported_rev only after
	// push succeeded (and not when papers were skipped due to concurrent in-app edits, G3).
	if !skippedAnyPaper {
		if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE remotes SET last_sync_at = ?, last_sync_rev = ? WHERE id = ?
			`, syncStartAt, armsync.NullIfEmpty(result.Revision), remote.ID); err != nil {
				return err
			}
			if result.Revision != "" {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
					armsync.MetaKeyGitImportedRev(remote.ID), strings.TrimSpace(result.Revision),
				); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("update remote sync cursor: %w", err)
		}
	}

	return result, nil
}

// finalizeDeferredPrivateStrip runs only after pushRemoteBranch has durably
// published the merged private=true commit to origin. For each paper in
// transitionedIDs whose SQLite PaperVersionSig still matches expectedVersions
// (CAS), it deletes the paper (WHERE id = ? AND private = 0 + FTS delete),
// inserts the deferred sync_conflicts notices, writes a durable
// MaterializationPlan removing its local managed files and empty paper dir,
// and replays the journal.
func (e *runner) finalizeDeferredPrivateStrip(
	ctx context.Context,
	remoteID, stateDir, pushedRev string,
	transitionedIDs map[string]bool,
	deferredConflicts []armsync.SyncConflict,
	expectedVersions map[string]armsync.PaperVersionSig,
	syncStartAt int64,
) (conflictsRecorded int, skippedAny bool, err error) {
	stripUUID, err := uuid.NewV7()
	if err != nil {
		return 0, false, err
	}
	stripStageDir := filepath.Join(stateDir, "staging", "git-strip-"+stripUUID.String())

	if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
		curVersions, vErr := armsync.CapturePaperVersionSnapshot(ctx, tx)
		if vErr != nil {
			return fmt.Errorf("capture paper versions for deferred private strip: %w", vErr)
		}
		plan := armsync.MaterializationPlan{Revision: pushedRev}
		strippedIDs := make(map[string]bool, len(transitionedIDs))

		for _, pid := range armsync.SortedMapKeys(transitionedIDs) {
			curSig, existsNow := curVersions[pid]
			if !existsNow {
				continue
			}
			expSig, hadExp := expectedVersions[pid]
			if !hadExp || curSig != expSig || curSig.Private {
				skippedAny = true
				continue
			}
			var seq int64
			if qErr := tx.QueryRowContext(ctx, `SELECT seq FROM papers WHERE id = ? AND private = 0`, pid).Scan(&seq); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					skippedAny = true
					continue
				}
				return qErr
			}
			aRows, aErr := tx.QueryContext(ctx, `SELECT path, COALESCE(sha256, '') FROM attachments WHERE paper_id = ? AND link_mode = 'managed'`, pid)
			if aErr != nil {
				return aErr
			}
			var paperManaged []armsync.MaterializationRemoveFile
			for aRows.Next() {
				var p, sha string
				if sErr := aRows.Scan(&p, &sha); sErr != nil {
					aRows.Close()
					return sErr
				}
				if p != "" {
					paperManaged = append(paperManaged, armsync.MaterializationRemoveFile{
						Rel:            filepath.ToSlash(strings.TrimSpace(p)),
						ExpectedSHA256: strings.ToLower(strings.TrimSpace(sha)),
					})
				}
			}
			aRows.Close()
			if aErr := aRows.Err(); aErr != nil {
				return aErr
			}

			delRes, dErr := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ? AND private = 0`, pid)
			if dErr != nil {
				return dErr
			}
			if n, rErr := delRes.RowsAffected(); rErr != nil {
				return rErr
			} else if n == 0 {
				skippedAny = true
				continue
			}
			if fErr := ftsindex.DeletePaper(ctx, tx, seq); fErr != nil {
				return fErr
			}
			plan.RemoveFiles = append(plan.RemoveFiles, paperManaged...)
			plan.RemovePaperDirs = append(plan.RemovePaperDirs, pid)
			strippedIDs[pid] = true
		}

		for _, c := range deferredConflicts {
			if c.Entity == "paper" && !strippedIDs[c.EntityID] {
				continue
			}
			if _, iErr := tx.ExecContext(ctx, `
				INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, remoteID, c.Entity, c.EntityID, c.Field, armsync.NullIfEmpty(c.Kept), armsync.NullIfEmpty(c.Discarded), c.DiscardedFrom, c.CreatedAt); iErr != nil {
				return fmt.Errorf("insert deferred private sync_conflict: %w", iErr)
			}
			conflictsRecorded++
		}

		plan.RemoveFiles = armsync.DedupeRemoveFiles(plan.RemoveFiles)
		plan.RemovePaperDirs = armsync.DedupeSortedStrings(plan.RemovePaperDirs)
		return armsync.WriteMaterializationJournalTx(ctx, tx, remoteID, stripStageDir, plan, syncStartAt)
	}); err != nil {
		return 0, false, err
	}

	if err := e.ReplayJournal(ctx, remoteID); err != nil {
		return conflictsRecorded, skippedAny, fmt.Errorf("replay deferred private strip journal: %w", err)
	}
	return conflictsRecorded, skippedAny, nil
}

// materializePendingGitRemoteAttachments materializes any existing managed
// attachments still marked state='remote' when OnDemandPDF is disabled (#10).
func (e *runner) materializePendingGitRemoteAttachments(
	ctx context.Context,
	remoteID, gitRepoDir, stateDir, rev string,
	creds armsync.Credentials,
	includePrivate bool,
) error {
	if rev == "" {
		rev, _ = readGitImportedRev(ctx, e.DB().Reader(), remoteID)
	}
	if rev == "" {
		return nil
	}
	q := `
		SELECT a.id, a.paper_id, a.path, COALESCE(a.sha256, ''), a.size
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.link_mode = 'managed' AND a.state = 'remote'
		  AND p.deleted_at IS NULL`
	if !includePrivate {
		q += ` AND p.private = 0`
	}
	q += ` ORDER BY a.id`

	rows, err := e.DB().Reader().QueryContext(ctx, q)
	if err != nil {
		return err
	}
	type pendingAtt struct {
		id      string
		paperID string
		path    string
		sha256  string
		size    int64
	}
	var items []pendingAtt
	for rows.Next() {
		var it pendingAtt
		if err := rows.Scan(&it.id, &it.paperID, &it.path, &it.sha256, &it.size); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	revUUID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	stageDir := filepath.Join(stateDir, "staging", "mat-"+revUUID.String())
	plan := armsync.MaterializationPlan{Revision: "mat-" + revUUID.String()}

	type readyUpdate struct {
		id      string
		paperID string
		path    string
		sha256  string
		mtime   int64
		rel     string
	}
	var updates []readyUpdate
	for _, it := range items {
		rel := filepath.ToSlash(strings.TrimSpace(it.path))
		if rel == "" {
			continue
		}
		wantSHA := strings.ToLower(strings.TrimSpace(it.sha256))
		diskPath := filepath.Join(e.LibraryDir(), filepath.FromSlash(rel))
		if isPtr, pErr := armsync.FileIsLFSPointer(diskPath); pErr == nil && !isPtr {
			if gotSHA, gotSize, hErr := armsync.FileSHA256AndSize(diskPath); hErr == nil &&
				(wantSHA == "" || strings.EqualFold(gotSHA, wantSHA)) &&
				(it.size <= 0 || gotSize == it.size) {
				if info, sErr := os.Stat(diskPath); sErr == nil {
					updates = append(updates, readyUpdate{
						id:      it.id,
						paperID: it.paperID,
						path:    it.path,
						sha256:  wantSHA,
						mtime:   info.ModTime().UTC().UnixMilli(),
						rel:     rel,
					})
					continue
				}
			}
		}

		stagedDst := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := smudgeGitBlobToFile(ctx, gitRepoDir, rev, rel, stagedDst, creds); err != nil {
			_ = os.RemoveAll(stageDir)
			return fmt.Errorf("smudge pending git attachment %s: %w", rel, err)
		}
		if isPtr, pErr := armsync.FileIsLFSPointer(stagedDst); pErr != nil || isPtr {
			_ = os.RemoveAll(stageDir)
			return fmt.Errorf("pending git attachment %s is still an LFS pointer", rel)
		}
		gotSHA, gotSize, err := armsync.FileSHA256AndSize(stagedDst)
		if err != nil {
			_ = os.RemoveAll(stageDir)
			return err
		}
		if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
			_ = os.RemoveAll(stageDir)
			return fmt.Errorf("pending git attachment %s sha256 mismatch: got %s, want %s", rel, gotSHA, wantSHA)
		}
		if it.size > 0 && gotSize != it.size {
			_ = os.RemoveAll(stageDir)
			return fmt.Errorf("pending git attachment %s size mismatch: got %d, want %d", rel, gotSize, it.size)
		}
		info, err := os.Stat(stagedDst)
		if err != nil {
			_ = os.RemoveAll(stageDir)
			return err
		}
		plan.Copies = append(plan.Copies, armsync.MaterializationCopy{
			TargetRel:      rel,
			StagedRel:      rel,
			ExpectedSHA256: gotSHA,
		})
		updates = append(updates, readyUpdate{
			id:      it.id,
			paperID: it.paperID,
			path:    it.path,
			sha256:  wantSHA,
			mtime:   info.ModTime().UTC().UnixMilli(),
			rel:     rel,
		})
	}
	if len(updates) == 0 {
		_ = os.RemoveAll(stageDir)
		return nil
	}
	if !plan.IsEmpty() {
		if err := armsync.PersistPlanToStageDir(stageDir, plan); err != nil {
			_ = os.RemoveAll(stageDir)
			return err
		}
	}
	nowMS := e.NowMS()
	wroteJournal := false
	if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
		acceptedRels := make(map[string]bool, len(updates))
		for _, u := range updates {
			res, err := tx.ExecContext(ctx, `
				UPDATE attachments
				SET state = 'ok', mtime = ?
				WHERE id = ?
				  AND paper_id = ?
				  AND state = 'remote'
				  AND link_mode = 'managed'
				  AND path = ?
				  AND LOWER(TRIM(COALESCE(sha256, ''))) = ?
				  AND EXISTS (
					SELECT 1 FROM papers p
					WHERE p.id = attachments.paper_id
					  AND p.deleted_at IS NULL
					  AND (? = 1 OR p.private = 0)
				  )
			`, u.mtime, u.id, u.paperID, u.path, u.sha256, armsync.BoolToInt(includePrivate))
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			acceptedRels[u.rel] = true
			if e.Enqueuer() != nil {
				if err := e.Enqueuer().EnqueueAttachment(ctx, tx, u.paperID, u.id); err != nil {
					return err
				}
			}
		}
		filteredPlan := armsync.MaterializationPlan{Revision: plan.Revision}
		for _, c := range plan.Copies {
			if acceptedRels[c.TargetRel] {
				filteredPlan.Copies = append(filteredPlan.Copies, c)
			}
		}
		if filteredPlan.IsEmpty() {
			return nil
		}
		wroteJournal = true
		return armsync.WriteMaterializationJournalTx(ctx, tx, remoteID, stageDir, filteredPlan, nowMS)
	}); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}
	if !wroteJournal {
		_ = os.RemoveAll(stageDir)
		return nil
	}
	if err := e.ReplayJournal(ctx, remoteID); err != nil {
		return err
	}
	_ = pruneLFSCache(ctx, gitRepoDir)
	return nil
}
