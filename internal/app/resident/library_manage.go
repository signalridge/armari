package resident

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// hostLibraryManager adapts a Host to ops.LibraryManager so library.rename and
// library.delete coordinate host memory state, desktop switching, device.db,
// and optional file purging safely.
type hostLibraryManager struct{ h *Host }

func (m hostLibraryManager) RenameLibrary(ctx context.Context, selector, newName string, dryRun bool) (ops.LibraryRenameResult, error) {
	return m.h.RenameLibrary(ctx, selector, newName, dryRun)
}

func (m hostLibraryManager) DeleteLibrary(ctx context.Context, selector string, opts ops.LibraryDeleteOptions) (ops.LibraryDeleteResult, error) {
	return m.h.DeleteLibrary(ctx, selector, opts)
}

func (h *Host) isDeleting(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.deleting[id]
	return ok
}

// findBindingExactIDFirst resolves selector by exact binding ID first, then by
// exact unique name, so a library named after another binding's ID can never
// hijack resolution.
func findBindingExactIDFirst(bindings []device.LibraryBinding, sel string) (device.LibraryBinding, bool) {
	for _, b := range bindings {
		if b.ID == sel {
			return b, true
		}
	}
	for _, b := range bindings {
		if b.Name == sel {
			return b, true
		}
	}
	return device.LibraryBinding{}, false
}

// RenameLibrary renames a bound library identified by binding ID or name
// without moving any files on disk. When dryRun is true, all validation and
// conflict checks run without mutating device.db or host state.
func (h *Host) RenameLibrary(ctx context.Context, selector, newName string, dryRun bool) (ops.LibraryRenameResult, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeInvalidArgument, "library is required").
			WithCommitState(errs.CommitNotCommitted)
	}
	rawName := strings.TrimSpace(newName)
	if rawName == "" {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeInvalidArgument, "name is required").
			WithCommitState(errs.CommitNotCommitted)
	}
	validName, err := ValidateLibraryName(rawName)
	if err != nil {
		if coded, ok := errs.As(err); ok {
			return ops.LibraryRenameResult{}, coded.WithCommitState(errs.CommitNotCommitted)
		}
		return ops.LibraryRenameResult{}, errs.Wrap(errs.CodeInvalidArgument, err.Error(), err).
			WithCommitState(errs.CommitNotCommitted)
	}

	h.manageMu.Lock()
	defer h.manageMu.Unlock()

	dev := h.DeviceStore()
	if dev == nil {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeUnavailable, "device store is not initialized").
			WithCommitState(errs.CommitNotCommitted)
	}
	bindings, err := dev.ListLibraries(ctx)
	if err != nil {
		return ops.LibraryRenameResult{}, errs.Wrap(errs.CodeUnavailable, "list bound libraries", err).
			WithCommitState(errs.CommitNotCommitted)
	}
	target, found := findBindingExactIDFirst(bindings, sel)
	if !found {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not found", sel)).
			WithCommitState(errs.CommitNotCommitted)
	}
	if h.isDeleting(target.ID) {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeConflict, fmt.Sprintf("library %q is being deleted", target.Name)).
			WithCommitState(errs.CommitNotCommitted)
	}
	for _, b := range bindings {
		if b.ID == target.ID {
			continue
		}
		if b.Name == validName || b.ID == validName || (b.LibraryUUID != "" && b.LibraryUUID == validName) {
			return ops.LibraryRenameResult{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("library %q already exists", validName)).
				WithCommitState(errs.CommitNotCommitted)
		}
		// Mirror library_init.go: do not create a second "default" binding next
		// to another library whose database already sits in the data directory.
		if validName == DefaultLibraryName && sameDir(filepath.Dir(b.DBPath), h.dataDir) {
			return ops.LibraryRenameResult{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("default library already exists as %q", b.Name)).
				WithCommitState(errs.CommitNotCommitted)
		}
	}
	if dryRun {
		return ops.LibraryRenameResult{
			ID:           target.ID,
			PreviousName: target.Name,
			Name:         validName,
		}, nil
	}

	prevName := target.Name
	updated, err := dev.RenameLibrary(ctx, target.ID, validName)
	if err != nil {
		if errors.Is(err, device.ErrAlreadyExists) {
			return ops.LibraryRenameResult{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("library %q already exists", validName)).
				WithCommitState(errs.CommitNotCommitted)
		}
		if errors.Is(err, device.ErrNotFound) {
			return ops.LibraryRenameResult{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not found", sel)).
				WithCommitState(errs.CommitNotCommitted)
		}
		return ops.LibraryRenameResult{}, errs.Wrap(errs.CodeInternal, "rename library binding", err)
	}

	libs, lerr := dev.ListLibraries(ctx)
	h.mu.Lock()
	if lib, ok := h.byID[target.ID]; ok && lib != nil {
		lib.Name = updated.Name
	}
	if sk, ok := h.skipped[target.ID]; ok {
		sk.Name = updated.Name
		h.skipped[target.ID] = sk
	}
	if _, ok := h.upgrading[target.ID]; ok {
		h.upgrading[target.ID] = updated.Name
	}
	if lerr == nil {
		h.recomputeDefaultLocked(libs)
	}
	onChanged := h.opts.OnLibraryOpened
	h.mu.Unlock()

	if onChanged != nil {
		onChanged()
	}
	return ops.LibraryRenameResult{
		ID:           updated.ID,
		PreviousName: prevName,
		Name:         updated.Name,
	}, nil
}

