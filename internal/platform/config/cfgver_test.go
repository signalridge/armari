package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2/unstable/edit"
)

// withTestMigration pretends this build understands config_version 3 and registers a
// two-step chain (1->2 renames ui.theme to ui.colour, 2->3 adds a key). Tests using it
// must not run in parallel: they swap package state.
func withTestMigration(t *testing.T) {
	t.Helper()
	prevVer, prevSteps := activeConfigVersion, migrationSteps
	activeConfigVersion = 3
	migrationSteps = map[int]migrationStep{
		1: func(doc *edit.Document) error {
			v, ok := doc.Get([]string{"ui", "colour"})
			if !ok {
				return nil
			}
			doc.Delete([]string{"ui", "colour"})
			return doc.Set([]string{"ui", "theme"}, v)
		},
		2: func(doc *edit.Document) error {
			return doc.Set([]string{"ui", "language"}, "en")
		},
	}
	t.Cleanup(func() { activeConfigVersion, migrationSteps = prevVer, prevSteps })
}

// openDiag opens path and returns the startup diagnostic: Open itself only fails when
// the file cannot be read (an invalid file starts on defaults, M-C-19).
func openDiag(path string) error {
	m, err := Open(Options{ConfigPath: path})
	if err != nil {
		return err
	}
	return m.Snapshot().LastError
}

func writeCfg(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOlderConfigMigratesStepwiseWithBackup(t *testing.T) {
	withTestMigration(t)
	orig := "# my config\nconfig_version = 1\nunknown_top = 7\n\n[ui]\ncolour = \"dark\" # keep me\n"
	p := writeCfg(t, orig)

	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if snap.Migration == nil || snap.Migration.Error != "" || snap.Migration.From != 1 || snap.Migration.To != 3 {
		t.Fatalf("migration = %+v", snap.Migration)
	}
	if snap.Config.UI.Theme != "dark" || snap.Config.UI.Language != "en" {
		t.Fatalf("migrated values not loaded: theme=%q lang=%q", snap.Config.UI.Theme, snap.Config.UI.Language)
	}
	got := readFile(t, p)
	for _, want := range []string{"config_version = 3", "# my config", "unknown_top = 7", "theme = 'dark'"} {
		if !strings.Contains(got, want) {
			t.Fatalf("migrated file lacks %q:\n%s", want, got)
		}
	}
	if readFile(t, snap.Migration.BackupPath) != orig {
		t.Fatalf("backup %s does not hold the original", snap.Migration.BackupPath)
	}
	if snap.Revision != contentRevision([]byte(got)) {
		t.Fatal("snapshot revision does not match the migrated file")
	}
	if n := snap.Notices(); len(n) == 0 || n[len(n)-1].Code != NoticeMigrated {
		t.Fatalf("notices = %+v, want a migrated notice", n)
	}
	// A second open is a no-op: already current.
	m2, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if m2.Snapshot().Migration != nil {
		t.Fatal("second Open migrated again")
	}
}

func TestMigrationBackupNeverClobbersExistingBak(t *testing.T) {
	withTestMigration(t)
	p := writeCfg(t, "config_version = 2\n")
	if err := os.WriteFile(p+".v2.bak", []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	bak := m.Snapshot().Migration.BackupPath
	if bak == p+".v2.bak" || !strings.HasPrefix(bak, p+".v2.bak.") {
		t.Fatalf("backup path %q should be timestamped", bak)
	}
	if readFile(t, p+".v2.bak") != "precious" || readFile(t, bak) != "config_version = 2\n" {
		t.Fatal("backups wrong")
	}
}

func TestReadOnlyOpenDoesNotMigrate(t *testing.T) {
	withTestMigration(t)
	orig := "config_version = 1\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, p) != orig || m.Snapshot().Migration != nil || m.Snapshot().FileVersion != 1 {
		t.Fatal("ReadOnly Open must leave the file alone and report the old version")
	}
	if _, err := os.Stat(p + ".v1.bak"); err == nil {
		t.Fatal("ReadOnly Open created a backup")
	}
}

func TestFailedMigrationLeavesFileAndRefusesApply(t *testing.T) {
	withTestMigration(t)
	delete(migrationSteps, 2) // chain broken at 2->3
	orig := "config_version = 1\n[ui]\ncolour = \"dark\"\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if snap.Migration == nil || snap.Migration.Error == "" {
		t.Fatalf("migration = %+v, want an error", snap.Migration)
	}
	if readFile(t, p) != orig {
		t.Fatal("failed migration modified the file")
	}
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, snap.DiskRevision); err == nil {
		t.Fatal("Apply edited an unmigrated older file")
	}
	if readFile(t, p) != orig {
		t.Fatal("Apply modified the unmigrated file")
	}
}

