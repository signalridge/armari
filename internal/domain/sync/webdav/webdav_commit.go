package webdav

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
)

// uploadObjectsAndCommitManifest executes Step 4: re-validate the exported
// snapshot, upload missing or candidate objects, build retained & GC-candidate
// sets, and conditionally PUT the next manifest.
func (a *webdavSyncAttempt) uploadObjectsAndCommitManifest(ctx context.Context) error {
	s := a.sess
	e := s.e

	// J1/L1: Re-validate exported PaperVersions + private flags + GlobalsSig
	// against SQLite before uploading any objects to WebDAV; on mismatch
	// abort this attempt and retry from fresh Export.
	if ok, vErr := armsync.VerifySyncSnapshotUnchanged(ctx, e.DB().Reader(), a.expRep.PaperVersions, a.expRep.GlobalsSig); vErr != nil {
		return fmt.Errorf("re-validate snapshot before webdav upload: %w", vErr)
	} else if !ok {
		if a.attempt < armsync.MaxPushRetries {
			return errWebDAVRetryAttempt
		}
		return armsync.ErrRevisionConflict
	}

	nowMS := e.NowMS()
	nextManifest := Manifest{
		FormatVersion: webdavManifestVersion,
		Revision:      a.revUUID.String(),
		PrevRevision:  a.remoteManifest.Revision,
		DeviceName:    e.DeviceName(),
		UpdatedAt:     nowMS,
		Files:         make(map[string]FileEntry, len(a.finalFiles)+len(a.finalBinaries)),
	}

	manifestChanged := !a.remoteExists
	changedMeta, err := a.uploadMetadataFiles(ctx, &nextManifest)
	if err != nil {
		return err
	}
	manifestChanged = manifestChanged || changedMeta

	changedBin, err := a.uploadBinaryFiles(ctx, &nextManifest)
	if err != nil {
		return err
	}
	manifestChanged = manifestChanged || changedBin

	// J3: Preserve opaque remote-private binary attachment entries verbatim
	// from remoteManifest.Files without downloading or re-uploading them.
	if len(a.opaqueRemotePrivateIDs) > 0 {
		for rel, entry := range a.remoteManifest.Files {
			if armsync.IsSyncMetaPath(rel) {
				continue
			}
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && a.opaqueRemotePrivateIDs[pid] {
				nextManifest.Files[rel] = entry
			}
		}
	}

	for rel := range a.remoteManifest.Files {
		if _, keep := nextManifest.Files[rel]; !keep {
			manifestChanged = true
			break
		}
	}

	changedGC, err := a.buildRetainedAndGCCandidates(ctx, &nextManifest, nowMS)
	if err != nil {
		return err
	}
	manifestChanged = manifestChanged || changedGC

	if err := e.HitWebDAVSyncPhase("after_upload_objects_before_manifest"); err != nil {
		return err
	}

	a.committedManifest = a.remoteManifest
	a.committedETag = a.remoteETag
	if manifestChanged {
		// J1/L1: Re-validate exported PaperVersions + private flags + GlobalsSig
		// right before publishing the manifest; on mismatch abort and retry from Export.
		if ok, vErr := armsync.VerifySyncSnapshotUnchanged(ctx, e.DB().Reader(), a.expRep.PaperVersions, a.expRep.GlobalsSig); vErr != nil {
			return fmt.Errorf("re-validate snapshot before webdav manifest commit: %w", vErr)
		} else if !ok {
			if a.attempt < armsync.MaxPushRetries {
				return errWebDAVRetryAttempt
			}
			return armsync.ErrRevisionConflict
		}
		// H2: Abort BEFORE writing the manifest if the sync lock failed to
		// refresh or has reached/exceeded the stale threshold.
		if err := s.syncLock.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
			return err
		}
		mBytes, err := armsync.MarshalDeterministicJSON(nextManifest)
		if err != nil {
			return err
		}
		rejected, newETag, err := s.client.putManifest(ctx, mBytes, a.remoteETag, !a.remoteExists)
		if err != nil {
			if rejected {
				if a.attempt < armsync.MaxPushRetries {
					// 412 race: nothing live was mutated; retry cleanly from the new manifest.
					return errWebDAVRetryAttempt
				}
				return fmt.Errorf("commit webdav manifest: %w", armsync.ErrRevisionConflict)
			}
			return fmt.Errorf("commit webdav manifest: %w", err)
		}
		s.result.Pushed = true
		a.committedManifest = nextManifest
		a.committedETag = newETag
	}

	return e.HitWebDAVSyncPhase("after_manifest_put_before_import")
}

