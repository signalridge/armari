package resident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// DefaultLibraryName is the reserved binding name of the library that headless
// callers resolve when no library is named (M-I-35). The desktop wizard keeps it
// unless the user types a name.
const DefaultLibraryName = "default"

// maxLibraryNameRunes bounds a library name so it stays readable in the switcher.
const maxLibraryNameRunes = 64

// InitLibraryInput describes a new library to create on this device.
type InitLibraryInput struct {
	// DataDir is the device data directory holding device.db.
	DataDir string
	// Name is the binding name; empty means DefaultLibraryName.
	Name string
	// LibraryDir is the attachment directory; empty selects the per-library
	// default (ARMARI_LIBRARY_DIR seeds the default library only).
	LibraryDir string
	// NetworkMode is the library's initial network mode; empty means offline
	// (M-C-30).
	NetworkMode device.NetworkMode
	// AppVersion is recorded in the new database.
	AppVersion string
	// PlaceInDataDir puts the database in the data directory itself when no
	// armari.db lives there yet, whatever the library is called (the desktop
	// wizard's first library). Without it only the default library does.
	PlaceInDataDir bool
	// AdoptUnbound lets the call reuse a library database that already exists
	// at the target path without a binding, the leftover of an interrupted
	// first-run. The database is schema-checked on open and never deleted.
	AdoptUnbound bool
}

// ValidateLibraryName trims name and rejects values that cannot be shown or
// stored as a library name. An empty name means DefaultLibraryName.
func ValidateLibraryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return DefaultLibraryName, nil
	}
	if strings.EqualFold(name, DefaultLibraryName) {
		return DefaultLibraryName, nil
	}
	if len([]rune(name)) > maxLibraryNameRunes {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("library name is longer than %d characters", maxLibraryNameRunes))
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", errs.New(errs.CodeInvalidArgument, "library name must not contain path separators or be a dot name")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", errs.New(errs.CodeInvalidArgument, "library name contains control characters")
		}
	}
	return name, nil
}

// LibraryLayout is where a new library's files go.
type LibraryLayout struct {
	DBDir      string
	DBFile     string
	LibraryDir string
}

// PlanLibraryLayout resolves the database directory and attachment directory a
// library named name gets under dataDir. The first library (no armari.db in the
// data directory yet) lives in the data directory itself so a single-library
// install keeps the flat layout; later ones live under libraries/<name>. libDir
// overrides the attachment directory; empty selects the default. adoptRoot
// targets the data directory even when an armari.db already sits there (the
// leftover of an interrupted first run).
func PlanLibraryLayout(dataDir, name, libDir string, firstLibraryInRoot, adoptRoot bool) (LibraryLayout, error) {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return LibraryLayout{}, errs.Wrap(errs.CodeInvalidArgument, "resolve data directory", err)
	}
	dbDir := filepath.Join(absData, "libraries", name)
	if firstLibraryInRoot {
		if _, statErr := os.Stat(filepath.Join(absData, "armari.db")); adoptRoot || os.IsNotExist(statErr) {
			dbDir = absData
		}
	}
	target := strings.TrimSpace(libDir)
	if target == "" && name == DefaultLibraryName {
		target = strings.TrimSpace(os.Getenv(config.EnvLibraryDir))
	}
	if target == "" {
		// Each library keeps attachments next to its own database, so two
		// libraries never share a directory.
		target = filepath.Join(dbDir, "library")
	}
	absLib, err := filepath.Abs(target)
	if err != nil {
		return LibraryLayout{}, errs.Wrap(errs.CodeInvalidArgument, "resolve library directory", err)
	}
	return LibraryLayout{DBDir: dbDir, DBFile: filepath.Join(dbDir, "armari.db"), LibraryDir: absLib}, nil
}

// dbFileBound reports whether one of bindings uses dbFile as its database.
func dbFileBound(bindings []device.LibraryBinding, dbFile string) bool {
	for _, b := range bindings {
		if b.DBPath != "" && sameFileOrPath(dbFile, b.DBPath) {
			return true
		}
	}
	return false
}

