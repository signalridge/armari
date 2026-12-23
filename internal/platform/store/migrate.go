package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/migrations"
)

const (
	initSchemaFileName       = "0001_init.sql"
	metaKeySchemaVersion     = "schema_version"
	metaKeySchemaFingerprint = "schema_fingerprint"
)

// migrationFilePattern enforces strictly numbered migration filenames such as
// 0001_init.sql, 0002_add_notes_index.sql, etc.
var migrationFilePattern = regexp.MustCompile(`^(\d{4})_[a-z0-9][a-z0-9_]*\.sql$`)

// ErrSchemaMismatch is returned when an existing database or backup has an
// unrecognized, corrupted, or newer-than-supported schema.
var ErrSchemaMismatch = errors.New("store: database schema does not match this version")

type migrationStep struct {
	version     int
	name        string
	sql         string
	fingerprint string // cumulative SHA-256 of normalized SQL from version 1..version
}

type migrationPlan struct {
	steps []migrationStep
}

func (p *migrationPlan) targetVersion() int {
	return len(p.steps)
}

func (p *migrationPlan) targetFingerprint() string {
	return p.steps[len(p.steps)-1].fingerprint
}

func (p *migrationPlan) fingerprintForVersion(version int) (string, bool) {
	if version < 1 || version > len(p.steps) {
		return "", false
	}
	return p.steps[version-1].fingerprint, true
}

func (p *migrationPlan) stepsFrom(currentVersion int) []migrationStep {
	if currentVersion < 0 {
		currentVersion = 0
	}
	if currentVersion >= len(p.steps) {
		return nil
	}
	return p.steps[currentVersion:]
}

type migrationAction int

const (
	migrationActionInit migrationAction = iota
	migrationActionReady
	migrationActionMigrate
)

type schemaState struct {
	hasExisting bool
	version     int
	fingerprint string
}

// InitSchemaFingerprint returns the cumulative SHA-256 fingerprint of the
// embedded SQLite migration sequence after stripping SQL comments and excess
// whitespace. For a single 0001_init.sql file this matches the legacy
// single-file fingerprint verbatim.
func InitSchemaFingerprint() (string, error) {
	plan, err := loadMigrations(nil)
	if err != nil {
		return "", err
	}
	return plan.targetFingerprint(), nil
}

// loadMigrations reads and validates the contiguous numbered *.sql migration
// sequence from fsys (defaulting to migrations.FS).
func loadMigrations(fsys fs.FS) (*migrationPlan, error) {
	if fsys == nil {
		fsys = migrations.FS
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations directory: %w", err)
	}

	var steps []migrationStep
	seen := make(map[int]string)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		m := migrationFilePattern.FindStringSubmatch(entry.Name())
		if m == nil {
			return nil, fmt.Errorf("invalid migration filename %q (want NNNN_name.sql)", entry.Name())
		}
		ver, err := strconv.Atoi(m[1])
		if err != nil || ver < 1 {
			return nil, fmt.Errorf("invalid migration version in %q", entry.Name())
		}
		if prev, dup := seen[ver]; dup {
			return nil, fmt.Errorf("duplicate migration version %d (%q and %q)", ver, prev, entry.Name())
		}
		raw, err := fs.ReadFile(fsys, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}
		seen[ver] = entry.Name()
		steps = append(steps, migrationStep{
			version: ver,
			name:    entry.Name(),
			sql:     string(raw),
		})
	}

	if len(steps) == 0 {
		return nil, fmt.Errorf("missing %s", initSchemaFileName)
	}
	sort.Slice(steps, func(i, j int) bool {
		return steps[i].version < steps[j].version
	})

	if steps[0].version != 1 {
		return nil, fmt.Errorf("missing %s (lowest migration version is %d)", initSchemaFileName, steps[0].version)
	}
	for i := range steps {
		wantVer := i + 1
		if steps[i].version != wantVer {
			return nil, fmt.Errorf("non-contiguous migration versions: expected %04d before %s", wantVer, steps[i].name)
		}
	}

	var acc strings.Builder
	for i := range steps {
		norm := normalizeSchemaSQL(steps[i].sql)
		if i > 0 {
			acc.WriteByte('\n')
		}
		acc.WriteString(norm)
		sum := sha256.Sum256([]byte(acc.String()))
		steps[i].fingerprint = hex.EncodeToString(sum[:])
	}

	return &migrationPlan{steps: steps}, nil
}