// DeleteLibrary unbinds a library from device.db, shuts down its live container
// and scheduler, and optionally removes its SQLite database files and managed
// attachments from disk. Refuses to delete the last usable library on the device.
func (h *Host) DeleteLibrary(ctx context.Context, selector string, opts ops.LibraryDeleteOptions) (ops.LibraryDeleteResult, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeInvalidArgument, "library is required").
			WithCommitState(errs.CommitNotCommitted)
	}

	h.manageMu.Lock()
	defer h.manageMu.Unlock()

	dev := h.DeviceStore()
	if dev == nil {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeUnavailable, "device store is not initialized").
			WithCommitState(errs.CommitNotCommitted)
	}
	bindings, err := dev.ListLibraries(ctx)
	if err != nil {
		return ops.LibraryDeleteResult{}, errs.Wrap(errs.CodeUnavailable, "list bound libraries", err).
			WithCommitState(errs.CommitNotCommitted)
	}
	target, found := findBindingExactIDFirst(bindings, sel)
	if !found {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeNotFound, fmt.Sprintf("library %q is not found", sel)).
			WithCommitState(errs.CommitNotCommitted)
	}
	remaining := make([]device.LibraryBinding, 0, len(bindings)-1)
	for _, b := range bindings {
		if b.ID != target.ID {
			remaining = append(remaining, b)
		}
	}
	if len(remaining) == 0 {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeConflict, "cannot delete the only library on this device").
			WithCommitState(errs.CommitNotCommitted)
	}

	// Ensure at least one remaining library is usable so deletion cannot strand
	// the device with zero openable libraries.
	fallbackID, ok := h.pickUsableFallbackLibrary(ctx, remaining)
	if !ok {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeConflict, "cannot delete library because no other bound library is available").
			WithCommitState(errs.CommitNotCommitted)
	}

	// For purgeFiles, verify the target library opens cleanly (validating DB UUID
	// and ownership) and verify its paths are safe BEFORE unbinding anything.
	var targetLib *Library
	effectiveAttDir := strings.TrimSpace(target.AttachmentDir)
	if opts.PurgeFiles {
		lib, rerr := h.Resolve(ctx, target.ID)
		if rerr != nil {
			return ops.LibraryDeleteResult{}, errs.New(errs.CodeConflict, "unavailable library cannot be purged; unbind it without deleting local files").
				WithCommitState(errs.CommitNotCommitted)
		}
		targetLib = lib
		if d := strings.TrimSpace(h.libraryDirFor(ctx, lib)); d != "" {
			effectiveAttDir = d
		}
		if verr := validatePurgePaths(h.dataDir, target.DBPath, effectiveAttDir, remaining); verr != nil {
			msg := "local files cannot be purged safely for this library; unbind without deleting files"
			if opts.ExposePaths {
				msg = fmt.Sprintf("local files cannot be purged safely: %v", verr)
			}
			return ops.LibraryDeleteResult{}, errs.New(errs.CodeConflict, msg).
				WithCommitState(errs.CommitNotCommitted)
		}
	} else {
		if lib, _, known := h.cachedLibraryState(target.ID); known && lib != nil {
			if d := strings.TrimSpace(h.libraryDirFor(ctx, lib)); d != "" {
				effectiveAttDir = d
			}
		}
	}

	if opts.DryRun {
		activeID := ""
		if h.opts.OnBeforeLibraryDelete != nil {
			switchedID, berr := h.opts.OnBeforeLibraryDelete(ctx, target.ID, fallbackID, opts.CallerIsDesktop, true)
			if berr != nil {
				return ops.LibraryDeleteResult{}, berr
			}
			activeID = switchedID
		}
		return ops.LibraryDeleteResult{
			DeletedID:       target.ID,
			DeletedName:     target.Name,
			ActiveLibraryID: activeID,
			AttachmentDir:   effectiveAttDir,
			PurgedFiles:     opts.PurgeFiles,
		}, nil
	}

	// Collect managed attachment paths before closing the DB so external
	// user-chosen directories only lose Armari-managed files, never unrelated data.
	var managedRelPaths []string
	attDirOwnedByArmari := effectiveAttDir != "" && isStrictSubdirByID(h.dataDir, effectiveAttDir)
	if opts.PurgeFiles && targetLib != nil && !attDirOwnedByArmari {
		paths, perr := listManagedAttachmentPaths(ctx, targetLib.DB)
		if perr != nil {
			return ops.LibraryDeleteResult{}, errs.Wrap(errs.CodeInternal, "read managed attachment list before purge", perr).
				WithCommitState(errs.CommitNotCommitted)
		}
		managedRelPaths = paths
	}

	// Mark target as deleting BEFORE releasing h.mu or running the desktop hook
	// so no concurrent Resolve, Catalog or SwitchLibrary call can reopen or switch
	// back into it while it drains and closes.
	h.mu.Lock()
	h.deleting[target.ID] = struct{}{}
	inFlight := h.opening[target.ID]
	if _, ok := h.upgrading[target.ID]; ok && inFlight != nil {
		inFlight.cancel() // do not wait minutes for a library that is going away
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.deleting, target.ID)
		h.mu.Unlock()
	}()
	if inFlight != nil {
		<-inFlight.done
	}

	activeID := ""
	if h.opts.OnBeforeLibraryDelete != nil {
		switchedID, berr := h.opts.OnBeforeLibraryDelete(ctx, target.ID, fallbackID, opts.CallerIsDesktop, false)
		if berr != nil {
			return ops.LibraryDeleteResult{}, berr
		}
		activeID = switchedID
	}

	// Detach from live host tables before stopping.
	h.mu.Lock()
	lib := h.byID[target.ID]
	delete(h.byID, target.ID)
	delete(h.skipped, target.ID)
	if h.defaultLib != nil && h.defaultLib.ID == target.ID {
		h.defaultLib = nil
	}
	if lib != nil && h.schemaReg == lib.Reg {
		h.schemaReg = nil
		for _, other := range h.byID {
			if other != nil && other.Reg != nil {
				h.schemaReg = other.Reg
				break
			}
		}
	}
	h.recomputeDefaultLocked(remaining)
	h.refreshSchedSnapLocked()
	onChanged := h.opts.OnLibraryOpened
	onDeleted := h.opts.OnLibraryDeleted
	h.mu.Unlock()

	if lib != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if lib.Scheduler != nil {
			_ = lib.Scheduler.Stop(stopCtx)
		}
		if lib.Runtime != nil {
			_ = lib.Runtime.Stop(stopCtx)
		}
		if lib.Container != nil {
			_ = lib.Container.Close(stopCtx)
		} else if lib.DB != nil {
			_ = lib.DB.Close()
		}
		cancel()
	}

	if err := dev.DeleteLibrary(ctx, target.ID); err != nil && !errors.Is(err, device.ErrNotFound) {
		return ops.LibraryDeleteResult{}, errs.Wrap(errs.CodeInternal, "delete library binding", err)
	}
	if lastID, lerr := dev.DesktopLastLibraryID(ctx); lerr == nil && lastID == target.ID && fallbackID != "" {
		_ = dev.SetDesktopLastLibraryID(ctx, fallbackID)
	}
	if onDeleted != nil {
		onDeleted(target.ID)
	}

	if opts.PurgeFiles {
		if perr := purgeLibraryFiles(h.dataDir, target.DBPath, effectiveAttDir, attDirOwnedByArmari, managedRelPaths, remaining); perr != nil {
			if onChanged != nil {
				onChanged()
			}
			msg := fmt.Sprintf("library %q was unbound, but deleting some local files failed", target.Name)
			if opts.ExposePaths {
				msg = fmt.Sprintf("library %q was unbound, but deleting local files failed: %v", target.Name, perr)
			}
			return ops.LibraryDeleteResult{}, errs.Wrap(errs.CodeInternal, msg, perr).
				WithCommitState(errs.CommitCommitted)
		}
	}

	if onChanged != nil {
		onChanged()
	}
	return ops.LibraryDeleteResult{
		DeletedID:       target.ID,
		DeletedName:     target.Name,
		ActiveLibraryID: activeID,
		AttachmentDir:   effectiveAttDir,
		PurgedFiles:     opts.PurgeFiles,
	}, nil
}