func (a *webdavSyncAttempt) uploadMetadataFiles(ctx context.Context, nextManifest *Manifest) (bool, error) {
	s := a.sess
	e := s.e
	changed := false

	for _, rel := range armsync.SortedMapKeys(a.finalFiles) {
		data := a.finalFiles[rel]
		sum := sha256.Sum256(data)
		shaHex := hex.EncodeToString(sum[:])
		size := int64(len(data))

		isCand := a.remoteCandidateSHA[shaHex]
		if isCand || !a.remoteHasSHA[shaHex] {
			if err := s.syncLock.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
				return false, err
			}
			if err := s.client.putObjectBytes(ctx, shaHex, data, isCand); err != nil {
				return false, fmt.Errorf("upload webdav metadata object %s (%s): %w", rel, shaHex, err)
			}
			a.remoteHasSHA[shaHex] = true
		}

		prev, hadPrev := a.remoteManifest.Files[rel]
		ver := prev.Version
		if !hadPrev || !strings.EqualFold(prev.SHA256, shaHex) || prev.Size != size {
			ver++
			changed = true
		}
		nextManifest.Files[rel] = FileEntry{SHA256: shaHex, Size: size, Version: ver}
	}
	return changed, nil
}

func (a *webdavSyncAttempt) ensureRemoteObjectPresent(ctx context.Context, shaHex string) error {
	if !a.remoteCandidateSHA[shaHex] && a.remoteHasSHA[shaHex] {
		return nil
	}
	exists, err := a.sess.client.objectExists(ctx, shaHex)
	if err != nil {
		return err
	}
	if !exists {
		objPath, _ := webdavObjectPath(shaHex)
		return fmt.Errorf("sync: missing webdav object %s for undownloaded attachment", objPath)
	}
	a.remoteHasSHA[shaHex] = true
	return nil
}

// stageFileForUpload copies srcPath into a private temporary file under
// uploadStageDir in a single streaming pass while computing its SHA-256 digest
// and size and checking for an LFS pointer prefix. Uploading the returned
// stagedPath guarantees the bytes transmitted over WebDAV match the advertised
// digest even if srcPath is modified concurrently on disk.
func stageFileForUpload(uploadStageDir, srcPath string) (stagedPath, shaHex string, size int64, isPtr bool, cleanup func(), err error) {
	cleanup = func() {}
	in, err := os.Open(srcPath)
	if err != nil {
		return "", "", 0, false, cleanup, err
	}
	defer in.Close()

	fi, err := in.Stat()
	if err != nil {
		return "", "", 0, false, cleanup, err
	}
	if !fi.Mode().IsRegular() {
		return "", "", 0, false, cleanup, fmt.Errorf("sync: upload source %q is not a regular file", srcPath)
	}

	if err := os.MkdirAll(uploadStageDir, 0o700); err != nil {
		return "", "", 0, false, cleanup, err
	}
	tmp, err := os.CreateTemp(uploadStageDir, "obj-*")
	if err != nil {
		return "", "", 0, false, cleanup, err
	}
	tmpPath := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	var prefix [1025]byte
	var prefixLen int
	buf := make([]byte, 32*1024)
	var total int64
	for {
		nr, rErr := in.Read(buf)
		if nr > 0 {
			chunk := buf[:nr]
			if prefixLen < len(prefix) {
				nCopy := copy(prefix[prefixLen:], chunk)
				prefixLen += nCopy
			}
			if _, wErr := tmp.Write(chunk); wErr != nil {
				_ = tmp.Close()
				return "", "", 0, false, cleanup, wErr
			}
			_, _ = h.Write(chunk)
			total += int64(nr)
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			_ = tmp.Close()
			return "", "", 0, false, cleanup, rErr
		}
	}
	if err := tmp.Close(); err != nil {
		return "", "", 0, false, cleanup, err
	}

	if total <= 1024 && armsync.IsLFSPointer(prefix[:prefixLen]) {
		return "", "", total, true, cleanup, nil
	}

	removeTmp = false
	return tmpPath, hex.EncodeToString(h.Sum(nil)), total, false, func() { _ = os.Remove(tmpPath) }, nil
}