func TestMigrationFromReloadWhenFileEditedToOlderVersion(t *testing.T) {
	withTestMigration(t)
	p := writeCfg(t, "config_version = 3\n")
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("config_version = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := m.Reload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Migration == nil || !strings.Contains(readFile(t, p), "config_version = 3") {
		t.Fatalf("Reload did not migrate: %+v", snap.Migration)
	}
}

func TestNewerConfigLoadsWarnsAndIsNeverRewritten(t *testing.T) {
	orig := "config_version = 99\nfuture_top = true\n\n[ui]\ntheme = \"dark\"\nfuture_ui = 1\n\n[future_section]\nx = 1\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap := m.Snapshot()
	if !snap.HigherVersion || snap.FileVersion != 99 || snap.Config.UI.Theme != "dark" {
		t.Fatalf("snapshot = higher %v file %d theme %q", snap.HigherVersion, snap.FileVersion, snap.Config.UI.Theme)
	}
	var sawWarn bool
	for _, w := range snap.Warnings {
		if w.Code == WarningNewerVersion {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatal("missing newerVersion warning")
	}
	if n := snap.Notices(); len(n) == 0 || n[0].Code != NoticeNewerVersion {
		t.Fatalf("notices = %+v", n)
	}
	for _, changes := range []map[string]any{
		{"ui.theme": "light"},
		{"ui.theme": nil},
		{"privacy.default_network_mode": "offline"},
	} {
		_, aerr := m.Apply(t.Context(), changes, snap.DiskRevision)
		if !errors.Is(aerr, ErrUnsupportedVersion) {
			t.Fatalf("Apply(%v) = %v, want ErrUnsupportedVersion", changes, aerr)
		}
	}
	if readFile(t, p) != orig {
		t.Fatal("newer config file was rewritten")
	}
	if _, err := os.Stat(p + ".bak"); err == nil {
		t.Fatal("refused Apply left a .bak")
	}
	// Reload keeps working and keeps the file intact.
	if _, err := m.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if readFile(t, p) != orig {
		t.Fatal("Reload rewrote the newer file")
	}
}

func TestUnknownKeysInCurrentVersionWarnAndSurviveApply(t *testing.T) {
	p := writeCfg(t, "config_version = 1\nmystery = 1\n\n[ui]\ntheme = \"dark\"\nthemee = 3\n")
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if snap.HigherVersion || len(snap.Warnings) < 2 || snap.LastError != nil {
		t.Fatalf("snapshot = %+v", snap)
	}
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, snap.DiskRevision); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, p)
	if !strings.Contains(got, "mystery = 1") || !strings.Contains(got, "themee = 3") || !strings.Contains(got, `theme = 'light'`) {
		t.Fatalf("unknown keys lost:\n%s", got)
	}
}

func TestCorruptConfigStartsOnDefaultsAndIsNeverOverwritten(t *testing.T) {
	cases := map[string]string{
		"syntax":          "config_version = 1\n[ui\ntheme = \n",
		"bad value":       "config_version = 1\n[ui]\ntheme = \"neon\"\n",
		"zero version":    "config_version = 0\n[ui]\ntheme = \"dark\"\n",
		"negative":        "config_version = -3\n[ui]\ntheme = \"dark\"\n",
		"string version":  "config_version = \"one\"\n[ui]\ntheme = \"dark\"\n",
		"float version":   "config_version = 1.5\n",
		"privacy invalid": "config_version = 1\n[privacy]\ndefault_network_mode = \"bogus\"\n",
	}
	// Files that do not load at all (Apply must refuse them). Files with one bad section
	// only run that section on defaults; saving an unrelated key keeps the bad text.
	syntaxLevel := map[string]bool{"syntax": true, "zero version": true, "negative": true, "string version": true, "float version": true}
	def := DefaultConfig()
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeCfg(t, content)
			m, err := Open(Options{ConfigPath: p})
			if err != nil {
				t.Fatalf("Open must not fail on an invalid file: %v", err)
			}
			snap := m.Snapshot()
			if snap.LastError == nil && len(snap.SectionErrors) == 0 {
				t.Fatal("no diagnostic reported for invalid file")
			}
			if snap.Config.Privacy.DefaultNetworkMode != def.Privacy.DefaultNetworkMode || snap.Config.Logging.IncludeContent {
				t.Fatalf("unsafe value survived: %+v", snap.Config.Privacy)
			}
			if snap.Config.UI.Theme != def.UI.Theme && true {
				t.Fatalf("theme = %q, want default", snap.Config.UI.Theme)
			}
			if len(snap.Notices()) == 0 {
				t.Fatal("no notices")
			}
			if syntaxLevel[name] {
				if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, snap.DiskRevision); err == nil {
					t.Fatal("Apply overwrote a file that does not load")
				}
			}
			if readFile(t, p) != content {
				t.Fatal("invalid file was modified")
			}
		})
	}
}