// pickUsableFallbackLibrary selects a remaining library that is already open or
// opens cleanly, preferring a remaining default binding.
func (h *Host) pickUsableFallbackLibrary(ctx context.Context, remaining []device.LibraryBinding) (string, bool) {
	skipped := h.skippedSnapshot()
	ordered := make([]device.LibraryBinding, 0, len(remaining))
	for _, b := range remaining {
		if h.isDefaultBinding(b) {
			ordered = append(ordered, b)
		}
	}
	for _, b := range remaining {
		if !h.isDefaultBinding(b) {
			ordered = append(ordered, b)
		}
	}
	// First check already-open or not-known-skipped bindings.
	for _, b := range ordered {
		if _, sk := skipped[b.ID]; sk {
			continue
		}
		if lib, _, known := h.cachedLibraryState(b.ID); known && lib != nil {
			return b.ID, true
		}
		if _, err := h.Resolve(ctx, b.ID); err == nil {
			return b.ID, true
		}
	}
	return "", false
}

// recomputeDefaultLocked selects h.defaultLib strictly from actual default
// bindings (named "default" or residing in dataDir). Single-library fallback is
// handled dynamically in Resolve("") so adding a second library never uses a
// stale cached default. Callers must hold h.mu.
func (h *Host) recomputeDefaultLocked(bindings []device.LibraryBinding) {
	var best *Library
	for _, b := range bindings {
		lib := h.byID[b.ID]
		if lib == nil {
			continue
		}
		if h.isDefaultBinding(b) && (best == nil || b.Name == DefaultLibraryName) {
			best = lib
		}
	}
	h.defaultLib = best
}