// classify determines whether an existing database is ready, eligible for
// automatic forward migration, needs initialization, or must be rejected with
// ErrSchemaMismatch without modifying any bytes.
func (p *migrationPlan) classify(dataDir string, state schemaState) (migrationAction, error) {
	if !state.hasExisting {
		return migrationActionInit, nil
	}

	targetVer := p.targetVersion()
	targetFP := p.targetFingerprint()

	if state.fingerprint == "" {
		return 0, fmt.Errorf(
			"%w: database in %s has no schema_fingerprint (expected %s); manually delete the data directory or choose another data directory to rebuild",
			ErrSchemaMismatch, dataDir, targetFP,
		)
	}

	if state.version > targetVer {
		return 0, fmt.Errorf(
			"%w: database in %s has schema_version %d (newer than supported version %d); upgrade armari to open this database",
			ErrSchemaMismatch, dataDir, state.version, targetVer,
		)
	}

	if state.version == targetVer && state.fingerprint == targetFP {
		return migrationActionReady, nil
	}

	if state.version >= 1 && state.version < targetVer {
		expectedAtVer, ok := p.fingerprintForVersion(state.version)
		if ok && state.fingerprint == expectedAtVer {
			return migrationActionMigrate, nil
		}
	}

	return 0, fmt.Errorf(
		"%w: database in %s has schema_fingerprint %s (version %d, expected %s at version %d); manually delete the data directory or choose another data directory to rebuild",
		ErrSchemaMismatch, dataDir, state.fingerprint, state.version, targetFP, targetVer,
	)
}

func schemaFingerprint(sqlText string) string {
	normalized := normalizeSchemaSQL(sqlText)
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// normalizeSchemaSQL strips SQL line (--) and block (/* */) comments outside
// quoted strings/identifiers, collapses runs of whitespace into single spaces,
// and drops insignificant whitespace around (, ), ,, and ; so comment or
// multi-line formatting edits do not change the schema fingerprint.
func normalizeSchemaSQL(sqlText string) string {
	var out []byte
	out = make([]byte, 0, len(sqlText))

	lastWasSpace := false
	lastUnquotedPunct := byte(0)

	emitSpace := func() {
		if len(out) == 0 || lastWasSpace {
			return
		}
		if lastUnquotedPunct == '(' || lastUnquotedPunct == ',' || lastUnquotedPunct == ';' {
			return
		}
		out = append(out, ' ')
		lastWasSpace = true
		lastUnquotedPunct = 0
	}

	var quote byte
	i := 0
	for i < len(sqlText) {
		ch := sqlText[i]

		if quote != 0 {
			out = append(out, ch)
			lastWasSpace = false
			lastUnquotedPunct = 0
			if ch == quote {
				if i+1 < len(sqlText) && sqlText[i+1] == quote {
					out = append(out, sqlText[i+1])
					i += 2
					continue
				}
				quote = 0
			}
			i++
			continue
		}

		if ch == '\'' || ch == '"' || ch == '`' {
			quote = ch
			out = append(out, ch)
			lastWasSpace = false
			lastUnquotedPunct = 0
			i++
			continue
		}

		if ch == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-' {
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
			emitSpace()
			continue
		}

		if ch == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*' {
			i += 2
			for i+1 < len(sqlText) && !(sqlText[i] == '*' && sqlText[i+1] == '/') {
				i++
			}
			if i+1 < len(sqlText) {
				i += 2
			} else {
				i = len(sqlText)
			}
			emitSpace()
			continue
		}

		r, width := utf8.DecodeRuneInString(sqlText[i:])
		if unicode.IsSpace(r) {
			emitSpace()
			i += width
			continue
		}

		if ch == '(' || ch == ')' || ch == ',' || ch == ';' {
			if lastWasSpace {
				out = out[:len(out)-1]
			}
			out = append(out, ch)
			lastWasSpace = false
			lastUnquotedPunct = ch
			i++
			continue
		}

		out = append(out, sqlText[i:i+width]...)
		lastWasSpace = false
		lastUnquotedPunct = 0
		i += width
	}

	if lastWasSpace {
		out = out[:len(out)-1]
	}
	return string(out)
}

