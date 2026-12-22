package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
)

var errWebDAVRetryAttempt = errors.New("webdav sync retry attempt")

// webdavSyncSession holds state that persists across 412/OCC retry attempts
// under a single non-exclusive WebDAV sync lock.
type webdavSyncSession struct {
	e                      *runner
	remote                 armsync.Remote
	creds                  armsync.Credentials
	client                 *webdavClient
	stateDir               string
	tmpRoot                string
	syncLock               *webdavLockHandle
	lastManifest           Manifest
	baseTree               *armsync.MapTreeReader
	syncStartAt            int64
	tombstoneCutoff        int64
	result                 *armsync.SyncResult
	cachedRemoteBySHA      map[string][]byte
	expectExistingManifest bool
	finalCommittedManifest Manifest
	skippedAnyPaper        bool
}

// webdavSyncAttempt holds working state for one WebDAV sync attempt.
type webdavSyncAttempt struct {
	sess    *webdavSyncSession
	attempt int

	// Step 1: local export state.
	expRep             *armsync.ExportReport
	localManagedSHAs   map[string]string
	localVerifiedBySHA map[string]string
	// unchangedLocalSHA maps a library file whose size and mtime still match its
	// row to the recorded SHA-256.
	unchangedLocalSHA  map[string]string
	localPrivatePapers map[string]bool
	localTree          *armsync.MapTreeReader

	// Step 2: remote manifest and fetched objects.
	remoteManifest               Manifest
	remoteETag                   string
	remoteExists                 bool
	remoteChanged                bool
	remoteTree                   *armsync.MapTreeReader
	stagedRemotePDFs             map[string]string // sha256 -> temp file on disk
	remoteCandidateSHA           map[string]bool
	remoteHasSHA                 map[string]bool
	opaqueRemotePrivateIDs       map[string]bool
	transitionedRemotePrivateIDs map[string]bool

	// Step 3: merge and post-merge mutations.
	revUUID               uuid.UUID
	revStageDir           string
	finalFiles            map[string][]byte
	mergeRes              *armsync.MergeResult
	targetSnap            *armsync.SyncDirSnapshot
	purgedIDs             []string
	convCopies            []armsync.MaterializationCopy
	convStagedFiles       map[string]string
	hasPostMergeMutations bool
	finalBinaries         map[string]webdavBinaryTarget

	// Step 4: uploaded objects and committed manifest.
	deviceID          string
	committedManifest Manifest
	committedETag     string

	// Step 5: materialization staging.
	plan               armsync.MaterializationPlan
	stagedManagedFiles map[string]string
	remoteOnlyManaged  map[string]bool
	journalCommitted   bool
}