func (a *webdavSyncAttempt) uploadBinaryFiles(ctx context.Context, nextManifest *Manifest) (bool, error) {
	s := a.sess
	e := s.e
	changed := false

	uploadStageDir := filepath.Join(s.stateDir, "staging", "upload-"+a.revUUID.String())
	defer func() {
		_ = os.RemoveAll(uploadStageDir)
	}()

	for _, rel := range armsync.SortedMapKeys(a.finalBinaries) {
		bt := a.finalBinaries[rel]
		var shaHex string
		var size int64
		var uploadFromDisk string
		cleanupStaged := func() {}

		switch {
		case bt.remoteEntry != nil && bt.remoteEntry.SHA256 != "":
			shaHex = strings.ToLower(strings.TrimSpace(bt.remoteEntry.SHA256))
			size = bt.remoteEntry.Size
		case bt.expectedSHA != "" && a.unchangedLocalSHA[bt.localDiskPath] == bt.expectedSHA &&
			a.remoteHasSHA[bt.expectedSHA] && !a.remoteCandidateSHA[bt.expectedSHA]:
			// Unchanged locally and already stored remotely: nothing to stage.
			shaHex = bt.expectedSHA
			size = bt.expectedSize
		case bt.localDiskPath != "":
			stagedPath, diskSHA, diskSize, isPtr, cleanFn, stageErr := stageFileForUpload(uploadStageDir, bt.localDiskPath)
			switch {
			case stageErr == nil && !isPtr:
				if bt.expectedSHA == "" || strings.EqualFold(diskSHA, bt.expectedSHA) {
					shaHex = diskSHA
					size = diskSize
					uploadFromDisk = stagedPath
					cleanupStaged = cleanFn
				} else {
					cleanFn()
					if err := a.ensureRemoteObjectPresent(ctx, bt.expectedSHA); err != nil {
						return false, fmt.Errorf("local file %s sha256 mismatch (disk=%s, db=%s) and remote object unavailable: %w", rel, diskSHA, bt.expectedSHA, err)
					}
					shaHex = bt.expectedSHA
					size = bt.expectedSize
				}
			case stageErr == nil && isPtr:
				cleanFn()
				if bt.expectedSHA != "" {
					shaHex = bt.expectedSHA
					size = bt.expectedSize
				} else if bt.fallbackRemoteEntry.SHA256 != "" {
					shaHex = strings.ToLower(strings.TrimSpace(bt.fallbackRemoteEntry.SHA256))
					size = bt.fallbackRemoteEntry.Size
				}
			case errors.Is(stageErr, os.ErrNotExist):
				if bt.expectedSHA != "" {
					shaHex = bt.expectedSHA
					size = bt.expectedSize
				} else if bt.fallbackRemoteEntry.SHA256 != "" {
					shaHex = strings.ToLower(strings.TrimSpace(bt.fallbackRemoteEntry.SHA256))
					size = bt.fallbackRemoteEntry.Size
				}
			default:
				return false, fmt.Errorf("stage %s for upload: %w", rel, stageErr)
			}
		case bt.expectedSHA != "":
			shaHex = bt.expectedSHA
			size = bt.expectedSize
		case bt.fallbackRemoteEntry.SHA256 != "":
			shaHex = strings.ToLower(strings.TrimSpace(bt.fallbackRemoteEntry.SHA256))
			size = bt.fallbackRemoteEntry.Size
		}

		if shaHex == "" {
			cleanupStaged()
			continue
		}

		isCand := a.remoteCandidateSHA[shaHex]
		if uploadFromDisk != "" {
			if isCand || !a.remoteHasSHA[shaHex] {
				if err := s.syncLock.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
					cleanupStaged()
					return false, err
				}
				if err := s.client.putObjectFile(ctx, shaHex, uploadFromDisk, isCand); err != nil {
					cleanupStaged()
					return false, fmt.Errorf("upload webdav binary object %s (%s): %w", rel, shaHex, err)
				}
				a.remoteHasSHA[shaHex] = true
			}
			cleanupStaged()
		} else {
			if err := a.ensureRemoteObjectPresent(ctx, shaHex); err != nil {
				return false, fmt.Errorf("verify remote object for %s: %w", rel, err)
			}
		}

		prev, hadPrev := a.remoteManifest.Files[rel]
		ver := prev.Version
		if !hadPrev || !strings.EqualFold(prev.SHA256, shaHex) || prev.Size != size {
			ver++
			changed = true
		}
		nextManifest.Files[rel] = FileEntry{SHA256: shaHex, Size: size, Version: ver}
	}
	return changed, nil
}

