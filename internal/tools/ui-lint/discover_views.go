package main

// discoverViewSpecs returns extra Discover states. The headless fixture has no
// alphaXiv account, so the row is seeded as view state through the ui-lint DOM
// event (src/app/uiLintSeed.ts) and cleared again by CleanupJS.
func discoverViewSpecs() []ViewSpec {
	return []ViewSpec{{
		// An API key and an OAuth credential are both stored: the row offers "Disconnect OAuth" and "Remove key".
		Name:   "discover-alphaxiv-key-and-oauth",
		WaitMs: 500,
		PrepJS: `(() => {
			for (let i = 0; i < 4; i++) {
				window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
			}
			window.location.hash = '#/discover';
			let tries = 0;
			const timer = setInterval(() => {
				if (document.querySelector('[data-testid="alphaxiv-account"]')) {
					clearInterval(timer);
					document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'connected-key-oauth' } }));
				} else if (++tries > 60) clearInterval(timer);
			}, 50);
		})()`,
		CleanupJS: `(() => {
			document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
		})()`,
	}}
}