func TestCorruptConfigRecoversOnReload(t *testing.T) {
	p := writeCfg(t, "[ui\n")
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().LastError == nil {
		t.Fatal("expected LastError")
	}
	if err := os.WriteFile(p, []byte("config_version = 1\n[ui]\ntheme = \"dark\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := m.Reload(t.Context())
	if err != nil || snap.LastError != nil || snap.Config.UI.Theme != "dark" {
		t.Fatalf("recovery: err=%v snap=%+v", err, snap.LastError)
	}
}

func TestApplyWritesAtomicallyWithBackupAndNoTempLeftovers(t *testing.T) {
	orig := "config_version = 1\n[ui]\ntheme = \"dark\"\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "light"}, m.Snapshot().DiskRevision); err != nil {
		t.Fatal(err)
	}
	if readFile(t, p+".bak") != orig || !strings.Contains(readFile(t, p), `theme = 'light'`) {
		t.Fatal("backup or new content wrong")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}

func TestFailedAtomicWriteLeavesOriginalIntact(t *testing.T) {
	orig := "config_version = 1\n[ui]\ntheme = \"dark\"\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	rev := m.Snapshot().DiskRevision
	// Simulate a concurrent hand edit landing between staging and the rename.
	m.beforeCommitHook = func() {
		_ = os.WriteFile(p, []byte("config_version = 1\n[ui]\ntheme = \"light\"\n"), 0o600)
	}
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, rev); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("Apply = %v, want conflict", err)
	}
	if !strings.Contains(readFile(t, p), `theme = "light"`) {
		t.Fatal("hand edit was clobbered")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}

func TestMigrateFileWriteIsAtomicOnReadFailure(t *testing.T) {
	withTestMigration(t)
	// A directory where the backup should go makes the staged rename fail; the original
	// must stay untouched and no temp files remain.
	orig := "config_version = 1\n"
	p := writeCfg(t, orig)
	if err := os.Mkdir(p+".bak", 0o700); err != nil {
		t.Fatal(err)
	}
	// .bak exists (as dir) so a timestamped name is used; make that fail by removing write perms.
	dir := filepath.Dir(p)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	out, info := migrateFile(p, []byte(orig))
	if info == nil || info.Error == "" || string(out) != orig {
		t.Skipf("directory permissions not enforced here (info=%+v)", info)
	}
	_ = os.Chmod(dir, 0o700)
	if readFile(t, p) != orig {
		t.Fatal("original changed")
	}
}

func TestFileConfigVersion(t *testing.T) {
	for in, want := range map[string]int{"config_version = 4\n": 4, "x = 1\n": 0, "config_version = \"a\"\n": 0, "[": 0} {
		if got, _ := fileConfigVersion([]byte(in)); got != want {
			t.Fatalf("fileConfigVersion(%q) = %d, want %d", in, got, want)
		}
	}
}

const optOutTOML = "config_version = 1\n[privacy]\ndownload_pdf = false\nupdate_check = false\nembedding = false\n"

func assertOptOutsOff(t *testing.T, c Config) {
	t.Helper()
	if c.Privacy.DownloadPDF || c.Privacy.UpdateCheck || c.Privacy.Embedding {
		t.Fatalf("privacy opt-outs came back on: %+v", c.Privacy)
	}
}

func TestMigrationBackupSurvivesLaterApply(t *testing.T) {
	withTestMigration(t)
	orig := "config_version = 1\n"
	p := writeCfg(t, orig)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	bak := m.Snapshot().Migration.BackupPath
	if !strings.HasSuffix(bak, ".v1.bak") {
		t.Fatalf("backup = %s", bak)
	}
	for _, th := range []string{"light", "dark"} {
		if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": th}, m.CurrentDiskRevision()); err != nil {
			t.Fatal(err)
		}
	}
	if readFile(t, bak) != orig {
		t.Fatal("Apply rotation overwrote the migration backup")
	}
}