// buildRetainedAndGCCandidates computes the pre-Import union of retained SHAs
// for this device (never shrinking before Import commits) and updates the
// mark-and-sweep gc_candidates map for nextManifest.
func (a *webdavSyncAttempt) buildRetainedAndGCCandidates(ctx context.Context, nextManifest *Manifest, nowMS int64) (bool, error) {
	s := a.sess
	e := s.e
	changed := false

	// H1 + H6 + L2: Per-device retained SHAs keyed by persistent UUIDv7 e.deviceID.
	// Before Import commits, NEVER shrink Retained[deviceID]: publish the union
	// of targetSnap SHAs, all current local SQLite managed attachment SHAs, and
	// previous remoteManifest.Retained[deviceID] so any crash/interruption
	// between manifest PUT and Import leaves the server safely over-retained.
	// After Import commits, publishRetainedFollowupManifest trims Retained[deviceID]
	// to the exact post-Import SQLite set and arms newly unreferenced SHAs in gc_candidates.
	preImportLocalRetained, err := queryPublishableRetainedAttachmentSHAs(ctx, e.DB().Reader(), s.remote.Options.IncludePrivate, manifestReferencedSHAs(a.remoteManifest))
	if err != nil {
		return false, err
	}
	deviceID, err := e.EnsureDeviceID(ctx)
	if err != nil {
		return false, fmt.Errorf("resolve sync device id: %w", err)
	}
	a.deviceID = deviceID

	retainedSet := make(map[string]struct{})
	if a.targetSnap != nil {
		for _, bundle := range a.targetSnap.Papers {
			if bundle == nil {
				continue
			}
			for _, att := range bundle.Paper.Attachments {
				if att.LinkMode == model.LinkManaged {
					if sha := strings.ToLower(strings.TrimSpace(att.SHA256)); len(sha) == 64 {
						retainedSet[sha] = struct{}{}
					}
				}
			}
		}
	}
	for _, sha := range preImportLocalRetained {
		if len(sha) == 64 {
			retainedSet[sha] = struct{}{}
		}
	}
	for _, raw := range a.remoteManifest.Retained[deviceID] {
		if sha := strings.ToLower(strings.TrimSpace(raw)); len(sha) == 64 {
			retainedSet[sha] = struct{}{}
		}
	}
	deviceRetained := make([]string, 0, len(retainedSet))
	for sha := range retainedSet {
		deviceRetained = append(deviceRetained, sha)
	}
	sort.Strings(deviceRetained)

	nextRetained := normalizeRetainedMap(a.remoteManifest.Retained)
	if nextRetained == nil {
		nextRetained = make(map[string][]string)
	}
	if len(deviceRetained) > 0 {
		nextRetained[deviceID] = deviceRetained
	} else {
		delete(nextRetained, deviceID)
	}
	if len(nextRetained) > 0 {
		nextManifest.Retained = normalizeRetainedMap(nextRetained)
	}
	if !retainedMapsEqual(normalizeRetainedMap(a.remoteManifest.Retained), nextManifest.Retained) {
		changed = true
	}

	// Mark-and-sweep GC candidate tracking serialized in the conditional manifest:
	// - Carry forward existing gc_candidates.
	// - Any SHA previously in remoteManifest.Files OR remoteManifest.Retained[*]
	//   that is no longer in nextManifest.Files U nextManifest.Retained[*] enters
	//   gc_candidates with firstSeenMs = nowMS.
	// - Any SHA in nextManifest.Files U nextManifest.Retained[*] is removed from
	//   gc_candidates in the SAME conditional manifest PUT.
	nextReferenced := make(map[string]bool, len(nextManifest.Files))
	for _, entry := range nextManifest.Files {
		if sha := strings.ToLower(strings.TrimSpace(entry.SHA256)); len(sha) == 64 {
			nextReferenced[sha] = true
		}
	}
	for _, list := range nextManifest.Retained {
		for _, sha := range list {
			if len(sha) == 64 {
				nextReferenced[sha] = true
			}
		}
	}
	nextCandidates := make(map[string]int64, len(a.remoteManifest.GCCandidates))
	for rawSHA, ts := range a.remoteManifest.GCCandidates {
		if sha := strings.ToLower(strings.TrimSpace(rawSHA)); len(sha) == 64 {
			nextCandidates[sha] = ts
		}
	}
	markIfUnreferenced := func(rawSHA string) {
		oldSHA := strings.ToLower(strings.TrimSpace(rawSHA))
		if len(oldSHA) != 64 || nextReferenced[oldSHA] {
			return
		}
		if _, exists := nextCandidates[oldSHA]; !exists {
			nextCandidates[oldSHA] = nowMS
		}
	}
	for _, entry := range a.remoteManifest.Files {
		markIfUnreferenced(entry.SHA256)
	}
	for _, list := range a.remoteManifest.Retained {
		for _, sha := range list {
			markIfUnreferenced(sha)
		}
	}
	for sha := range nextReferenced {
		delete(nextCandidates, sha)
	}
	if len(nextCandidates) > 0 {
		nextManifest.GCCandidates = nextCandidates
	}
	if !gcCandidatesEqual(a.remoteManifest.GCCandidates, nextManifest.GCCandidates) {
		changed = true
	}
	return changed, nil
}

// stageAndCommitLocalState executes Step 5: stage binary files and persist the
// materialization plan, commit SQLite state + journal atomically, reconcile
// post-Import retained SHAs, replay materialization, and advance sync cursors.
func (a *webdavSyncAttempt) stageAndCommitLocalState(ctx context.Context) error {
	if err := a.stageMaterializationFiles(); err != nil {
		return err
	}
	if err := a.commitLocalSQLiteState(ctx); err != nil {
		return err
	}
	latestRemoteManifest, followupPublished, err := a.reconcilePostImportRetained(ctx)
	if err != nil {
		return err
	}
	return a.materializeAndUpdateCursor(ctx, latestRemoteManifest, followupPublished)
}

