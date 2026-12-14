package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/platform/pathutil"
)

// isReportedMissing reports whether a manifest entry records a file that was
// absent when the backup ran: nothing was copied and the status says missing.
func isReportedMissing(bf BackupFile) bool {
	return !bf.Copied && bf.Status == "missing"
}

// verifyChangedEntry checks a "changed" manifest entry: the copied bytes must
// match the hash recorded when they were copied, so tampering after the backup
// is still refused.
func verifyChangedEntry(backupRoot *os.Root, bf BackupFile) error {
	if !bf.Copied || bf.BackupPath == "" || bf.ActualSHA256 == "" {
		return fmt.Errorf("changed attachment %s must record the copied file and its hash", bf.AttachmentID)
	}
	rel, err := safeRelPath(bf.BackupPath)
	if err != nil {
		return fmt.Errorf("invalid backup path for %s: %w", bf.AttachmentID, err)
	}
	if err := pathutil.VerifyFileInRoot(backupRoot, rel, bf.ActualSHA256, bf.ActualSize); err != nil {
		return fmt.Errorf("verify backup file %s (%s): %w", bf.AttachmentID, rel, err)
	}
	return nil
}

// restoreWant returns the hash and size a copied backup file must match: the
// copied bytes' own hash for a changed entry, the indexed hash otherwise.
func restoreWant(f BackupFile) (string, int64) {
	if f.Status == "changed" {
		return f.ActualSHA256, f.ActualSize
	}
	return f.ExpectedSHA256, f.ExpectedSize
}

func verifyLinkedAttachmentOnDisk(origPath, expectedSHA string, expectedSize int64) string {
	st, err := os.Stat(origPath)
	if err != nil || st.IsDir() || !st.Mode().IsRegular() {
		return "missing"
	}
	sha, size, err := fileSHA256AndSize(origPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "missing"
		}
		return "changed"
	}
	if expectedSHA != "" && strings.EqualFold(sha, expectedSHA) && (expectedSize < 0 || size == expectedSize) {
		return "ok"
	}
	return "changed"
}

