package main

import "fmt"

// attachmentViewSpecs returns the attachment-row states of the library detail pane
// (changed, missing and linked files with the overflow menu open, and the scanned-PDF
// notice). The headless fixture is a browser where none of these occur, so the desktop
// layout is seeded as view state through the ui-lint DOM event (src/app/uiLintSeed.ts)
// and cleared again by CleanupJS.
func attachmentViewSpecs() []ViewSpec {
	closeOverlays := `(() => {
		const activeDlg = document.querySelector('[role="dialog"], .dialog-panel, .ui-dialog-panel, .ui-drawer-panel');
		if (activeDlg) {
			activeDlg.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		}
		for (let i = 0; i < 4; i++) {
			window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		}
		const scrim = document.querySelector('.ui-dialog-scrim, .ui-drawer-scrim, .scrim, .drawer-scrim');
		if (scrim) scrim.click();
	})()`
	spec := func(name, variant string) ViewSpec {
		return ViewSpec{
			Name:   name,
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"], .vlist > div > div');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
					setTimeout(() => document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'attachment-state', attachment: %s } })), 200);
				}, 60);
			})()`, closeOverlays, jsString(variant)),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'attachment-state-clear' } }));
			})()`,
		}
	}
	return []ViewSpec{
		spec("library-attachment-changed", "changed-menu"),
		spec("library-attachment-missing", "missing-menu"),
		spec("library-attachment-linked", "linked-menu"),
		spec("library-attachment-needs-ocr", "needs-ocr"),
		spec("library-attachment-needs-ocr-service", "needs-ocr-service"),
	}
}