func (a *webdavSyncAttempt) stageMaterializationFiles() error {
	s := a.sess
	e := s.e

	a.plan = armsync.MaterializationPlan{Revision: a.committedManifest.Revision}
	a.stagedManagedFiles = make(map[string]string, len(a.convStagedFiles))
	for rel, p := range a.convStagedFiles {
		a.stagedManagedFiles[rel] = p
	}
	a.plan.Copies = append(a.plan.Copies, a.convCopies...)
	a.remoteOnlyManaged = make(map[string]bool)
	savedLocalConflictSources := make(map[string]string) // sourceRel -> sha256 saved to conflict copy

	if a.mergeRes != nil {
		// Stage local renamed attachments (read from untouched libraryDir before any writes).
		for _, ac := range a.mergeRes.AttachmentCopies {
			if ac.TargetPath == "" || ac.SourceSide != "local" || ac.SourcePath == ac.TargetPath {
				continue
			}
			src, sErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), ac.SourcePath)
			if sErr != nil {
				return fmt.Errorf("invalid renamed attachment source %q: %w", ac.SourcePath, sErr)
			}
			if isPtr, pErr := armsync.FileIsLFSPointer(src); pErr == nil && !isPtr {
				targetRel, tErr := armsync.ValidateSyncRelPath(ac.TargetPath)
				if tErr != nil {
					return fmt.Errorf("invalid renamed attachment target %q: %w", ac.TargetPath, tErr)
				}
				wantSHA := strings.ToLower(strings.TrimSpace(a.committedManifest.Files[targetRel].SHA256))
				gotSHA, _, hErr := armsync.FileSHA256AndSize(src)
				if hErr == nil && (wantSHA == "" || strings.EqualFold(gotSHA, wantSHA)) {
					stagedDst, dErr := armsync.SafeJoinUnderRoot(a.revStageDir, targetRel)
					if dErr != nil {
						return fmt.Errorf("invalid staged target %q: %w", targetRel, dErr)
					}
					if err := armsync.CopyFileAtomicFsync(src, stagedDst); err != nil {
						return fmt.Errorf("stage renamed attachment %s -> %s: %w", ac.SourcePath, targetRel, err)
					}
					a.stagedManagedFiles[targetRel] = stagedDst
					savedLocalConflictSources[filepath.ToSlash(ac.SourcePath)] = strings.ToLower(gotSHA)
					a.plan.Copies = append(a.plan.Copies, armsync.MaterializationCopy{
						TargetRel:      targetRel,
						StagedRel:      targetRel,
						ExpectedSHA256: gotSHA,
						KnownOldSHA256: a.localManagedSHAs[targetRel],
					})
				}
			}
		}

		// H7: Stage any attachment in targetSnap (including peer-created G4
		// conflict copies or renames) whose SHA already matches a verified
		// local file in libraryDir so Import records state='ok' (never 'remote').
		if len(a.localVerifiedBySHA) > 0 && a.targetSnap != nil {
			for _, pid := range armsync.SortedMapKeys(a.targetSnap.Papers) {
				bundle := a.targetSnap.Papers[pid]
				if bundle == nil {
					continue
				}
				for _, att := range bundle.Paper.Attachments {
					if att.LinkMode != model.LinkManaged || strings.TrimSpace(att.Path) == "" {
						continue
					}
					targetRel, tErr := armsync.ValidateSyncRelPath(att.Path)
					if tErr != nil {
						return fmt.Errorf("invalid webdav attachment path %q: %w", att.Path, tErr)
					}
					if _, already := a.stagedManagedFiles[targetRel]; already {
						continue
					}
					wantSHA := strings.ToLower(strings.TrimSpace(att.SHA256))
					if len(wantSHA) != 64 {
						continue
					}
					dst, dErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), targetRel)
					if dErr != nil {
						return fmt.Errorf("invalid webdav attachment target %q: %w", targetRel, dErr)
					}
					if isPtr, pErr := armsync.FileIsLFSPointer(dst); pErr == nil && !isPtr {
						if diskSHA, _, hErr := armsync.FileSHA256AndSize(dst); hErr == nil && strings.EqualFold(diskSHA, wantSHA) {
							continue
						}
					}
					srcRel, ok := a.localVerifiedBySHA[wantSHA]
					if !ok || srcRel == "" {
						continue
					}
					srcFull, sErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), srcRel)
					if sErr != nil {
						continue
					}
					stagedDst, stErr := armsync.SafeJoinUnderRoot(a.revStageDir, targetRel)
					if stErr != nil {
						return fmt.Errorf("invalid webdav staged target %q: %w", targetRel, stErr)
					}
					if cErr := armsync.CopyFileAtomicFsync(srcFull, stagedDst); cErr != nil {
						return fmt.Errorf("stage locally verified webdav attachment %s -> %s: %w", srcRel, targetRel, cErr)
					}
					a.stagedManagedFiles[targetRel] = stagedDst
					if srcRel != targetRel {
						savedLocalConflictSources[srcRel] = wantSHA
					}
					a.plan.Copies = append(a.plan.Copies, armsync.MaterializationCopy{
						TargetRel:      targetRel,
						StagedRel:      targetRel,
						ExpectedSHA256: wantSHA,
						KnownOldSHA256: a.localManagedSHAs[targetRel],
					})
				}
			}
		}

		// Mark remote-only attachments on OnDemandPDF clients so Import records
		// state='remote', and record stale-collision cleanup in the durable
		// journal (which conflict-renames any unindexed or externally modified local file).
		if s.remote.Options.OnDemandPDF {
			for _, ac := range a.mergeRes.AttachmentCopies {
				if ac.TargetPath == "" || ac.SourceSide != "remote" {
					continue
				}
				targetRel, tErr := armsync.ValidateSyncRelPath(ac.TargetPath)
				if tErr != nil {
					return fmt.Errorf("invalid on-demand attachment target %q: %w", ac.TargetPath, tErr)
				}
				if _, alreadyStaged := a.stagedManagedFiles[targetRel]; alreadyStaged {
					continue
				}
				wantSHA := strings.ToLower(strings.TrimSpace(a.committedManifest.Files[targetRel].SHA256))
				dst, dErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), targetRel)
				if dErr != nil {
					return fmt.Errorf("invalid on-demand attachment target %q: %w", targetRel, dErr)
				}
				if diskSHA, _, err := armsync.FileSHA256AndSize(dst); err != nil || !strings.EqualFold(diskSHA, wantSHA) {
					a.remoteOnlyManaged[targetRel] = true
					if err == nil {
						a.plan.RemoveStaleCollisions = append(a.plan.RemoveStaleCollisions, armsync.MaterializationStaleCollision{
							Rel:                 targetRel,
							RejectIfSHA256:      wantSHA,
							ExpectedStaleSHA256: savedLocalConflictSources[targetRel],
						})
					}
				}
			}
		}
	}

	// Stage downloaded remote PDFs into revStageDir when OnDemandPDF is disabled.
	if !s.remote.Options.OnDemandPDF && len(a.stagedRemotePDFs) > 0 {
		for _, rel := range armsync.SortedMapKeys(a.committedManifest.Files) {
			if armsync.IsSyncMetaPath(rel) {
				continue
			}
			if pid := armsync.PaperIDFromRelPath(rel); pid != "" && (a.localPrivatePapers[pid] || a.opaqueRemotePrivateIDs[pid] || a.transitionedRemotePrivateIDs[pid]) {
				continue
			}
			if _, already := a.stagedManagedFiles[rel]; already {
				continue
			}
			shaHex := strings.ToLower(strings.TrimSpace(a.committedManifest.Files[rel].SHA256))
			tmpPath, ok := a.stagedRemotePDFs[shaHex]
			if !ok {
				continue
			}
			if _, vErr := armsync.ValidateSyncRelPath(rel); vErr != nil {
				return fmt.Errorf("invalid manifest attachment path %q: %w", rel, vErr)
			}
			dst, dErr := armsync.SafeJoinUnderRoot(e.LibraryDir(), rel)
			if dErr != nil {
				return fmt.Errorf("invalid webdav attachment destination %q: %w", rel, dErr)
			}
			if diskSHA, _, err := armsync.FileSHA256AndSize(dst); err == nil && strings.EqualFold(diskSHA, shaHex) {
				continue
			}
			stagedDst, sErr := armsync.SafeJoinUnderRoot(a.revStageDir, rel)
			if sErr != nil {
				return fmt.Errorf("invalid webdav staged destination %q: %w", rel, sErr)
			}
			if err := armsync.CopyFileAtomicFsync(tmpPath, stagedDst); err != nil {
				return fmt.Errorf("stage webdav attachment %s: %w", rel, err)
			}
			a.stagedManagedFiles[rel] = stagedDst
			a.plan.Copies = append(a.plan.Copies, armsync.MaterializationCopy{
				TargetRel:      rel,
				StagedRel:      rel,
				ExpectedSHA256: shaHex,
				KnownOldSHA256: a.localManagedSHAs[rel],
			})
		}
	}
	a.cleanupStaged()

	if !a.plan.IsEmpty() {
		if err := armsync.PersistPlanToStageDir(a.revStageDir, a.plan); err != nil {
			return err
		}
	}

	return e.HitWebDAVSyncPhase("after_stage_before_import")
}

