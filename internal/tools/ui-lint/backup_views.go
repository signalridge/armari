package main

import "fmt"

// backupViewSpecs returns the Storage page states for the desktop Backup &
// Restore rows. The headless host has no folder pickers, so the section and
// its confirmation dialog are seeded as view state through the ui-lint DOM
// event (src/app/uiLintSeed.ts) and cleared again by CleanupJS.
func backupViewSpecs() []ViewSpec {
	seed := func(restoreConfirm bool) string {
		return fmt.Sprintf(`(() => {
			for (let i = 0; i < 4; i++) {
				window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
			}
			window.location.hash = '#/settings/storage';
			setTimeout(() => document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', {
				detail: { kind: 'backup', restoreConfirm: %t },
			})), 150);
		})()`, restoreConfirm)
	}
	clear := `(() => {
		document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'backup-clear' } }));
	})()`
	return []ViewSpec{
		{Name: "settings-storage-backup", WaitMs: 400, PrepJS: seed(false), CleanupJS: clear},
		{Name: "settings-storage-restore-confirm", WaitMs: 400, PrepJS: seed(true), CleanupJS: clear},
	}
}