func verifySnapshotIntegrity(ctx context.Context, snapPath string) ([]string, error) {
	snapDB, err := sql.Open("sqlite", buildDSN(snapPath, dsnModeReadOnlyImmutable))
	if err != nil {
		return nil, err
	}
	defer snapDB.Close()

	var issues []string

	intRows, err := snapDB.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return nil, fmt.Errorf("pragma integrity_check: %w", err)
	}
	var intMsgs []string
	for intRows.Next() {
		var msg string
		if err := intRows.Scan(&msg); err != nil {
			_ = intRows.Close()
			return nil, fmt.Errorf("scan integrity_check: %w", err)
		}
		intMsgs = append(intMsgs, msg)
	}
	if err := intRows.Err(); err != nil {
		_ = intRows.Close()
		return nil, err
	}
	_ = intRows.Close()
	if len(intMsgs) != 1 || !strings.EqualFold(intMsgs[0], "ok") {
		for _, m := range intMsgs {
			issues = append(issues, "integrity_check: "+m)
			if len(issues) >= 20 {
				break
			}
		}
	}

	fkRows, err := snapDB.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	fkCount := 0
	for fkRows.Next() {
		var table, parent string
		var rowid, fkid int64
		if err := fkRows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			_ = fkRows.Close()
			return nil, fmt.Errorf("scan foreign_key_check: %w", err)
		}
		fkCount++
		if len(issues) < 20 {
			issues = append(issues, fmt.Sprintf("foreign_key_check: %s rowid=%d references missing %s (fk=%d)", table, rowid, parent, fkid))
		}
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return nil, err
	}
	_ = fkRows.Close()
	if fkCount > 20 {
		issues = append(issues, fmt.Sprintf("foreign_key_check: %d total violations", fkCount))
	}

	// Check existing tables for business invariants.
	tblRows, err := snapDB.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return nil, fmt.Errorf("list snapshot tables: %w", err)
	}
	tables := make(map[string]bool)
	for tblRows.Next() {
		var name string
		if err := tblRows.Scan(&name); err != nil {
			_ = tblRows.Close()
			return nil, err
		}
		tables[name] = true
	}
	if err := tblRows.Err(); err != nil {
		_ = tblRows.Close()
		return nil, err
	}
	_ = tblRows.Close()

	if tables["collections"] {
		cRows, err := snapDB.QueryContext(ctx, "SELECT id, parent_id FROM collections")
		if err != nil {
			return nil, fmt.Errorf("check collections hierarchy: %w", err)
		}
		parents := make(map[string]string)
		for cRows.Next() {
			var id string
			var pid sql.NullString
			if err := cRows.Scan(&id, &pid); err != nil {
				_ = cRows.Close()
				return nil, err
			}
			if pid.Valid {
				parents[id] = pid.String
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return nil, err
		}
		_ = cRows.Close()

		const (
			colUnvisited uint8 = 0
			colVisiting  uint8 = 1
			colDone      uint8 = 2
		)
		colState := make(map[string]uint8, len(parents))
		for id := range parents {
			if colState[id] == colDone {
				continue
			}
			var trail []string
			cur := id
			for {
				if colState[cur] == colDone {
					break
				}
				if colState[cur] == colVisiting {
					if len(issues) < 20 {
						issues = append(issues, fmt.Sprintf("invariant: collection cycle involving %q", cur))
					}
					break
				}
				colState[cur] = colVisiting
				trail = append(trail, cur)
				p, ok := parents[cur]
				if !ok || p == "" {
					break
				}
				cur = p
			}
			for _, node := range trail {
				colState[node] = colDone
			}
			if len(issues) >= 20 {
				break
			}
		}
	}

	if tables["attachments"] {
		aRows, err := snapDB.QueryContext(ctx, "SELECT id, link_mode, path, content_type, sha256, size, state FROM attachments")
		if err != nil {
			return nil, fmt.Errorf("check attachment invariants: %w", err)
		}
		for aRows.Next() {
			var id, linkMode, attPath, ct, sha, state string
			var size int64
			if err := aRows.Scan(&id, &linkMode, &attPath, &ct, &sha, &size, &state); err != nil {
				_ = aRows.Close()
				return nil, err
			}
			if size < 0 {
				issues = append(issues, fmt.Sprintf("invariant: attachment %q has negative size %d", id, size))
			}
			if strings.TrimSpace(attPath) == "" {
				issues = append(issues, fmt.Sprintf("invariant: attachment %q has empty path", id))
			} else if linkMode == "managed" {
				if _, pErr := safeRelPath(attPath); pErr != nil {
					issues = append(issues, fmt.Sprintf("invariant: attachment %q has invalid managed path %q: %v", id, attPath, pErr))
				}
			}
			if strings.TrimSpace(ct) == "" {
				issues = append(issues, fmt.Sprintf("invariant: attachment %q has empty content_type", id))
			}
			if state != "remote" && strings.TrimSpace(sha) == "" {
				issues = append(issues, fmt.Sprintf("invariant: attachment %q has empty sha256", id))
			}
			if len(issues) >= 20 {
				break
			}
		}
		if err := aRows.Err(); err != nil {
			_ = aRows.Close()
			return nil, err
		}
		_ = aRows.Close()
	}

	return issues, nil
}

