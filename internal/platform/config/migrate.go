package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable/edit"
)

// activeConfigVersion is the config_version this build understands. It always equals
// CurrentConfigVersion outside tests, which swap it to exercise the migration chain.
var activeConfigVersion = CurrentConfigVersion

// migrationStep upgrades the document from config_version N to N+1. It edits only the
// keys the format change touches (comments, key order and unknown keys are kept by the
// in-place editor) and must not set config_version: the framework does that.
type migrationStep func(doc *edit.Document) error

// migrationSteps is the registry of format steps keyed by the version they upgrade
// from. Pre-1.0 there are no steps (spec M-C-19: no shims for past formats); the
// framework exists so the first post-1.0 format change only registers one entry.
var migrationSteps = map[int]migrationStep{}

// MigrationInfo describes a migration attempted when config.toml was loaded.
type MigrationInfo struct {
	From       int    `json:"from"`
	To         int    `json:"to"`
	BackupPath string `json:"backupPath,omitempty"`
	// Error is set when the migration could not be completed; the file is then left
	// exactly as it was.
	Error string `json:"error,omitempty"`
}

// fileConfigVersion reads the top-level config_version of data. ok is false when the
// file does not parse, has no version, or the value is not an integer.
func fileConfigVersion(data []byte) (v int, ok bool) {
	var raw struct {
		ConfigVersion *int64 `toml:"config_version"`
	}
	if err := toml.Unmarshal(data, &raw); err != nil || raw.ConfigVersion == nil {
		return 0, false
	}
	return int(*raw.ConfigVersion), true
}

// migrateBytes runs the registered steps from -> to (one version at a time) and
// returns the upgraded document.
func migrateBytes(data []byte, from, to int) ([]byte, error) {
	doc, err := edit.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config: parse TOML for migration: %w", err)
	}
	for v := from; v < to; v++ {
		step, ok := migrationSteps[v]
		if !ok {
			return nil, fmt.Errorf("config: no migration step from config_version %d to %d", v, v+1)
		}
		if err := step(doc); err != nil {
			return nil, fmt.Errorf("config: migrate config_version %d -> %d: %w", v, v+1, err)
		}
		if err := doc.Set([]string{"config_version"}, int64(v+1)); err != nil {
			return nil, fmt.Errorf("config: set config_version %d: %w", v+1, err)
		}
	}
	return doc.Bytes(), nil
}

// migrationBackupPath returns config.toml.v<from>.bak (never the .bak that Apply rotates
// on every save), with a UTC timestamp appended when that name is taken.
func migrationBackupPath(path string, from int, now time.Time) string {
	bak := fmt.Sprintf("%s.v%d.bak", path, from)
	if _, err := os.Lstat(bak); errors.Is(err, os.ErrNotExist) {
		return bak
	}
	base := bak + "." + now.UTC().Format("20060102T150405Z")
	cand := base
	for i := 1; ; i++ {
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
		cand = fmt.Sprintf("%s.%d", base, i)
	}
}

// migrateFile upgrades an older config.toml in place: it backs the original up, writes
// the upgraded file through a temp file + atomic rename and returns the bytes now on
// disk. It returns (data, nil) when nothing needs migrating. A file that does not parse
// is never touched. On failure the file is untouched and info.Error is set.
func migrateFile(path string, data []byte) ([]byte, *MigrationInfo) {
	from, ok := fileConfigVersion(data)
	if !ok || from <= 0 || from >= activeConfigVersion {
		return data, nil
	}
	info := &MigrationInfo{From: from, To: activeConfigVersion}
	fail := func(err error) ([]byte, *MigrationInfo) {
		info.Error = err.Error()
		return data, info
	}

	migrated, err := migrateBytes(data, from, activeConfigVersion)
	if err != nil {
		return fail(err)
	}
	// The result must still parse and carry the target version before it replaces anything.
	if v, ok := fileConfigVersion(migrated); !ok || v != activeConfigVersion {
		return fail(fmt.Errorf("config: migrated file does not carry config_version %d", activeConfigVersion))
	}

	bakPath := migrationBackupPath(path, from, time.Now())
	tmpBak, err := stageTempFile(bakPath, data, 0o600)
	if err != nil {
		return fail(fmt.Errorf("config: stage migration backup: %w", err))
	}
	defer func() { _ = os.Remove(tmpBak) }()
	tmpCfg, err := stageTempFile(path, migrated, 0o600)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.Remove(tmpCfg) }()

	// Another process (or the user) may have changed the file since it was read; then the
	// next reload decides again from the new content.
	if cur, rerr := os.ReadFile(path); rerr != nil || !bytes.Equal(cur, data) {
		if rerr != nil {
			return fail(fmt.Errorf("config: re-read before migration: %w", rerr))
		}
		return cur, nil
	}
	if err := os.Rename(tmpBak, bakPath); err != nil {
		return fail(fmt.Errorf("config: commit migration backup: %w", err))
	}
	if err := os.Rename(tmpCfg, path); err != nil {
		return fail(fmt.Errorf("config: commit migrated config: %w", err))
	}
	info.BackupPath = filepath.Clean(bakPath)
	return migrated, info
}

// Notice is a user-facing diagnostic about config.toml. Message is English for logs and
// stderr; the desktop UI maps Code to a localized string.
type Notice struct {
	Code    string `json:"code"`
	Level   string `json:"level"` // "info", "warn" or "error"
	Message string `json:"message"`
}

// Notice codes.
const (
	NoticeNewerVersion    = "newerVersion"
	NoticeLoadError       = "loadError"
	NoticeSectionDisabled = "sectionDisabled"
	NoticeMigrated        = "migrated"
	NoticeMigrationFailed = "migrationFailed"
)

// Notices lists what the user should be told about the loaded file, most severe first
// within each group. It is empty for a healthy file.
func (s Snapshot) Notices() []Notice {
	var out []Notice
	if s.LastError != nil {
		out = append(out, Notice{
			Code:  NoticeLoadError,
			Level: "error",
			Message: fmt.Sprintf("config.toml is invalid; the affected settings run on built-in defaults and the file was not modified (%s): %v",
				s.Path, s.LastError),
		})
	}
	secs := make([]string, 0, len(s.SectionErrors))
	for sec := range s.SectionErrors {
		secs = append(secs, sec)
	}
	sort.Strings(secs)
	for _, sec := range secs {
		out = append(out, Notice{
			Code:    NoticeSectionDisabled,
			Level:   "error",
			Message: fmt.Sprintf("config.toml [%s] is invalid; the matching capability is disabled: %s", sec, s.SectionErrors[sec]),
		})
	}
	if s.HigherVersion {
		out = append(out, Notice{
			Code:  NoticeNewerVersion,
			Level: "warn",
			Message: fmt.Sprintf("config.toml was written by a newer armari (config_version %d, this build supports %d); unknown settings are ignored and the file will not be modified",
				s.FileVersion, activeConfigVersion),
		})
	}
	if m := s.Migration; m != nil {
		if m.Error != "" {
			out = append(out, Notice{
				Code:    NoticeMigrationFailed,
				Level:   "error",
				Message: fmt.Sprintf("config.toml migration from config_version %d to %d failed and the file was left unchanged: %s", m.From, m.To, m.Error),
			})
		} else {
			out = append(out, Notice{
				Code:    NoticeMigrated,
				Level:   "info",
				Message: fmt.Sprintf("config.toml was upgraded from config_version %d to %d; the previous file is kept at %s", m.From, m.To, m.BackupPath),
			})
		}
	}
	return out
}