func listManagedAttachmentPaths(ctx context.Context, db *store.DB) ([]string, error) {
	if db == nil || db.Reader() == nil {
		return nil, nil
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT path FROM attachments WHERE link_mode = 'managed' AND path != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

func validatePurgePaths(dataDir, dbPath, attDir string, remaining []device.LibraryBinding) error {
	if strings.TrimSpace(dbPath) != "" && dbPathConflictsWithRemaining(dbPath, remaining) {
		return fmt.Errorf("database path %s conflicts with another library", dbPath)
	}
	if strings.TrimSpace(attDir) != "" && !safeToPurgeDir(attDir, dataDir, remaining) {
		return fmt.Errorf("attachment directory %s is shared or protected", attDir)
	}
	return nil
}

func purgeLibraryFiles(dataDir, dbPath, attDir string, attDirOwnedByArmari bool, managedRelPaths []string, remaining []device.LibraryBinding) error {
	var errsList []string

	dbPath = strings.TrimSpace(dbPath)
	if dbPath != "" && !dbPathConflictsWithRemaining(dbPath, remaining) {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			p := dbPath + suffix
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				errsList = append(errsList, fmt.Sprintf("remove %s: %v", p, err))
			}
		}
		if baks, gerr := filepath.Glob(dbPath + ".pre-v*.bak"); gerr == nil {
			for _, bak := range baks {
				if err := os.Remove(bak); err != nil && !os.IsNotExist(err) {
					errsList = append(errsList, fmt.Sprintf("remove %s: %v", bak, err))
				}
			}
		}
	}

	attDir = strings.TrimSpace(attDir)
	if attDir != "" && safeToPurgeDir(attDir, dataDir, remaining) {
		if attDirOwnedByArmari {
			if err := os.RemoveAll(attDir); err != nil && !os.IsNotExist(err) {
				errsList = append(errsList, fmt.Sprintf("remove %s: %v", attDir, err))
			}
		} else {
			if err := purgeManagedAttachmentsOnly(attDir, managedRelPaths); err != nil {
				errsList = append(errsList, err.Error())
			}
		}
	}

	if dbPath != "" && strings.TrimSpace(dataDir) != "" {
		dbDir := filepath.Dir(dbPath)
		libsRoot := filepath.Join(dataDir, "libraries")
		if isStrictSubdirByID(libsRoot, dbDir) && safeToPurgeDir(dbDir, dataDir, remaining) {
			_ = os.Remove(filepath.Join(dbDir, "armari.lock"))
			_ = os.Remove(filepath.Join(dbDir, "backup.lock"))
			_ = os.RemoveAll(filepath.Join(dbDir, "models"))
			_ = os.Remove(dbDir) // only succeeds if empty
		}
	}

	if len(errsList) > 0 {
		return errors.New(strings.Join(errsList, "; "))
	}
	return nil
}

var derivedShaDirRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// purgeManagedAttachmentsOnly removes only the managed files recorded in the
// library's attachments table and prunes any empty parent directories up to
// attDir, leaving unrelated user files untouched.
func purgeManagedAttachmentsOnly(attDir string, managedRelPaths []string) error {
	canonAtt, err := device.ResolveCanonicalPath(attDir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", attDir, err)
	}
	var errsList []string
	for _, rel := range managedRelPaths {
		if filepath.IsAbs(rel) {
			continue
		}
		full := filepath.Join(canonAtt, filepath.FromSlash(rel))
		if !isStrictSubdirByID(canonAtt, full) {
			continue
		}
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			errsList = append(errsList, fmt.Sprintf("remove %s: %v", full, err))
			continue
		}
		// Prune empty parent folders (paper dir -> shard dir -> papers/) up to canonAtt.
		for cur := filepath.Dir(full); cur != canonAtt && isStrictSubdirByID(canonAtt, cur); cur = filepath.Dir(cur) {
			if rerr := os.Remove(cur); rerr != nil {
				break
			}
		}
	}
	if err := purgeDerivedArtifacts(filepath.Join(canonAtt, "derived")); err != nil {
		errsList = append(errsList, err.Error())
	}
	// Remove attDir itself only if it is now completely empty.
	_ = os.Remove(canonAtt)
	if len(errsList) > 0 {
		return errors.New(strings.Join(errsList, "; "))
	}
	return nil
}

// purgeDerivedArtifacts removes the parser output (derived/<sha256>/) and sync
// export fingerprints Armari wrote below a user-chosen library directory. Other
// entries are left alone because the directory may be shared with user files.
func purgeDerivedArtifacts(derivedDir string) error {
	entries, err := os.ReadDir(derivedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", derivedDir, err)
	}
	var errsList []string
	for _, ent := range entries {
		name := ent.Name()
		if !(ent.IsDir() && derivedShaDirRe.MatchString(name)) && !strings.HasPrefix(name, "sync-export-fingerprints.json") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(derivedDir, name)); err != nil {
			errsList = append(errsList, fmt.Sprintf("remove %s: %v", filepath.Join(derivedDir, name), err))
		}
	}
	_ = os.Remove(derivedDir)
	if len(errsList) > 0 {
		return errors.New(strings.Join(errsList, "; "))
	}
	return nil
}