func loadOrResetRestoreJournal(dataRoot *os.Root, absLibDir string, manifest *Manifest) (*restoreJournal, error) {
	logRel := path.Join(restoreStagingDirName, restoreJournalLogName)
	legacyRel := path.Join(restoreStagingDirName, restoreJournalFileName)
	targetLib := canonicalDirPath(absLibDir)

	// Try loading the append-only JSONL journal first.
	if raw, err := dataRoot.ReadFile(filepath.FromSlash(logRel)); err == nil {
		j, valid, needsRewrite := parseRestoreJournalLog(raw, targetLib, manifest)
		if valid {
			j.dataRoot = dataRoot
			j.logRel = logRel
			if needsRewrite {
				if err := j.rewriteClean(); err != nil {
					return nil, err
				}
			}
			return j, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Legacy journal.json fallback: only reuse if bound to the same target library.
	if raw, err := dataRoot.ReadFile(filepath.FromSlash(legacyRel)); err == nil {
		var legacy restoreJournal
		if uErr := json.Unmarshal(raw, &legacy); uErr == nil &&
			legacy.BackupDBSHA256 == manifest.Database.SHA256 &&
			legacy.BackupCreated == manifest.CreatedAt &&
			legacy.TargetLibraryDir != "" {
			if same, sErr := SameDirectory(legacy.TargetLibraryDir, absLibDir); sErr == nil && same {
				if legacy.Entries == nil {
					legacy.Entries = make(map[string]restoreJournalEntry)
				}
				legacy.TargetLibraryDir = targetLib
				legacy.dataRoot = dataRoot
				legacy.logRel = logRel
				if err := legacy.rewriteClean(); err != nil {
					return nil, err
				}
				_ = dataRoot.Remove(filepath.FromSlash(legacyRel))
				return &legacy, nil
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Stale or mismatched staging state (different backup or different target library): reset staging.
	_ = dataRoot.Remove(filepath.FromSlash(path.Join(restoreStagingDirName, dbFileName)))
	_ = dataRoot.Remove(filepath.FromSlash(logRel))
	_ = dataRoot.Remove(filepath.FromSlash(legacyRel))

	j := &restoreJournal{
		BackupDBSHA256:   manifest.Database.SHA256,
		BackupCreated:    manifest.CreatedAt,
		TargetLibraryDir: targetLib,
		Entries:          make(map[string]restoreJournalEntry),
		dataRoot:         dataRoot,
		logRel:           logRel,
	}
	if err := j.rewriteClean(); err != nil {
		return nil, err
	}
	return j, nil
}

func parseRestoreJournalLog(raw []byte, targetLib string, manifest *Manifest) (j *restoreJournal, valid bool, needsRewrite bool) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var parsed *restoreJournal
	lineIdx := 0
	for sc.Scan() {
		lineIdx++
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec restoreJournalRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			// Tolerate a truncated trailing line after an abrupt crash; rewrite clean on resume.
			if parsed != nil {
				return parsed, true, true
			}
			return nil, false, false
		}
		if parsed == nil {
			if rec.Type != "header" ||
				rec.BackupDBSHA256 != manifest.Database.SHA256 ||
				rec.BackupCreated != manifest.CreatedAt ||
				rec.TargetLibraryDir == "" {
				return nil, false, false
			}
			same, sErr := SameDirectory(rec.TargetLibraryDir, targetLib)
			if sErr != nil || !same {
				return nil, false, false
			}
			parsed = &restoreJournal{
				BackupDBSHA256:   rec.BackupDBSHA256,
				BackupCreated:    rec.BackupCreated,
				TargetLibraryDir: targetLib,
				Entries:          make(map[string]restoreJournalEntry),
			}
			continue
		}
		if rec.Type == "entry" && rec.AttachmentID != "" {
			parsed.Entries[rec.AttachmentID] = restoreJournalEntry{
				LinkMode:       rec.LinkMode,
				Path:           rec.Path,
				State:          rec.State,
				Copied:         rec.Copied,
				PublishPending: rec.PublishPending,
				PublishFile:    rec.PublishFile,
			}
		}
	}
	if sc.Err() != nil {
		return nil, false, false
	}
	if parsed == nil {
		return nil, false, false
	}
	return parsed, true, false
}

func (j *restoreJournal) rewriteClean() error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(restoreJournalRecord{
		Type:             "header",
		BackupDBSHA256:   j.BackupDBSHA256,
		BackupCreated:    j.BackupCreated,
		TargetLibraryDir: j.TargetLibraryDir,
	}); err != nil {
		return err
	}
	for id, e := range j.Entries {
		if err := enc.Encode(restoreJournalRecord{
			Type:           "entry",
			AttachmentID:   id,
			LinkMode:       e.LinkMode,
			Path:           e.Path,
			State:          e.State,
			Copied:         e.Copied,
			PublishPending: e.PublishPending,
			PublishFile:    e.PublishFile,
		}); err != nil {
			return err
		}
	}
	data := buf.Bytes()
	if err := writeFileAtomicallyInRoot(j.dataRoot, j.logRel, data, 0o644); err != nil {
		return err
	}
	if restoreJournalWriteObserver != nil {
		restoreJournalWriteObserver(len(data))
	}
	return nil
}

func (j *restoreJournal) recordEntry(id string, e restoreJournalEntry, syncNow bool) error {
	j.Entries[id] = e
	j.pending = append(j.pending, restoreJournalRecord{
		Type:           "entry",
		AttachmentID:   id,
		LinkMode:       e.LinkMode,
		Path:           e.Path,
		State:          e.State,
		Copied:         e.Copied,
		PublishPending: e.PublishPending,
		PublishFile:    e.PublishFile,
	})
	if syncNow || len(j.pending) >= restoreJournalBatch {
		return j.flush()
	}
	return nil
}

func resolveInterruptedPublish(
	journal *restoreJournal,
	attID string,
	entry restoreJournalEntry,
	linkMode string,
	libRoot *os.Root,
	relPath string,
	backupRoot *os.Root,
	backupRel string,
	expectedSHA string,
	expectedSize int64,
) (bool, error) {
	if _, _, reused, checkErr := checkExistingRegularFileInRoot(libRoot, relPath, expectedSHA, expectedSize); checkErr == nil && reused {
		if err := journal.recordEntry(attID, restoreJournalEntry{
			LinkMode:       linkMode,
			Path:           relPath,
			State:          "ok",
			Copied:         true,
			PublishPending: false,
		}, false); err != nil {
			return false, fmt.Errorf("persist restore journal: %w", err)
		}
		return true, nil
	} else if errors.Is(checkErr, ErrAttachmentConflict) && entry.PublishFile != nil {
		if _, rmErr := VerifyAndRemoveClaimedPartialInRoot(libRoot, relPath, *entry.PublishFile, backupRoot, backupRel, expectedSize); rmErr != nil {
			return false, fmt.Errorf("verify interrupted publish artifact %q: %w", relPath, rmErr)
		}
	}
	return false, nil
}

func (j *restoreJournal) flush() error {
	if j == nil || len(j.pending) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, rec := range j.pending {
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	data := buf.Bytes()
	f, err := j.dataRoot.OpenFile(filepath.FromSlash(j.logRel), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if restoreJournalWriteObserver != nil {
		restoreJournalWriteObserver(len(data))
	}
	j.pending = j.pending[:0]
	return nil
}

func stageRestoreDatabase(backupRoot *os.Root, dbRel string, dataRoot *os.Root, stagedDBRel string, dbMeta BackupDatabase) error {
	for _, sidecar := range []string{stagedDBRel + "-journal", stagedDBRel + "-wal", stagedDBRel + "-shm"} {
		_ = dataRoot.Remove(filepath.FromSlash(sidecar))
	}
	if _, _, reused, err := checkExistingRegularFileInRoot(dataRoot, stagedDBRel, dbMeta.SHA256, dbMeta.Size); err == nil && reused {
		return nil
	}
	_ = dataRoot.Remove(filepath.FromSlash(stagedDBRel))
	_, _, err := copyBetweenRootsVerified(backupRoot, dbRel, dataRoot, stagedDBRel, dbMeta.SHA256, dbMeta.Size)
	return err
}

func loadAndVerifyManifest(ctx context.Context, absBackup string, backupRoot *os.Root, migrationsFS fs.FS) (*Manifest, error) {
	raw, err := backupRoot.ReadFile(manifestFileName)
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if manifest.FormatVersion != manifestFormatVersion {
		return nil, fmt.Errorf("unsupported backup format version %d", manifest.FormatVersion)
	}

	plan, err := loadMigrations(migrationsFS)
	if err != nil {
		return nil, fmt.Errorf("load schema for fingerprint check: %w", err)
	}
	targetVer := plan.targetVersion()
	targetFP := plan.targetFingerprint()
	if manifest.SchemaFingerprint == "" {
		return nil, fmt.Errorf("%w: backup manifest has no schema_fingerprint (expected %s)", ErrSchemaMismatch, targetFP)
	}
	if manifest.SchemaVersion > targetVer {
		return nil, fmt.Errorf(
			"%w: backup schema_version %d is newer than supported version %d; upgrade armari to restore it",
			ErrSchemaMismatch, manifest.SchemaVersion, targetVer,
		)
	}
	if manifest.SchemaVersion >= 1 {
		wantAtVer, _ := plan.fingerprintForVersion(manifest.SchemaVersion)
		if manifest.SchemaFingerprint != wantAtVer {
			return nil, fmt.Errorf(
				"%w: backup schema_fingerprint %s does not match expected %s (version %d)",
				ErrSchemaMismatch, manifest.SchemaFingerprint, wantAtVer, manifest.SchemaVersion,
			)
		}
	} else if manifest.SchemaFingerprint != targetFP {
		return nil, fmt.Errorf(
			"%w: backup schema_fingerprint %s does not match expected %s",
			ErrSchemaMismatch, manifest.SchemaFingerprint, targetFP,
		)
	}

	// Missing files are reported by Backup and do not block a restore; real
	// corruption does.
	if !manifest.Verification.OK || manifest.Verification.Mismatch > 0 || manifest.Verification.Errors > 0 {
		return nil, fmt.Errorf(
			"backup manifest verification failed (mismatch=%d errors=%d)",
			manifest.Verification.Mismatch, manifest.Verification.Errors,
		)
	}

	dbRel, err := safeRelPath(manifest.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest database path %q: %w", manifest.Database.Path, err)
	}
	if err := pathutil.VerifyFileInRoot(backupRoot, dbRel, manifest.Database.SHA256, manifest.Database.Size); err != nil {
		return nil, fmt.Errorf("verify backup database: %w", err)
	}

	snapPath := filepath.Join(absBackup, filepath.FromSlash(dbRel))
	snapSchemaVer, snapFP, snapAttachments, err := readSnapshotMetadata(ctx, snapPath)
	if err != nil {
		return nil, fmt.Errorf("read backup snapshot metadata: %w", err)
	}
	if snapFP == "" {
		return nil, fmt.Errorf("%w: backup snapshot has no schema_fingerprint (expected %s)", ErrSchemaMismatch, targetFP)
	}
	if snapSchemaVer > targetVer {
		return nil, fmt.Errorf(
			"%w: backup snapshot schema_version %d is newer than supported version %d; upgrade armari to restore it",
			ErrSchemaMismatch, snapSchemaVer, targetVer,
		)
	}
	wantSnapFP, ok := plan.fingerprintForVersion(snapSchemaVer)
	if !ok || snapFP != wantSnapFP {
		return nil, fmt.Errorf(
			"%w: backup snapshot schema_fingerprint %s (version %d) does not match expected %s",
			ErrSchemaMismatch, snapFP, snapSchemaVer, targetFP,
		)
	}
	if snapFP != manifest.SchemaFingerprint {
		return nil, fmt.Errorf(
			"%w: manifest schema_fingerprint %s does not match snapshot schema_fingerprint %s",
			ErrSchemaMismatch, manifest.SchemaFingerprint, snapFP,
		)
	}
	if manifest.SchemaVersion != 0 && snapSchemaVer != 0 && snapSchemaVer != manifest.SchemaVersion {
		return nil, fmt.Errorf(
			"manifest schema_version %d does not match snapshot schema_version %d",
			manifest.SchemaVersion, snapSchemaVer,
		)
	}

	diagIssues, err := verifySnapshotIntegrity(ctx, snapPath)
	if err != nil {
		return nil, fmt.Errorf("verify backup snapshot integrity: %w", err)
	}
	if len(diagIssues) > 0 {
		return nil, fmt.Errorf("backup snapshot failed integrity/foreign-key check: %s", strings.Join(diagIssues, "; "))
	}

	manifestByID := make(map[string]BackupFile, len(manifest.Files))
	for _, f := range manifest.Files {
		if f.AttachmentID == "" {
			return nil, errors.New("manifest contains attachment entry with empty attachment_id")
		}
		if _, dup := manifestByID[f.AttachmentID]; dup {
			return nil, fmt.Errorf("manifest contains duplicate attachment_id %q", f.AttachmentID)
		}
		manifestByID[f.AttachmentID] = f
	}
	if len(manifestByID) != len(snapAttachments) {
		return nil, fmt.Errorf(
			"manifest attachment count %d does not match snapshot attachment count %d",
			len(manifestByID), len(snapAttachments),
		)
	}

	var verifiedCount, recordedOnlyCount, missingCount, changedCount int
	for _, att := range snapAttachments {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bf, ok := manifestByID[att.id]
		if !ok {
			return nil, fmt.Errorf("snapshot attachment %q missing from manifest", att.id)
		}
		if bf.PaperID != att.paperID {
			return nil, fmt.Errorf("attachment %s paper_id mismatch: manifest=%q snapshot=%q", att.id, bf.PaperID, att.paperID)
		}
		if bf.LinkMode != att.linkMode {
			return nil, fmt.Errorf("attachment %s link_mode mismatch: manifest=%q snapshot=%q", att.id, bf.LinkMode, att.linkMode)
		}
		if bf.OriginalPath != att.path {
			return nil, fmt.Errorf("attachment %s path mismatch: manifest=%q snapshot=%q", att.id, bf.OriginalPath, att.path)
		}
		if !strings.EqualFold(bf.ExpectedSHA256, att.sha256) {
			return nil, fmt.Errorf("attachment %s sha256 mismatch: manifest=%q snapshot=%q", att.id, bf.ExpectedSHA256, att.sha256)
		}
		if bf.ExpectedSize != att.size {
			return nil, fmt.Errorf("attachment %s size mismatch: manifest=%d snapshot=%d", att.id, bf.ExpectedSize, att.size)
		}

		switch {
		case att.state == "remote":
			if bf.Copied || bf.Status != "skipped_remote" || bf.BackupPath != "" {
				return nil, fmt.Errorf("remote attachment %s has invalid manifest entry (copied=%v status=%q)", att.id, bf.Copied, bf.Status)
			}
			recordedOnlyCount++

		case att.linkMode == "managed" && isReportedMissing(bf):
			missingCount++

		case att.linkMode == "managed" && bf.Status == "changed":
			if err := verifyChangedEntry(backupRoot, bf); err != nil {
				return nil, err
			}
			changedCount++

		case att.linkMode == "managed":
			if !bf.Copied || bf.Status != "ok" || bf.BackupPath == "" {
				return nil, fmt.Errorf("managed attachment %s must be copied and verified (copied=%v status=%q)", att.id, bf.Copied, bf.Status)
			}
			if _, err := safeRelPath(att.path); err != nil {
				return nil, fmt.Errorf("invalid managed attachment path %q: %w", att.path, err)
			}
			backupRel, err := safeRelPath(bf.BackupPath)
			if err != nil {
				return nil, fmt.Errorf("invalid backup path for %s: %w", att.id, err)
			}
			if err := pathutil.VerifyFileInRoot(backupRoot, backupRel, att.sha256, att.size); err != nil {
				return nil, fmt.Errorf("verify backup file %s (%s): %w", att.id, backupRel, err)
			}
			verifiedCount++

		case att.linkMode == "linked" && manifest.IncludeLinked && isReportedMissing(bf):
			missingCount++

		case att.linkMode == "linked" && manifest.IncludeLinked && bf.Status == "changed":
			if err := validatePathComponent(att.id); err != nil {
				return nil, fmt.Errorf("invalid linked attachment id %q: %w", att.id, err)
			}
			if err := validatePathComponent(att.paperID); err != nil {
				return nil, fmt.Errorf("invalid linked paper id %q: %w", att.paperID, err)
			}
			if err := verifyChangedEntry(backupRoot, bf); err != nil {
				return nil, err
			}
			changedCount++

		case att.linkMode == "linked":
			if manifest.IncludeLinked {
				if !bf.Copied || bf.Status != "ok" || bf.BackupPath == "" {
					return nil, fmt.Errorf("included linked attachment %s must be copied and verified (copied=%v status=%q)", att.id, bf.Copied, bf.Status)
				}
				if err := validatePathComponent(att.id); err != nil {
					return nil, fmt.Errorf("invalid linked attachment id %q: %w", att.id, err)
				}
				if err := validatePathComponent(att.paperID); err != nil {
					return nil, fmt.Errorf("invalid linked paper id %q: %w", att.paperID, err)
				}
				backupRel, err := safeRelPath(bf.BackupPath)
				if err != nil {
					return nil, fmt.Errorf("invalid backup path for %s: %w", att.id, err)
				}
				if err := pathutil.VerifyFileInRoot(backupRoot, backupRel, att.sha256, att.size); err != nil {
					return nil, fmt.Errorf("verify backup file %s (%s): %w", att.id, backupRel, err)
				}
				verifiedCount++
			} else {
				if bf.Copied || bf.Status != "recorded_only" || bf.BackupPath != "" {
					return nil, fmt.Errorf("recorded-only linked attachment %s has invalid manifest entry (copied=%v status=%q)", att.id, bf.Copied, bf.Status)
				}
				recordedOnlyCount++
			}

		default:
			return nil, fmt.Errorf("attachment %s has unsupported link_mode %q", att.id, att.linkMode)
		}
	}

	if manifest.Verification.Total != len(snapAttachments) ||
		manifest.Verification.Verified != verifiedCount ||
		manifest.Verification.RecordedOnly != recordedOnlyCount ||
		manifest.Verification.Missing != missingCount ||
		manifest.Verification.Changed != changedCount {
		return nil, fmt.Errorf(
			"manifest verification summary mismatch (got total=%d verified=%d recorded_only=%d missing=%d changed=%d, want total=%d verified=%d recorded_only=%d missing=%d changed=%d)",
			manifest.Verification.Total, manifest.Verification.Verified, manifest.Verification.RecordedOnly, manifest.Verification.Missing, manifest.Verification.Changed,
			len(snapAttachments), verifiedCount, recordedOnlyCount, missingCount, changedCount,
		)
	}
	return &manifest, nil
}
