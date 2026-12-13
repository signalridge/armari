package main

import "fmt"

// parseDockerViewSpecs returns the Settings > Parsers states for the Docker
// "Start parse services" row (spec.md §8.5, P1). The headless fixture has no
// Docker, so each state is seeded as view state through the ui-lint DOM event
// (src/app/uiLintSeed.ts) and cleared again by CleanupJS.
func parseDockerViewSpecs() []ViewSpec {
	seed := func(state string) string {
		return fmt.Sprintf(`(() => {
			for (let i = 0; i < 4; i++) {
				window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
			}
			window.location.hash = '#/settings/parsers';
			let tries = 0;
			const timer = setInterval(() => {
				if (document.querySelector('[data-testid="mineru-section"]')) {
					clearInterval(timer);
					document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'parse-docker', docker: '%s' } }));
					setTimeout(() => document.querySelector('[data-testid="parse-docker-section"]')?.scrollIntoView({ block: 'center' }), 150);
				} else if (++tries > 60) clearInterval(timer);
			}, 50);
		})()`, state)
	}
	clear := `(() => {
		document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'parse-docker-clear' } }));
	})()`
	var specs []ViewSpec
	for _, st := range []string{"available", "starting", "started", "failed", "not-running"} {
		specs = append(specs, ViewSpec{Name: "settings-parsers-docker-" + st, WaitMs: 600, PrepJS: seed(st), CleanupJS: clear})
	}
	return specs
}