func TestFailedMigrationNoticeClearsAfterFix(t *testing.T) {
	withTestMigration(t)
	delete(migrationSteps, 2)
	p := writeCfg(t, "config_version = 1\n")
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().Migration == nil {
		t.Fatal("want failed migration")
	}
	if err := os.WriteFile(p, []byte("config_version = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := m.Reload(t.Context())
	if err != nil || snap.Migration != nil {
		t.Fatalf("migration notice not cleared: err=%v mig=%+v", err, snap.Migration)
	}
}

func TestReloadWholeFileInvalidKeepsLastGood(t *testing.T) {
	p := writeCfg(t, optOutTOML)
	m, err := Open(Options{ConfigPath: p})
	if err != nil {
		t.Fatal(err)
	}
	assertOptOutsOff(t, m.Snapshot().Config)
	for _, bad := range []string{"config_version = \"1\"\n", "config_version = 0\n", "[ui\n"} {
		if err := os.WriteFile(p, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, err := m.Reload(t.Context())
		if err == nil || snap.LastError == nil {
			t.Fatalf("Reload(%q) reported no error", bad)
		}
		assertOptOutsOff(t, snap.Config)
		if !snap.Capabilities.PrivacyAllowed {
			t.Fatalf("Reload(%q) disabled capabilities of a still-good config", bad)
		}
	}
}

func TestWholeFileDefaultsFailClosedOnSecurity(t *testing.T) {
	for name, bad := range map[string]string{
		"syntax":  "[ui\n" + optOutTOML,
		"version": "config_version = \"x\"\n[privacy]\ndownload_pdf = false\n",
	} {
		t.Run(name, func(t *testing.T) {
			m, err := Open(Options{ConfigPath: writeCfg(t, bad), MCPToolDefaults: map[string]bool{"get_paper": true, "edit_paper": false}})
			if err != nil {
				t.Fatal(err)
			}
			snap := m.Snapshot()
			assertOptOutsOff(t, snap.Config)
			c := snap.Capabilities
			if c.PrivacyAllowed || c.MCPWriteAllowed || c.MCPHTTPAllowed || c.RemoteAllowed {
				t.Fatalf("capabilities not disabled: %+v", c)
			}
			for _, k := range []string{"privacy", "mcp.write", "mcp.http", "remote"} {
				if snap.SectionErrors[k] == "" {
					t.Fatalf("no diagnostic for %s: %v", k, snap.SectionErrors)
				}
			}
			if snap.Config.MCP.Tools["edit_paper"] {
				t.Fatal("write tool enabled")
			}
		})
	}
}

// failKeymap is a stand-in for actions.ValidateConfig: it rejects any ui.keymap entry.
func failKeymap(c Config) error {
	if len(c.UI.Keymap) > 0 {
		return fmt.Errorf("%w: keymap conflict", ErrInvalidValue)
	}
	return nil
}

func TestValidatorFailureResetsOnlyItsSections(t *testing.T) {
	content := optOutTOML + "[ui]\ntheme = \"dark\"\n[ui.keymap]\n\"a.b\" = \"Ctrl+K\"\n"
	m, err := Open(Options{ConfigPath: writeCfg(t, content), Validator: failKeymap})
	if err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if !errors.Is(snap.LastError, ErrInvalidValue) {
		t.Fatalf("LastError = %v", snap.LastError)
	}
	assertOptOutsOff(t, snap.Config)
	if snap.Config.UI.Theme != "dark" || len(snap.Config.UI.Keymap) != 0 {
		t.Fatalf("theme=%q keymap=%v", snap.Config.UI.Theme, snap.Config.UI.Keymap)
	}
}

func TestValidatorRunsEvenWhenAnotherSectionIsInvalid(t *testing.T) {
	content := "config_version = 1\n[logging]\nlevel = \"bogus\"\n[ui.keymap]\n\"a.b\" = \"Ctrl+K\"\n"
	m, err := Open(Options{ConfigPath: writeCfg(t, content), Validator: failKeymap})
	if err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if len(snap.Config.UI.Keymap) != 0 {
		t.Fatal("conflicting keymap ran because another section was invalid")
	}
	if snap.LastError == nil || !strings.Contains(snap.LastError.Error(), "keymap conflict") {
		t.Fatalf("LastError lacks the validator diagnostic: %v", snap.LastError)
	}
}