// InitLibrary creates one empty library, the single code path behind both
// `armari library init` and the desktop first-run wizard (M-H-05): it creates
// the database, records the attachment directory, registers the binding in dev
// and creates the attachment directory. A failed registration removes the
// database it created, so no half-created library stays behind. The data
// directory must already hold (or be given) device.db through dev.
func InitLibrary(ctx context.Context, dev *device.Store, in InitLibraryInput) (device.LibraryBinding, error) {
	if dev == nil {
		return device.LibraryBinding{}, errs.New(errs.CodeUnavailable, "device store is not initialized")
	}
	if strings.TrimSpace(in.DataDir) == "" {
		return device.LibraryBinding{}, errs.New(errs.CodeInvalidArgument, "data directory is required")
	}
	name, err := ValidateLibraryName(in.Name)
	if err != nil {
		return device.LibraryBinding{}, err
	}
	if in.NetworkMode != "" && !in.NetworkMode.Valid() {
		return device.LibraryBinding{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid network mode %q", in.NetworkMode))
	}
	appVer := strings.TrimSpace(in.AppVersion)
	if appVer == "" {
		appVer = "0.1.0"
	}

	// The CLI keeps named libraries under libraries/<name>; the wizard puts the
	// first library in the data directory whatever it is called.
	layout, err := PlanLibraryLayout(in.DataDir, name, in.LibraryDir, name == DefaultLibraryName || in.PlaceInDataDir, in.AdoptUnbound && in.PlaceInDataDir)
	if err != nil {
		return device.LibraryBinding{}, err
	}
	// The library whose database sits in the data directory is the default one
	// (spec l.436). A plain `library init` must not create a second "default"
	// next to a first library the user named.
	if name == DefaultLibraryName && !in.PlaceInDataDir {
		libs, lerr := dev.ListLibraries(ctx)
		if lerr != nil {
			return device.LibraryBinding{}, errs.Wrap(errs.CodeUnavailable, "list library bindings", lerr)
		}
		for _, b := range libs {
			if b.Name != DefaultLibraryName && sameDir(filepath.Dir(b.DBPath), in.DataDir) {
				return device.LibraryBinding{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("default library already exists as %q", b.Name))
			}
		}
	}

	if _, gerr := dev.GetLibrary(ctx, name); gerr == nil {
		return device.LibraryBinding{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("library %q is already initialized", name))
	} else if !errors.Is(gerr, device.ErrNotFound) {
		return device.LibraryBinding{}, errs.Wrap(errs.CodeUnavailable, "check existing library bindings", gerr)
	}

	// A renamed library keeps its original directory, which can be the one name
	// maps to. Place the new library next to it instead of refusing the name.
	bindings, err := dev.ListLibraries(ctx)
	if err != nil {
		return device.LibraryBinding{}, errs.Wrap(errs.CodeUnavailable, "list library bindings", err)
	}
	for n := 2; !in.AdoptUnbound && n < 100 && dbFileBound(bindings, layout.DBFile); n++ {
		layout, err = PlanLibraryLayout(in.DataDir, fmt.Sprintf("%s-%d", name, n), in.LibraryDir, false, false)
		if err != nil {
			return device.LibraryBinding{}, err
		}
	}

	createdDB := true
	if _, statErr := os.Stat(layout.DBFile); statErr == nil {
		if !in.AdoptUnbound {
			return device.LibraryBinding{}, errs.New(errs.CodeAlreadyExists, fmt.Sprintf("library database already exists at %s", layout.DBFile))
		}
		createdDB = false
	} else if !os.IsNotExist(statErr) {
		return device.LibraryBinding{}, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("stat library database %s", layout.DBFile), statErr)
	}

	// Create the attachment folder first: if it cannot be made (read-only
	// volume, bad path) nothing else exists yet and a retry starts clean.
	_, attErr := os.Stat(layout.LibraryDir)
	createdAtt := os.IsNotExist(attErr)
	if err := os.MkdirAll(layout.LibraryDir, 0o755); err != nil {
		return device.LibraryBinding{}, errs.Wrap(errs.CodeInvalidArgument, "create attachment library directory", err)
	}
	undo := func() {
		if createdDB {
			removeNewLibraryDB(layout.DBFile, layout.DBDir != filepath.Clean(in.DataDir))
		}
		if createdAtt {
			_ = os.Remove(layout.LibraryDir) // only succeeds when empty
		}
	}

	db, err := store.Open(ctx, layout.DBDir, store.Options{AppVersion: appVer})
	if err != nil {
		undo()
		if errors.Is(err, store.ErrSchemaMismatch) {
			return device.LibraryBinding{}, errs.Wrap(errs.CodeSchemaMismatch, err.Error(), err)
		}
		return device.LibraryBinding{}, errs.Wrap(errs.CodeInternal, "initialize library database", err)
	}
	if err := persistInitialLibraryDir(ctx, db, layout.LibraryDir); err != nil {
		_ = db.Close()
		undo()
		return device.LibraryBinding{}, err
	}
	// The binding carries the UUID the database recorded at creation (or the
	// adopted database already carries): that pairing is what opening checks.
	libUUID, uerr := db.LibraryUUID(ctx)
	_ = db.Close()
	if uerr != nil {
		undo()
		if errors.Is(uerr, store.ErrSchemaMismatch) {
			return device.LibraryBinding{}, errs.Wrap(errs.CodeSchemaMismatch, uerr.Error(), uerr)
		}
		return device.LibraryBinding{}, errs.Wrap(errs.CodeInternal, "read library uuid", uerr)
	}
	binding, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          name,
		LibraryUUID:   libUUID,
		DBPath:        layout.DBFile,
		AttachmentDir: layout.LibraryDir,
		NetworkMode:   in.NetworkMode,
	})
	if err != nil {
		// The database was created a moment ago and no binding refers to it,
		// so remove it: otherwise a retry fails with "already exists".
		undo()
		return device.LibraryBinding{}, errs.Wrap(errs.CodeConflict, fmt.Sprintf("register library binding: %v", err), err)
	}
	return binding, nil
}