// commitLocalSQLiteState executes the single SQLite commit point:
// Import (or OCC check) + sync_webdav_state + sync_webdav_base_files +
// sync_materialization_journal.
func (a *webdavSyncAttempt) commitLocalSQLiteState(ctx context.Context) error {
	s := a.sess
	e := s.e

	if a.mergeRes != nil || a.hasPostMergeMutations {
		if a.mergeRes != nil {
			s.result.Merged = true
		}
		var conflicts []armsync.SyncConflict
		if a.mergeRes != nil {
			conflicts = a.mergeRes.Conflicts
		}
		var deferPrivateStripIDs map[string]bool
		if !a.remoteChanged && len(a.opaqueRemotePrivateIDs) > 0 {
			deferPrivateStripIDs = a.opaqueRemotePrivateIDs
		}
		impRep, err := armsync.Import(ctx, e.DB().Writer(), a.targetSnap, armsync.ImportOptions{
			LibraryDir:            e.LibraryDir(),
			RemoteID:              s.remote.ID,
			IncludePrivate:        s.remote.Options.IncludePrivate,
			PruneMissing:          true,
			Conflicts:             conflicts,
			Enqueuer:              e.Enqueuer(),
			OnChunksEvicted:       e.OnChunksEvicted(),
			ExpectedPaperVersions: a.expRep.PaperVersions,
			ExpectedGlobalsSig:    a.expRep.GlobalsSig,
			DeferDiskCleanup:      true,
			DeferPrivateStripIDs:  deferPrivateStripIDs,
			StagedManagedFiles:    a.stagedManagedFiles,
			RemoteOnlyManaged:     a.remoteOnlyManaged,
			PostImportPlanTx: func(tx *sql.Tx, removedManaged []armsync.MaterializationRemoveFile, prunedPaperIDs []string, skippedPlanPapers, occSkippedPapers map[string]bool) error {
				a.plan.RemoveFiles = armsync.DedupeRemoveFiles(append(a.plan.RemoveFiles, removedManaged...))
				a.plan.RemovePaperDirs = armsync.DedupeSortedStrings(append(a.plan.RemovePaperDirs, prunedPaperIDs...))
				filteredPlan := a.plan.FilterForSkippedPapers(skippedPlanPapers)
				// Preserve previous WebDAV base state when any paper was skipped due
				// to concurrent in-app edits so the next Sync cleanly re-merges it (G3).
				if len(occSkippedPapers) == 0 {
					if err := saveWebDAVStateTx(ctx, tx, s.remote.ID, a.committedManifest, a.committedETag, a.finalFiles, s.syncStartAt); err != nil {
						return err
					}
				}
				return armsync.WriteMaterializationJournalTx(ctx, tx, s.remote.ID, a.revStageDir, filteredPlan, s.syncStartAt)
			},
		})
		if err != nil {
			if errors.Is(err, armsync.ErrRevisionConflict) && a.attempt < armsync.MaxPushRetries {
				return errWebDAVRetryAttempt
			}
			return fmt.Errorf("webdav import: %w", err)
		}
		a.journalCommitted = true
		if impRep.SkippedPapers > 0 {
			s.skippedAnyPaper = true
		}
		s.result.ImportedPapers += impRep.ImportedPapers
		s.result.ChangedPaperIDs = append(s.result.ChangedPaperIDs, impRep.ChangedPaperIDs...)
		s.result.ConflictsRecorded += impRep.ConflictsRecorded
		s.result.PurgedTombstones += len(a.purgedIDs)
		return nil
	}

	if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
		if a.expRep.GlobalsSig != "" {
			curGlobals, gErr := armsync.CaptureGlobalsFingerprint(ctx, tx)
			if gErr != nil {
				return gErr
			}
			if curGlobals != a.expRep.GlobalsSig {
				return armsync.ErrRevisionConflict
			}
		}
		skipped := make(map[string]bool)
		if a.expRep.PaperVersions != nil {
			curVersions, vErr := armsync.CapturePaperVersionSnapshot(ctx, tx)
			if vErr != nil {
				return vErr
			}
			for pid, cur := range curVersions {
				if exp, ok := a.expRep.PaperVersions[pid]; !ok || exp != cur {
					skipped[pid] = true
				}
			}
			for pid := range a.expRep.PaperVersions {
				if _, ok := curVersions[pid]; !ok {
					skipped[pid] = true
				}
			}
		}
		if len(skipped) > 0 {
			s.skippedAnyPaper = true
		} else {
			if err := saveWebDAVStateTx(ctx, tx, s.remote.ID, a.committedManifest, a.committedETag, a.finalFiles, s.syncStartAt); err != nil {
				return err
			}
		}
		filteredPlan := a.plan.FilterForSkippedPapers(skipped)
		// When OnDemandPDF was disabled and remoteRev didn't change, update
		// newly staged state='remote' attachments to state='ok' via CAS in the same tx.
		if !s.remote.Options.OnDemandPDF && len(a.stagedManagedFiles) > 0 {
			for rel, stagedPath := range a.stagedManagedFiles {
				if pid := armsync.PaperIDFromRelPath(rel); pid != "" && skipped[pid] {
					continue
				}
				info, sErr := os.Stat(stagedPath)
				if sErr != nil {
					continue
				}
				mtime := info.ModTime().UTC().UnixMilli()
				wantSHA := strings.ToLower(strings.TrimSpace(a.committedManifest.Files[rel].SHA256))
				var attID, paperID string
				if qErr := tx.QueryRowContext(ctx, `
					SELECT a.id, a.paper_id
					FROM attachments a
					JOIN papers p ON p.id = a.paper_id
					WHERE a.path = ?
					  AND a.link_mode = 'managed'
					  AND a.state = 'remote'
					  AND LOWER(TRIM(COALESCE(a.sha256, ''))) = ?
					  AND (? = 1 OR p.private = 0)
				`, rel, wantSHA, armsync.BoolToInt(s.remote.Options.IncludePrivate)).Scan(&attID, &paperID); qErr == nil {
					res, uErr := tx.ExecContext(ctx, `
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
							  AND (? = 1 OR p.private = 0)
						  )
					`, mtime, attID, paperID, rel, wantSHA, armsync.BoolToInt(s.remote.Options.IncludePrivate))
					if uErr != nil {
						return uErr
					}
					if n, rErr := res.RowsAffected(); rErr != nil {
						return rErr
					} else if n > 0 && e.Enqueuer() != nil {
						if eErr := e.Enqueuer().EnqueueAttachment(ctx, tx, paperID, attID); eErr != nil {
							return eErr
						}
					}
				}
			}
		}
		return armsync.WriteMaterializationJournalTx(ctx, tx, s.remote.ID, a.revStageDir, filteredPlan, s.syncStartAt)
	}); err != nil {
		if errors.Is(err, armsync.ErrRevisionConflict) && a.attempt < armsync.MaxPushRetries {
			return errWebDAVRetryAttempt
		}
		return fmt.Errorf("commit webdav sync state: %w", err)
	}
	a.journalCommitted = true
	return nil
}