func (e *runner) runWebDAVSync(ctx context.Context, remote armsync.Remote, creds armsync.Credentials) (*armsync.SyncResult, error) {
	ctx, sess, err := e.prepareWebDAVSyncSession(ctx, remote, creds)
	if err != nil {
		return nil, err
	}
	defer sess.syncLock.release()

	for attempt := 0; attempt <= armsync.MaxPushRetries; attempt++ {
		if attempt > 0 {
			sess.result.Retries = attempt
		}
		err := sess.runAttempt(ctx, attempt)
		if errors.Is(err, errWebDAVRetryAttempt) {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}

	// Release our non-exclusive sync lock BEFORE optionally triggering the
	// separate daily exclusive-lock prune step (never runs on idle syncs, G1).
	sess.syncLock.release()
	if sess.result.Pushed && !sess.skippedAnyPaper && hasExpiredWebDAVCandidate(sess.finalCommittedManifest, e.NowMS(), e.GCGracePeriod()) {
		_, _ = e.pruneWebDAV(ctx, remote, creds)
	}

	return sess.result, nil
}

// prepareWebDAVSyncSession replays pending journals, cleans orphan staging
// dirs, acquires the non-exclusive WebDAV sync lock, and loads baseline state.
func (e *runner) prepareWebDAVSyncSession(ctx context.Context, remote armsync.Remote, creds armsync.Credentials) (context.Context, *webdavSyncSession, error) {
	ctx = e.PrepareHTTP(ctx)
	client := newWebDAVClientWithTransfer(remote.URL, creds, e.HTTPClient(), e.TransferHTTPClient())
	stateDir := e.StateDir(remote.ID)

	// Step 0: Replay this remote's committed materialization journal from any
	// prior crash (then other remotes' journals under their own locks) before
	// inspecting SQLite or libraryDir, and discard uncommitted staging dirs.
	if err := e.ReplayJournals(ctx, remote.ID); err != nil {
		return ctx, nil, fmt.Errorf("replay pending materialization journals: %w", err)
	}
	armsync.CleanupOrphanStagingDirs(ctx, e.DB().Reader(), stateDir)

	// Acquire non-exclusive restic-style sync lock (G1). If an exclusive GC lock
	// is currently held on the remote, abort immediately with zero writes.
	syncLock, err := e.acquireWebDAVLock(ctx, client, false, "after_sync_lock_before_relist")
	if err != nil {
		return ctx, nil, err
	}

	lastManifest, baseTree, err := loadWebDAVStateFromSQLite(ctx, e.DB().Reader(), remote.ID)
	if err != nil {
		syncLock.release()
		return ctx, nil, err
	}

	// Capture syncStartAt before exporting. Tombstone purge and linked->managed
	// conversion happen ONLY after fetching and merging the remote manifest (G2).
	syncStartAt := e.NowMS()
	return ctx, &webdavSyncSession{
		e:                 e,
		remote:            remote,
		creds:             creds,
		client:            client,
		stateDir:          stateDir,
		tmpRoot:           filepath.Join(stateDir, "tmp"),
		syncLock:          syncLock,
		lastManifest:      lastManifest,
		baseTree:          baseTree,
		syncStartAt:       syncStartAt,
		tombstoneCutoff:   e.TombstoneCutoffMS(syncStartAt),
		result:            &armsync.SyncResult{RemoteID: remote.ID},
		cachedRemoteBySHA: make(map[string][]byte),
		// Once a WebDAV remote has been initialized (recorded locally in
		// sync_webdav_state / remotes.last_sync_rev, or observed as existing on an
		// earlier attempt under this active syncLock), an unexpected 404 on
		// .armari-manifest.json must fail closed instead of re-bootstrapping with
		// If-None-Match: * and wiping peer state.
		expectExistingManifest: strings.TrimSpace(lastManifest.Revision) != "" || strings.TrimSpace(remote.LastSyncRev) != "",
	}, nil
}

func (s *webdavSyncSession) runAttempt(ctx context.Context, attempt int) error {
	a := &webdavSyncAttempt{
		sess:             s,
		attempt:          attempt,
		stagedRemotePDFs: make(map[string]string),
	}
	defer a.cleanup()

	if err := a.exportLocalState(ctx); err != nil {
		return err
	}
	if err := a.fetchRemoteState(ctx); err != nil {
		return err
	}
	if err := a.mergeAndPlanLocalMutations(ctx); err != nil {
		return err
	}
	if err := a.uploadObjectsAndCommitManifest(ctx); err != nil {
		return err
	}
	return a.stageAndCommitLocalState(ctx)
}

func (a *webdavSyncAttempt) cleanupStaged() {
	for sha, tmp := range a.stagedRemotePDFs {
		_ = os.Remove(tmp)
		delete(a.stagedRemotePDFs, sha)
	}
}

func (a *webdavSyncAttempt) cleanup() {
	a.cleanupStaged()
	if !a.journalCommitted && a.revStageDir != "" {
		_ = os.RemoveAll(a.revStageDir)
	}
}

// exportLocalState executes Step 1: export authoritative SQLite metadata into
// a temporary directory without mutating libraryDir.
func (a *webdavSyncAttempt) exportLocalState(ctx context.Context) error {
	s := a.sess
	e := s.e

	_ = os.MkdirAll(s.tmpRoot, 0o755)
	exportMetaDir, err := os.MkdirTemp(s.tmpRoot, "export-*")
	if err != nil {
		return fmt.Errorf("create webdav temp export dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(exportMetaDir) }()

	expRep, err := armsync.Export(ctx, e.DB().Writer(), armsync.ExportOptions{
		LibraryDir:     e.LibraryDir(),
		MetaOutputDir:  exportMetaDir,
		StateDir:       s.stateDir,
		IncludePrivate: s.remote.Options.IncludePrivate,
		Full:           true,
	})
	if err != nil {
		return fmt.Errorf("webdav export: %w", err)
	}
	a.expRep = expRep
	if a.attempt == 0 {
		s.result.ExportedPapers = expRep.ExportedPapers
	}

	localManagedAtts, err := armsync.QuerySyncableManagedAttachments(ctx, e.DB().Reader(), s.remote.Options.IncludePrivate)
	if err != nil {
		return fmt.Errorf("query local managed attachments: %w", err)
	}
	a.localManagedSHAs = make(map[string]string, len(localManagedAtts))
	a.unchangedLocalSHA = make(map[string]string, len(localManagedAtts))
	for _, att := range localManagedAtts {
		if full := filepath.Join(e.LibraryDir(), filepath.FromSlash(att.Path)); att.UnchangedOnDisk(full) {
			a.unchangedLocalSHA[full] = att.SHA256
		}
		if att.Path != "" && att.SHA256 != "" {
			a.localManagedSHAs[att.Path] = att.SHA256
		}
	}
	a.localVerifiedBySHA = armsync.IndexLocalVerifiedFilesBySHA(e.LibraryDir(), localManagedAtts)

	if !s.remote.Options.IncludePrivate {
		a.localPrivatePapers, err = armsync.QueryLocalPrivatePaperIDs(ctx, e.DB().Reader())
		if err != nil {
			return fmt.Errorf("query local private paper ids: %w", err)
		}
	}
	localPaths, err := armsync.BuildLocalSyncedFileSet(expRep.SyncedFiles, expRep.PrivatePaperDirs, exportMetaDir, localManagedAtts)
	if err != nil {
		return fmt.Errorf("build local webdav file set: %w", err)
	}
	a.localTree, err = readMetaTreeFromDisk(exportMetaDir, localPaths)
	if err != nil {
		return fmt.Errorf("read local webdav tree: %w", err)
	}
	return e.HitWebDAVSyncPhase("after_export")
}

// fetchRemoteState executes Step 2: fetch the remote manifest, validate and
// load metadata objects, classify remote private papers, and stage non-private
// binary attachments when OnDemandPDF is disabled.
func (a *webdavSyncAttempt) fetchRemoteState(ctx context.Context) error {
	s := a.sess
	e := s.e

	remoteManifest, remoteETag, remoteExists, err := s.client.getManifest(ctx)
	if err != nil {
		return fmt.Errorf("fetch webdav manifest: %w", err)
	}
	if !remoteExists {
		if s.expectExistingManifest {
			return fmt.Errorf("fetch webdav manifest: %s unexpectedly missing (404) on initialized remote", ManifestName)
		}
	} else {
		s.expectExistingManifest = true
	}
	if err := e.HitWebDAVSyncPhase("after_fetch_manifest"); err != nil {
		return err
	}

	a.remoteManifest = remoteManifest
	a.remoteETag = remoteETag
	a.remoteExists = remoteExists
	a.remoteChanged = remoteExists && remoteManifest.Revision != s.lastManifest.Revision
	a.remoteTree = &armsync.MapTreeReader{Files: make(map[string][]byte)}

	// Track live remote objects (Files) separately from GC candidates:
	// a candidate SHA MUST NEVER be trusted as already-present (R3).
	a.remoteCandidateSHA = make(map[string]bool, len(remoteManifest.GCCandidates))
	for rawSHA := range remoteManifest.GCCandidates {
		if sha := strings.ToLower(strings.TrimSpace(rawSHA)); len(sha) == 64 {
			a.remoteCandidateSHA[sha] = true
		}
	}
	a.remoteHasSHA = make(map[string]bool, len(remoteManifest.Files))

	if !remoteExists {
		return nil
	}

	// Pass 1: Validate every manifest entry path and SHA and load metadata objects into remoteTree.
	for _, rel := range armsync.SortedMapKeys(remoteManifest.Files) {
		if _, pErr := armsync.ValidateSyncRelPath(rel); pErr != nil {
			return fmt.Errorf("invalid manifest path %q: %w", rel, pErr)
		}
		entry := remoteManifest.Files[rel]
		entrySHA := strings.ToLower(strings.TrimSpace(entry.SHA256))
		if _, vErr := webdavObjectPath(entrySHA); vErr != nil {
			return fmt.Errorf("invalid manifest entry %s: %w", rel, vErr)
		}
		a.remoteHasSHA[entrySHA] = true

		if !armsync.IsSyncMetaPath(rel) {
			continue
		}

		// Metadata object: reuse verified SQLite base copy or in-memory SHA cache if digest matches.
		if prevEntry, hadPrev := s.lastManifest.Files[rel]; hadPrev && strings.EqualFold(prevEntry.SHA256, entrySHA) {
			if data, ok, bErr := s.baseTree.ReadFile(rel); bErr == nil && ok {
				sum := sha256.Sum256(data)
				if hex.EncodeToString(sum[:]) == entrySHA {
					a.remoteTree.Files[rel] = data
					continue
				}
			}
		}
		if cached, ok := s.cachedRemoteBySHA[entrySHA]; ok {
			a.remoteTree.Files[rel] = cached
			continue
		}
		data, err := s.client.getObjectBytes(ctx, entrySHA)
		if err != nil {
			return fmt.Errorf("fetch webdav file %s: %w", rel, err)
		}
		s.cachedRemoteBySHA[entrySHA] = data
		a.remoteTree.Files[rel] = data
	}

	// J3: Identify remote private papers before downloading any binary objects.
	// Only classify remote private: false->true transitions when remoteChanged
	// (mergeRes != nil); when !remoteChanged, match git_sync.go by treating
	// remote private papers as opaque via FindOpaqueRemotePrivatePaperIDs.
	if !s.remote.Options.IncludePrivate {
		if a.remoteChanged {
			a.opaqueRemotePrivateIDs, a.transitionedRemotePrivateIDs, err = armsync.ClassifyRemotePrivatePapers(s.baseTree, a.localTree, a.remoteTree, a.localPrivatePapers)
			if err != nil {
				return fmt.Errorf("classify remote webdav private papers: %w", err)
			}
		} else {
			a.opaqueRemotePrivateIDs, err = armsync.FindOpaqueRemotePrivatePaperIDs(a.remoteTree, a.localPrivatePapers)
			if err != nil {
				return fmt.Errorf("inspect remote webdav opaque private papers: %w", err)
			}
		}
	}

	// Pass 2: Download non-private binary attachments when OnDemandPDF=false.
	if !s.remote.Options.OnDemandPDF {
		for _, rel := range armsync.SortedMapKeys(remoteManifest.Files) {
			if armsync.IsSyncMetaPath(rel) {
				continue
			}
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && (a.localPrivatePapers[pid] || a.opaqueRemotePrivateIDs[pid] || a.transitionedRemotePrivateIDs[pid]) {
				continue
			}
			entry := remoteManifest.Files[rel]
			entrySHA := strings.ToLower(strings.TrimSpace(entry.SHA256))
			localDisk, jErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), rel)
			if jErr != nil {
				return fmt.Errorf("invalid webdav attachment path %q: %w", rel, jErr)
			}
			if diskSHA, _, err := armsync.FileSHA256AndSize(localDisk); err == nil && strings.EqualFold(diskSHA, entrySHA) {
				continue
			}
			if _, alreadyStaged := a.stagedRemotePDFs[entrySHA]; alreadyStaged {
				continue
			}
			tmpF, err := os.CreateTemp(s.tmpRoot, "obj-*")
			if err != nil {
				return err
			}
			tmpPath := tmpF.Name()
			_ = tmpF.Close()
			if err := s.client.getObjectToFile(ctx, entrySHA, tmpPath); err != nil {
				_ = os.Remove(tmpPath)
				return fmt.Errorf("download webdav attachment %s: %w", rel, err)
			}
			a.stagedRemotePDFs[entrySHA] = tmpPath
		}
	}
	return nil
}

// mergeAndPlanLocalMutations executes Step 3: perform in-memory 3-way merge
// when remote changed, apply privacy filtering, tombstone pruning, and
// linked->managed conversion staging, and compute target binary entries.
func (a *webdavSyncAttempt) mergeAndPlanLocalMutations(ctx context.Context) error {
	s := a.sess
	e := s.e

	revUUID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	a.revUUID = revUUID
	a.revStageDir = filepath.Join(s.stateDir, "staging", "dav-"+revUUID.String())
	_ = os.RemoveAll(a.revStageDir)

	a.finalFiles = make(map[string][]byte, len(a.localTree.Files))
	for k, v := range a.localTree.Files {
		a.finalFiles[k] = v
	}

	if !a.remoteChanged {
		a.targetSnap, err = armsync.ParseSnapshot(a.localTree)
		if err != nil {
			return fmt.Errorf("parse local webdav snapshot: %w", err)
		}
	} else {
		remoteDev := strings.TrimSpace(a.remoteManifest.DeviceName)
		if remoteDev == "" {
			remoteDev = "remote"
		}
		a.mergeRes, err = armsync.ThreeWayMerge(s.baseTree, a.localTree, a.remoteTree, e.DeviceName(), remoteDev)
		if err != nil {
			return fmt.Errorf("webdav three-way merge: %w", err)
		}
		a.targetSnap = a.mergeRes.Snapshot
		a.finalFiles = a.mergeRes.MergedFiles
	}

	// Post-merge H5 + G2 steps:
	// 1. Strip locally private papers when IncludePrivate=false (local-wins
	//    while private: ignore remote edits and never re-add to manifest).
	// 2. Preserve opaque remote private papers verbatim without importing locally.
	// 3. Prepare transitioned remote private papers.
	// 4. Purge expired tombstones (skipping papers restored by the merge).
	// 5. Stage linked->managed conversions into revStageDir.
	strippedPrivateIDs := armsync.StripExcludedPrivatePapersFromSnapshot(a.targetSnap, a.localPrivatePapers)
	if len(strippedPrivateIDs) > 0 {
		if a.mergeRes != nil {
			armsync.PruneMergedResultPapers(a.mergeRes, strippedPrivateIDs)
		}
		deletePaperFilesFromMap(a.finalFiles, strippedPrivateIDs)
	}

	if len(a.opaqueRemotePrivateIDs) > 0 {
		strippedOpaqueIDs := armsync.StripExcludedPrivatePapersFromSnapshot(a.targetSnap, a.opaqueRemotePrivateIDs)
		if a.mergeRes != nil && len(strippedOpaqueIDs) > 0 {
			armsync.PruneMergedResultPapers(a.mergeRes, strippedOpaqueIDs)
		}
		for pid := range a.opaqueRemotePrivateIDs {
			deletePaperFilesFromMap(a.finalFiles, []string{pid})
		}
		for rel, data := range a.remoteTree.Files {
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && a.opaqueRemotePrivateIDs[pid] {
				a.finalFiles[rel] = data
			}
		}
	}

	var transitionedRemotePrivateBundles []*armsync.SyncPaperBundle
	if len(a.transitionedRemotePrivateIDs) > 0 {
		transitionedRemotePrivateBundles, err = armsync.PrepareTransitionedRemotePrivatePapers(
			a.mergeRes, a.targetSnap, a.transitionedRemotePrivateIDs, e.DeviceName(), s.syncStartAt,
		)
		if err != nil {
			return fmt.Errorf("prepare transitioned remote private papers: %w", err)
		}
	}

	a.purgedIDs = armsync.PruneExpiredTombstonesFromSnapshot(a.targetSnap, s.tombstoneCutoff)
	if len(a.purgedIDs) > 0 {
		if a.mergeRes != nil {
			armsync.PruneMergedResultPapers(a.mergeRes, a.purgedIDs)
		}
		deletePaperFilesFromMap(a.finalFiles, a.purgedIDs)
	}

	if s.remote.Options.ConvertLinkedToManaged && a.targetSnap != nil {
		convUpdatedFiles, convCopies, convStagedFiles, _, err := armsync.StageLinkedToManagedInSnapshot(
			ctx, e.DB().Reader(), e.LibraryDir(), a.revStageDir, a.targetSnap, s.syncStartAt, s.remote.Options.IncludePrivate,
		)
		if err != nil {
			return fmt.Errorf("stage webdav post-merge linked conversions: %w", err)
		}
		a.convCopies = convCopies
		a.convStagedFiles = convStagedFiles
		for rel, data := range convUpdatedFiles {
			a.finalFiles[rel] = data
		}
	}
	a.hasPostMergeMutations = len(a.purgedIDs) > 0 || len(a.convCopies) > 0

	a.buildFinalBinaries(transitionedRemotePrivateBundles)
	return nil
}

func deletePaperFilesFromMap(files map[string][]byte, paperIDs []string) {
	for _, pid := range paperIDs {
		pfx := armsync.PaperRelDir(pid) + "/"
		for rel := range files {
			if strings.HasPrefix(rel, pfx) {
				delete(files, rel)
			}
		}
	}
}

func (a *webdavSyncAttempt) buildFinalBinaries(transitionedRemotePrivateBundles []*armsync.SyncPaperBundle) {
	e := a.sess.e
	a.finalBinaries = make(map[string]webdavBinaryTarget)
	if !a.remoteChanged {
		for _, pid := range armsync.SortedMapKeys(a.targetSnap.Papers) {
			bundle := a.targetSnap.Papers[pid]
			if bundle == nil {
				continue
			}
			for _, att := range bundle.Paper.Attachments {
				if att.LinkMode != model.LinkManaged || strings.TrimSpace(att.Path) == "" {
					continue
				}
				rel := filepath.ToSlash(strings.TrimSpace(att.Path))
				diskPath := filepath.Join(e.LibraryDir(), filepath.FromSlash(rel))
				if stagedPath, ok := a.convStagedFiles[rel]; ok {
					diskPath = stagedPath
				}
				a.finalBinaries[rel] = webdavBinaryTarget{
					localDiskPath:       diskPath,
					expectedSHA:         strings.ToLower(strings.TrimSpace(att.SHA256)),
					expectedSize:        att.Size,
					fallbackRemoteEntry: a.remoteManifest.Files[rel],
				}
			}
		}
		return
	}

	acByTarget := make(map[string]armsync.AttachmentCopyInstruction, len(a.mergeRes.AttachmentCopies))
	for _, ac := range a.mergeRes.AttachmentCopies {
		if target := filepath.ToSlash(strings.TrimSpace(ac.TargetPath)); target != "" {
			acByTarget[target] = ac
		}
	}

	addBinaryTarget := func(targetRel, expSHA string, expSize int64) {
		if targetRel == "" {
			return
		}
		expSHA = strings.ToLower(strings.TrimSpace(expSHA))
		if stagedPath, ok := a.convStagedFiles[targetRel]; ok {
			a.finalBinaries[targetRel] = webdavBinaryTarget{
				localDiskPath: stagedPath,
				expectedSHA:   expSHA,
				expectedSize:  expSize,
			}
			return
		}
		if ac, ok := acByTarget[targetRel]; ok {
			if ac.SourceSide == "remote" {
				if re, hasRE := a.remoteManifest.Files[filepath.ToSlash(ac.SourcePath)]; hasRE {
					reCopy := re
					a.finalBinaries[targetRel] = webdavBinaryTarget{
						expectedSHA:  expSHA,
						expectedSize: expSize,
						remoteEntry:  &reCopy,
					}
					return
				}
				a.finalBinaries[targetRel] = webdavBinaryTarget{
					expectedSHA:  expSHA,
					expectedSize: expSize,
				}
				return
			}
			srcRel := filepath.ToSlash(ac.SourcePath)
			a.finalBinaries[targetRel] = webdavBinaryTarget{
				localDiskPath:       filepath.Join(e.LibraryDir(), filepath.FromSlash(srcRel)),
				expectedSHA:         expSHA,
				expectedSize:        expSize,
				fallbackRemoteEntry: a.remoteManifest.Files[srcRel],
			}
			return
		}
		a.finalBinaries[targetRel] = webdavBinaryTarget{
			localDiskPath:       filepath.Join(e.LibraryDir(), filepath.FromSlash(targetRel)),
			expectedSHA:         expSHA,
			expectedSize:        expSize,
			fallbackRemoteEntry: a.remoteManifest.Files[targetRel],
		}
	}

	for _, bundle := range a.targetSnap.Papers {
		for _, att := range bundle.Paper.Attachments {
			if att.LinkMode == model.LinkManaged && strings.TrimSpace(att.Path) != "" {
				addBinaryTarget(filepath.ToSlash(strings.TrimSpace(att.Path)), att.SHA256, att.Size)
			}
		}
	}
	for _, bundle := range transitionedRemotePrivateBundles {
		for _, att := range bundle.Paper.Attachments {
			if att.LinkMode == model.LinkManaged && strings.TrimSpace(att.Path) != "" {
				addBinaryTarget(filepath.ToSlash(strings.TrimSpace(att.Path)), att.SHA256, att.Size)
			}
		}
	}
	for targetRel := range acByTarget {
		if _, exists := a.finalBinaries[targetRel]; !exists {
			addBinaryTarget(targetRel, "", 0)
		}
	}
	if len(a.transitionedRemotePrivateIDs) > 0 {
		a.mergeRes.AttachmentCopies = armsync.FilterAttachmentCopiesExcluding(a.mergeRes.AttachmentCopies, a.transitionedRemotePrivateIDs)
	}
}
