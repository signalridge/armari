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
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/signalridge/armari/migrations"
)

const (
	initSchemaFileName       = "0001_init.sql"
	currentSchemaVersion     = 1
	metaKeySchemaVersion     = "schema_version"
	metaKeySchemaFingerprint = "schema_fingerprint"
)

// ErrSchemaMismatch is returned when an existing database or backup does not
// match the schema fingerprint expected by this build of armari.
var ErrSchemaMismatch = errors.New("store: database schema does not match this version")

// InitSchemaFingerprint returns the SHA-256 fingerprint of the embedded
// 0001_init.sql schema after stripping SQL comments and excess whitespace.
func InitSchemaFingerprint() (string, error) {
	_, fp, err := loadInitSchema(nil)
	return fp, err
}

func loadInitSchema(fsys fs.FS) (sqlText string, fingerprint string, err error) {
	if fsys == nil {
		fsys = migrations.FS
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return "", "", fmt.Errorf("read migrations directory: %w", err)
	}

	foundInit := false
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		if entry.Name() != initSchemaFileName {
			return "", "", fmt.Errorf("incremental migrations are not supported before 1.0: unexpected file %s", entry.Name())
		}
		foundInit = true
	}
	if !foundInit {
		return "", "", fmt.Errorf("missing %s", initSchemaFileName)
	}

	raw, err := fs.ReadFile(fsys, initSchemaFileName)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", initSchemaFileName, err)
	}
	sqlText = string(raw)
	return sqlText, schemaFingerprint(sqlText), nil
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

// inspectSchema reads schema_fingerprint from an existing database without
// modifying any file bytes or switching journal modes.
func inspectSchema(ctx context.Context, dbPath string) (fingerprint string, hasExistingSchema bool, err error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat database: %w", err)
	}
	if info.Size() == 0 {
		return "", false, nil
	}

	roDB, err := sql.Open("sqlite", buildDSN(dbPath, dsnModeReadOnlyRaw))
	if err != nil {
		return "", false, fmt.Errorf("open database read-only: %w", err)
	}
	defer roDB.Close()

	var tableCount int
	if err := roDB.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type IN ('table','view')").Scan(&tableCount); err != nil {
		return "", false, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	if tableCount == 0 {
		return "", false, nil
	}

	var metaCount int
	if err := roDB.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='meta'").Scan(&metaCount); err != nil {
		return "", false, fmt.Errorf("check meta table: %w", err)
	}
	if metaCount == 0 {
		return "", true, nil
	}

	var raw string
	err = roDB.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeySchemaFingerprint).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read meta.%s: %w", metaKeySchemaFingerprint, err)
	}
	return strings.TrimSpace(raw), true, nil
}

func schemaMismatchError(dataDir, gotFP, wantFP string) error {
	if gotFP == "" {
		return fmt.Errorf(
			"%w: database in %s has no schema_fingerprint (expected %s); manually delete the data directory or choose another data directory to rebuild",
			ErrSchemaMismatch, dataDir, wantFP,
		)
	}
	return fmt.Errorf(
		"%w: database in %s has schema_fingerprint %s (expected %s); manually delete the data directory or choose another data directory to rebuild",
		ErrSchemaMismatch, dataDir, gotFP, wantFP,
	)
}

func initSchema(ctx context.Context, dbPath, initSQL, fingerprint string) error {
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

	if _, err := tx.ExecContext(ctx, initSQL); err != nil {
		return fmt.Errorf("execute %s: %w", initSchemaFileName, err)
	}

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
		metaKeySchemaVersion, fmt.Sprintf("%d", currentSchemaVersion),
	); err != nil {
		return fmt.Errorf("write meta.%s: %w", metaKeySchemaVersion, err)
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