// reconcilePostImportRetained reconciles Retained[deviceID] in the remote
// manifest to the exact post-Import SQLite attachment set before releasing the
// sync lock (J4 + L2).
func (a *webdavSyncAttempt) reconcilePostImportRetained(ctx context.Context) (Manifest, bool, error) {
	s := a.sess
	e := s.e

	actualRetained, rErr := queryPublishableRetainedAttachmentSHAs(ctx, e.DB().Reader(), s.remote.Options.IncludePrivate, manifestReferencedSHAs(a.committedManifest))
	if rErr != nil {
		return Manifest{}, false, rErr
	}
	followupPublished := false
	latestRemoteManifest := a.committedManifest
	if !retainedSetsEqual(a.committedManifest.Retained[a.deviceID], actualRetained) {
		updatedManifest, updatedETag, didPut, uErr := e.publishRetainedFollowupManifest(
			ctx, s.client, s.syncLock, a.deviceID, actualRetained, a.committedManifest, a.committedETag,
		)
		if uErr != nil {
			return Manifest{}, false, fmt.Errorf("reconcile post-import webdav retained shas: %w", uErr)
		}
		latestRemoteManifest = updatedManifest
		if didPut {
			s.result.Pushed = true
		}
		// M1: Advance committedManifest/committedETag/last_sync_rev ONLY when
		// updatedManifest is the exact manifest we imported (same Revision) or
		// was PUT directly on top of it (didPut && PrevRevision == committed.Revision).
		// On a 412 retry against a peer's unimported manifest (either re-based PUT
		// or already-equal early return), keep committedManifest at the imported
		// revision so the next Sync sees remoteChanged == true and 3-way merges.
		if updatedManifest.Revision == a.committedManifest.Revision ||
			(didPut && updatedManifest.PrevRevision == a.committedManifest.Revision) {
			if didPut && updatedManifest.Revision != a.committedManifest.Revision {
				followupPublished = true
			}
			a.committedManifest = updatedManifest
			a.committedETag = updatedETag
		}
	}
	return latestRemoteManifest, followupPublished, nil
}