// inspectSchema reads schema_version and schema_fingerprint from an existing
// database without modifying any file bytes or switching journal modes.
func inspectSchema(ctx context.Context, dbPath string) (schemaState, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return schemaState{}, nil
		}
		return schemaState{}, fmt.Errorf("stat database: %w", err)
	}
	if info.Size() == 0 {
		return schemaState{}, nil
	}

	roDB, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadOnlyRaw))
	if err != nil {
		return schemaState{}, fmt.Errorf("open database read-only: %w", err)
	}
	defer roDB.Close()

	var tableCount int
	if err := roDB.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type IN ('table','view')").Scan(&tableCount); err != nil {
		return schemaState{}, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	if tableCount == 0 {
		return schemaState{}, nil
	}

	state := schemaState{hasExisting: true}

	var metaCount int
	if err := roDB.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='meta'").Scan(&metaCount); err != nil {
		return schemaState{}, fmt.Errorf("check meta table: %w", err)
	}
	if metaCount == 0 {
		return state, nil
	}

	var rawFP string
	err = roDB.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeySchemaFingerprint).Scan(&rawFP)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return schemaState{}, fmt.Errorf("read meta.%s: %w", metaKeySchemaFingerprint, err)
	}
	state.fingerprint = strings.TrimSpace(rawFP)

	var rawVer string
	err = roDB.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeySchemaVersion).Scan(&rawVer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return schemaState{}, fmt.Errorf("read meta.%s: %w", metaKeySchemaVersion, err)
	}
	if v, convErr := strconv.Atoi(strings.TrimSpace(rawVer)); convErr == nil && v > 0 {
		state.version = v
	}

	return state, nil
}

// NeedsUpgrade reports whether the library database at dbPath has an older
// schema than this build, so that opening it runs migrations. The backup and
// integrity checks around them take minutes on a multi-gigabyte library. It
// never modifies the file.
func NeedsUpgrade(ctx context.Context, dbPath string) (bool, error) {
	plan, err := loadMigrations(nil)
	if err != nil {
		return false, fmt.Errorf("load schema: %w", err)
	}
	state, err := inspectSchema(ctx, dbPath)
	if err != nil {
		return false, err
	}
	return state.hasExisting && state.version > 0 && state.version < plan.targetVersion(), nil
}

// initSchema creates a fresh database by executing all migration steps 1..N
// inside a single atomic transaction and recording schema metadata.
func initSchema(ctx context.Context, dbPath string, plan *migrationPlan) error {
	migDB, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadWrite))
	if err != nil {
		return fmt.Errorf("open database for initialization: %w", err)
	}
	defer migDB.Close()
	migDB.SetMaxOpenConns(1)

	tx, err := migDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema initialization transaction: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	for _, step := range plan.steps {
		if _, err := tx.ExecContext(ctx, step.sql); err != nil {
			return fmt.Errorf("execute %s: %w", step.name, err)
		}
	}

	if err := writeSchemaMetaTx(ctx, tx, plan.targetVersion(), plan.targetFingerprint()); err != nil {
		return err
	}

	libUUID, err := newLibraryUUID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING",
		metaKeyLibraryUUID, libUUID,
	); err != nil {
		return fmt.Errorf("write meta.%s: %w", metaKeyLibraryUUID, err)
	}

	if err := checkSchemaTxIntegrity(ctx, tx); err != nil {
		return fmt.Errorf("post-init integrity check: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema initialization: %w", err)
	}
	tx = nil
	return nil
}

// backupBeforeMigration writes a self-contained checkpointed snapshot next to
// dbPath using SQLite VACUUM INTO before any migration statements run.
func backupBeforeMigration(ctx context.Context, dbPath string, fromVersion, toVersion int) (string, error) {
	backupPath := fmt.Sprintf("%s.pre-v%d-to-v%d.bak", dbPath, fromVersion, toVersion)
	tmpPath := backupPath + ".tmp"
	_ = os.Remove(tmpPath)

	absTmp, err := filepath.Abs(tmpPath)
	if err != nil {
		return "", fmt.Errorf("resolve pre-migration backup path: %w", err)
	}

	srcDB, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadWrite))
	if err != nil {
		return "", fmt.Errorf("open database for pre-migration backup: %w", err)
	}
	srcDB.SetMaxOpenConns(1)
	_, vacuumErr := srcDB.ExecContext(ctx, "VACUUM INTO ?", absTmp)
	closeErr := srcDB.Close()
	if vacuumErr != nil {
		_ = os.Remove(absTmp)
		return "", fmt.Errorf("create pre-migration backup %s: %w", backupPath, vacuumErr)
	}
	if closeErr != nil {
		_ = os.Remove(absTmp)
		return "", fmt.Errorf("close database after pre-migration backup: %w", closeErr)
	}

	_ = os.Chmod(absTmp, 0o600)
	_ = os.Remove(backupPath)
	if err := os.Rename(absTmp, backupPath); err != nil {
		_ = os.Remove(absTmp)
		return "", fmt.Errorf("publish pre-migration backup %s: %w", backupPath, err)
	}
	return backupPath, nil
}