func dbPathConflictsWithRemaining(dbPath string, remaining []device.LibraryBinding) bool {
	canonDB, err := device.ResolveCanonicalPath(dbPath)
	if err != nil {
		return true
	}
	for _, b := range remaining {
		if b.DBPath != "" {
			if sameFileOrPath(canonDB, b.DBPath) {
				return true
			}
		}
		if b.AttachmentDir != "" {
			if sameOrContainsDir(b.AttachmentDir, filepath.Dir(canonDB)) {
				return true
			}
		}
	}
	return false
}

func safeToPurgeDir(dir, dataDir string, remaining []device.LibraryBinding) bool {
	canon, err := device.ResolveCanonicalPath(dir)
	if err != nil || canon == "" || !filepath.IsAbs(canon) {
		return false
	}
	// Never delete filesystem root.
	if filepath.Dir(canon) == canon {
		return false
	}
	// Never delete user home directory or any ancestor of it (e.g. /Users).
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		if sameOrContainsDir(canon, home) {
			return false
		}
	}
	// Never delete dataDir or any ancestor of dataDir.
	if strings.TrimSpace(dataDir) != "" {
		if sameOrContainsDir(canon, dataDir) {
			return false
		}
	}
	// Never delete a directory overlapping another library's attachments or DB.
	for _, b := range remaining {
		if att := strings.TrimSpace(b.AttachmentDir); att != "" {
			if sameOrContainsDir(canon, att) || sameOrContainsDir(att, canon) {
				return false
			}
		}
		if dbp := strings.TrimSpace(b.DBPath); dbp != "" {
			if sameOrContainsDir(canon, dbp) {
				return false
			}
			dbDir := filepath.Dir(dbp)
			// Only block nesting inside a sibling library's dedicated DB dir,
			// not the shared root dataDir (which legitimately contains libraries/<name>).
			if strings.TrimSpace(dataDir) == "" || !sameDir(dbDir, dataDir) {
				if sameOrContainsDir(dbDir, canon) {
					return false
				}
			}
		}
	}
	return true
}

func sameFileOrPath(a, b string) bool {
	ca, errA := device.ResolveCanonicalPath(a)
	cb, errB := device.ResolveCanonicalPath(b)
	if errA != nil || errB != nil {
		return true
	}
	if ca == cb {
		return true
	}
	fiA, sA := os.Stat(ca)
	fiB, sB := os.Stat(cb)
	if sA == nil && sB == nil {
		return os.SameFile(fiA, fiB)
	}
	sameDir, err := store.SameDirectory(filepath.Dir(ca), filepath.Dir(cb))
	if err == nil && sameDir && strings.EqualFold(filepath.Base(ca), filepath.Base(cb)) {
		return true
	}
	return false
}

// sameOrContainsDir reports whether ancestor is the same directory as target or
// contains target, using filesystem identity (store.SameDirectory) so
// case-insensitive filesystems (macOS/Windows) and symlinks are handled accurately.
func sameOrContainsDir(ancestor, target string) bool {
	ca, errA := device.ResolveCanonicalPath(ancestor)
	ct, errT := device.ResolveCanonicalPath(target)
	if errA != nil || errT != nil || ca == "" || ct == "" {
		return false
	}
	if ca == ct {
		return true
	}
	if same, err := store.SameDirectory(ca, ct); err == nil && same {
		return true
	}
	for cur := ct; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		if parent == ca {
			return true
		}
		if same, err := store.SameDirectory(ca, parent); err == nil && same {
			return true
		}
		cur = parent
	}
	return false
}

// isStrictSubdirByID reports whether child is strictly inside parent using
// filesystem identity.
func isStrictSubdirByID(parent, child string) bool {
	cp, errP := device.ResolveCanonicalPath(parent)
	cc, errC := device.ResolveCanonicalPath(child)
	if errP != nil || errC != nil || cp == "" || cc == "" || cp == cc {
		return false
	}
	if same, err := store.SameDirectory(cp, cc); err == nil && same {
		return false
	}
	return sameOrContainsDir(cp, filepath.Dir(cc))
}