// materializeAndUpdateCursor replays the committed materialization journal,
// advances remotes.last_sync_at/last_sync_rev and follow-up state, and records
// the final attempt summary on the session result.
func (a *webdavSyncAttempt) materializeAndUpdateCursor(ctx context.Context, latestRemoteManifest Manifest, followupPublished bool) error {
	s := a.sess
	e := s.e

	if err := e.HitWebDAVSyncPhase("after_import_before_materialize"); err != nil {
		return err
	}

	// Replay the complete materialization journal AFTER the SQLite commit point
	// (idempotently replayed on startup if interrupted here).
	if err := e.ReplayJournal(ctx, s.remote.ID); err != nil {
		return fmt.Errorf("materialize webdav files: %w", err)
	}

	// H3 + L2: Set remotes.last_sync_at and last_sync_rev ONLY AFTER
	// materialization completes (and align sync_webdav_state if the
	// post-Import Retained trim published a follow-up manifest revision).
	if !s.skippedAnyPaper {
		var followupBytes []byte
		if followupPublished {
			var err error
			followupBytes, err = armsync.MarshalDeterministicJSON(a.committedManifest)
			if err != nil {
				return fmt.Errorf("marshal follow-up webdav state: %w", err)
			}
		}
		if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE remotes SET last_sync_at = ?, last_sync_rev = ? WHERE id = ?
			`, s.syncStartAt, armsync.NullIfEmpty(a.committedManifest.Revision), s.remote.ID); err != nil {
				return err
			}
			if followupPublished {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sync_webdav_state SET manifest_json = ?, etag = ?, updated_at = ? WHERE remote_id = ?
				`, string(followupBytes), a.committedETag, s.syncStartAt, s.remote.ID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("update webdav remote sync cursor: %w", err)
		}
	}

	if err := e.HitWebDAVSyncPhase("after_import_before_cache_write"); err != nil {
		return err
	}
	if err := e.HitWebDAVSyncPhase("after_cache_write_before_gc"); err != nil {
		return err
	}

	s.finalCommittedManifest = latestRemoteManifest
	s.result.Revision = a.committedManifest.Revision
	s.result.FileCount = len(a.committedManifest.Files)
	s.result.NearFileLimit = s.result.FileCount >= armsync.NearFileLimitThreshold
	return nil
}