// removeNewLibraryDB deletes a freshly created library database and its SQLite
// sidecar files, and the directory too when this call created it.
func removeNewLibraryDB(dbFile string, removeDir bool) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(dbFile + suffix)
	}
	if removeDir {
		_ = os.Remove(filepath.Join(filepath.Dir(dbFile), "armari.lock"))
		_ = os.Remove(filepath.Dir(dbFile)) // only succeeds when empty
	}
}

func persistInitialLibraryDir(ctx context.Context, db *store.DB, absLibDir string) error {
	raw, err := json.Marshal(absLibDir)
	if err != nil {
		return errs.Wrap(errs.CodeInternal, "encode library_dir setting", err)
	}
	if _, err := db.Writer().ExecContext(
		ctx,
		`INSERT INTO settings(key, value) VALUES ('library_dir', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		string(raw),
	); err != nil {
		return errs.Wrap(errs.CodeInternal, "save initial library_dir setting", err)
	}
	return nil
}

// DataDirState classifies a data directory for the desktop first-run wizard.
type DataDirState int

const (
	// DataDirInitialized means the directory already holds armari databases, so
	// a missing or unreadable library is a fault, never a fresh install.
	DataDirInitialized DataDirState = iota
	// DataDirFresh means no armari database exists there yet.
	DataDirFresh
)

// ClassifyDataDir tells a fresh install apart from an initialized data
// directory whose library is missing (M-H-05). A directory that does not exist
// yet counts as fresh only when its parent exists: a data directory on a volume
// that is not mounted has no parent either, and must fail closed instead of
// creating an empty library in the wrong place.
func ClassifyDataDir(dataDir string) (DataDirState, error) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return DataDirInitialized, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("read data directory %s", dataDir), err)
		}
		parent := filepath.Dir(filepath.Clean(dataDir))
		if fi, perr := os.Stat(parent); perr != nil || !fi.IsDir() {
			return DataDirInitialized, errs.New(errs.CodeUnavailable,
				fmt.Sprintf("data directory %s does not exist and neither does its parent: is the volume mounted?", dataDir))
		}
		return DataDirFresh, nil
	}
	for _, e := range entries {
		switch e.Name() {
		case device.DBFileName, "armari.db", "libraries":
			return DataDirInitialized, nil
		}
	}
	return DataDirFresh, nil
}

// sameDir reports whether a and b name the same directory, following symlinks
// where they resolve.
func sameDir(a, b string) bool {
	norm := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return p
	}
	return norm(a) == norm(b)
}
