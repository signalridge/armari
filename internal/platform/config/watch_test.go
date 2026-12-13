package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchHandEditLiveReloadAndBrokenFilePreservation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initial := `[ui]
theme = "light"
language = "en"

[privacy]
default_network_mode = "identifiers_only"
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	m, err := Open(Options{
		ConfigPath: cfgPath,
		Debounce:   20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = m.Close() }()

	if err := m.StartWatch(t.Context()); err != nil {
		t.Fatalf("StartWatch: %v", err)
	}

	// 1. Hand-edit valid update via atomic rename (like vim/editors do).
	validEdit := `[ui]
theme = "dark"
language = "zh-Hans"

[privacy]
default_network_mode = "identifiers_only"
`
	if err := atomicWriteForTest(cfgPath, []byte(validEdit)); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, m, 3*time.Second, func() bool {
		s := m.Snapshot()
		return s.Config.UI.Theme == "dark" && s.Config.UI.Language == "zh-Hans" && s.LastError == nil
	})

	// 2. Hand-edit broken TOML syntax: must keep lastGood (dark, 16), surface error,
	// and NEVER overwrite the broken file on disk.
	brokenTOML := `[ui]
theme = "unclosed
`
	if err := os.WriteFile(cfgPath, []byte(brokenTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, m, 3*time.Second, func() bool {
		return m.LastError() != nil
	})
	snapAfterBroken := m.Snapshot()
	if snapAfterBroken.Config.UI.Theme != "dark" || snapAfterBroken.Config.UI.Language != "zh-Hans" {
		t.Fatalf("lastGood lost after broken syntax: %+v", snapAfterBroken.Config.UI)
	}
	diskBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskBytes) != brokenTOML {
		t.Fatalf("broken file was overwritten:\ngot:\n%s\nwant:\n%s", string(diskBytes), brokenTOML)
	}

	// 3. Syntactically valid edit with BOTH bad privacy mode AND invalid ui.language:
	// must keep lastGood ordinary values (language=zh-Hans), apply security shutdown
	// (PrivacyAllowed=false, DefaultNetworkMode=offline), and surface both diagnostics.
	mixedBad := `[ui]
theme = "dark"
language = "bad lang"

[privacy]
default_network_mode = "invalid_mode"
`
	if err := os.WriteFile(cfgPath, []byte(mixedBad), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, m, 3*time.Second, func() bool {
		err := m.LastError()
		return err != nil && strings.Contains(err.Error(), "ui.language") && strings.Contains(err.Error(), "privacy")
	})
	snapMixed := m.Snapshot()
	if snapMixed.Config.UI.Language != "zh-Hans" {
		t.Fatalf("lastGood language = %q after invalid edit, want zh-Hans", snapMixed.Config.UI.Language)
	}
	if snapMixed.Capabilities.PrivacyAllowed || snapMixed.Config.Privacy.DefaultNetworkMode != NetworkOffline {
		t.Fatalf("security shutdown not enforced when ordinary field invalid: cap=%+v privacy=%+v", snapMixed.Capabilities, snapMixed.Config.Privacy)
	}

	// 4. Fix UI while keeping privacy error: clears LastError, updates UI, keeps privacy disabled.
	fixedWithBadPrivacy := `[ui]
theme = "system"
language = "ja"

[privacy]
default_network_mode = "invalid_mode"
`
	if err := os.WriteFile(cfgPath, []byte(fixedWithBadPrivacy), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, m, 3*time.Second, func() bool {
		s := m.Snapshot()
		return s.LastError == nil && s.Config.UI.Theme == "system" && s.Config.UI.Language == "ja"
	})
	s := m.Snapshot()
	if s.Capabilities.PrivacyAllowed || s.Config.Privacy.DefaultNetworkMode != NetworkOffline {
		t.Fatalf("expected privacy disabled fail-closed, got cap=%+v privacy=%+v", s.Capabilities, s.Config.Privacy)
	}
	if !s.Capabilities.MCPWriteAllowed {
		t.Fatalf("other capabilities should remain allowed: %+v", s.Capabilities)
	}
}

func TestWatchRestartAfterContextCancelAndPreWatchEdit(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'light'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath, Debounce: 15 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	// Edit made between Open and StartWatch must be reconciled when StartWatch returns.
	if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'dark'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithCancel(t.Context())
	if err := m.StartWatch(ctx1); err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot().Config.UI.Theme; got != "dark" {
		t.Fatalf("edit between Open and StartWatch missed: got %q, want dark", got)
	}

	// Cancel watch context, wait briefly, then call StartWatch again with a fresh ctx.
	cancel1()
	time.Sleep(40 * time.Millisecond)
	if err := m.StartWatch(t.Context()); err != nil {
		t.Fatalf("second StartWatch: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte("[ui]\ntheme = 'system'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, m, 3*time.Second, func() bool {
		return m.Snapshot().Config.UI.Theme == "system"
	})
}

func waitForCondition(t *testing.T, m *Manager, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap := m.Snapshot()
	t.Fatalf("condition not met within %s (lastErr=%v, snap=%+v)", timeout, m.LastError(), snap)
}

func atomicWriteForTest(path string, data []byte) error {
	tmp, err := stageTempFile(path, data, 0o600)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