// migrateSchema upgrades an existing database from fromVersion to
// plan.targetVersion() inside a single atomic transaction. When createBackup is
// true, a clean VACUUM INTO snapshot is saved beside dbPath first.
//
// Foreign key enforcement is suspended on the dedicated migration connection
// outside the transaction (SQLite ignores PRAGMA foreign_keys inside a
// transaction) so migrations can perform standard table rebuilds without
// triggering ON DELETE CASCADE; PRAGMA foreign_key_check and
// PRAGMA integrity_check run before COMMIT so broken migrations roll back
// cleanly.
func migrateSchema(ctx context.Context, dbPath string, plan *migrationPlan, fromVersion int, createBackup bool, mode dsnMode) error {
	pending := plan.stepsFrom(fromVersion)
	if len(pending) == 0 {
		return nil
	}

	var backupPath string
	if createBackup {
		var err error
		backupPath, err = backupBeforeMigration(ctx, dbPath, fromVersion, plan.targetVersion())
		if err != nil {
			return err
		}
	}

	wrapErr := func(err error) error {
		if backupPath != "" {
			return fmt.Errorf("%w (pre-migration backup kept at %s)", err, backupPath)
		}
		return err
	}

	migDB, err := sql.Open("sqlite", buildDSN(dbPath, mode))
	if err != nil {
		return wrapErr(fmt.Errorf("open database for migration: %w", err))
	}
	defer migDB.Close()
	migDB.SetMaxOpenConns(1)

	conn, err := migDB.Conn(ctx)
	if err != nil {
		return wrapErr(fmt.Errorf("acquire migration connection: %w", err))
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return wrapErr(fmt.Errorf("disable foreign_keys for migration: %w", err))
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return wrapErr(fmt.Errorf("begin migration transaction: %w", err))
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	for _, step := range pending {
		if _, err := tx.ExecContext(ctx, step.sql); err != nil {
			return wrapErr(fmt.Errorf("execute migration %s: %w", step.name, err))
		}
	}

	if err := writeSchemaMetaTx(ctx, tx, plan.targetVersion(), plan.targetFingerprint()); err != nil {
		return wrapErr(err)
	}

	if err := checkSchemaTxIntegrity(ctx, tx); err != nil {
		return wrapErr(fmt.Errorf("post-migration integrity check: %w", err))
	}

	if err := tx.Commit(); err != nil {
		return wrapErr(fmt.Errorf("commit migration transaction: %w", err))
	}
	tx = nil
	return nil
}

func writeSchemaMetaTx(ctx context.Context, tx *sql.Tx, version int, fingerprint string) error {
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		metaKeySchemaFingerprint, fingerprint,
	); err != nil {
		return fmt.Errorf("write meta.%s: %w", metaKeySchemaFingerprint, err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		metaKeySchemaVersion, strconv.Itoa(version),
	); err != nil {
		return fmt.Errorf("write meta.%s: %w", metaKeySchemaVersion, err)
	}
	return nil
}

func checkSchemaTxIntegrity(ctx context.Context, tx *sql.Tx) error {
	fkRows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	var fkIssues []string
	for fkRows.Next() {
		var table, parent string
		var rowid, fkid int64
		if err := fkRows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			_ = fkRows.Close()
			return fmt.Errorf("scan foreign_key_check: %w", err)
		}
		fkIssues = append(fkIssues, fmt.Sprintf("%s(rowid=%d -> %s, fk=%d)", table, rowid, parent, fkid))
		if len(fkIssues) >= 10 {
			break
		}
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return fmt.Errorf("iterate foreign_key_check: %w", err)
	}
	_ = fkRows.Close()
	if len(fkIssues) > 0 {
		return fmt.Errorf("foreign key violations: %s", strings.Join(fkIssues, "; "))
	}

	intRows, err := tx.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	var intMsgs []string
	for intRows.Next() {
		var msg string
		if err := intRows.Scan(&msg); err != nil {
			_ = intRows.Close()
			return fmt.Errorf("scan integrity_check: %w", err)
		}
		intMsgs = append(intMsgs, msg)
	}
	if err := intRows.Err(); err != nil {
		_ = intRows.Close()
		return fmt.Errorf("iterate integrity_check: %w", err)
	}
	_ = intRows.Close()
	if len(intMsgs) != 1 || !strings.EqualFold(intMsgs[0], "ok") {
		return fmt.Errorf("integrity_check failed: %s", strings.Join(intMsgs, "; "))
	}
	return nil
}
