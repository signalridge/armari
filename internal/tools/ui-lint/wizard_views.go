package main

import "fmt"

// wizardViewSpecs returns the first-run wizard states. The headless fixtures
// always have a library, so the wizard is opened over the app through the
// ui-lint DOM event (src/app/uiLintSeed.ts) and closed again by CleanupJS.
// They live apart from DefaultViewSpecs so the page list and the wizard evolve
// independently.
func wizardViewSpecs() []ViewSpec {
	open := func(step string, withError, withCloud bool) string {
		return fmt.Sprintf(`(() => {
			document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', {
				detail: { kind: 'wizard-open', step: %s, wizardError: %t, wizardCloud: %t },
			}));
		})()`, jsString(step), withError, withCloud)
	}
	closeWizard := `(() => {
		document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'wizard-close' } }));
	})()`
	return []ViewSpec{
		{Name: "wizard-network", WaitMs: 250, PrepJS: open("network", false, false), CleanupJS: closeWizard},
		{Name: "wizard-library", WaitMs: 250, PrepJS: open("library", false, false), CleanupJS: closeWizard},
		{Name: "wizard-library-error", WaitMs: 250, PrepJS: open("library", true, false), CleanupJS: closeWizard},
		{Name: "wizard-library-cloud", WaitMs: 250, PrepJS: open("library", false, true), CleanupJS: closeWizard},
		{Name: "wizard-done", WaitMs: 250, PrepJS: open("done", false, false), CleanupJS: closeWizard},
	}
}
