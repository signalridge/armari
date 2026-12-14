package main

import "fmt"

// DefaultViewSpecs returns the full list of views and modal states covered by ui-lint.
//
// paperID opens the reader and graph states; annotatedPaperID is the paper carrying the seeded
// annotations, so the reader's annotations state renders the sidebar tab strip with a count badge.
func DefaultViewSpecs(paperID, annotatedPaperID string) []ViewSpec {
	pid := jsString(paperID)
	annotatedPid := jsString(annotatedPaperID)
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
	specs := []ViewSpec{
		{
			Name:   "library-list",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"], .vlist > div > div');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
				}, 60);
			})()`, closeOverlays),
		},
		{
			Name:        "library-sidebar-collapsed",
			DesktopOnly: true,
			WaitMs:      250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const collapseBtn = document.querySelector('nav.rail .rail-top button.ui-icon-btn, nav.rail .rail-top button.icon-btn');
					if (collapseBtn) collapseBtn.click();
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const expandBtn = document.querySelector('header.topbar button.ui-icon-btn, header.topbar > button.icon-btn:first-child');
				if (expandBtn && !document.querySelector('nav.rail')) expandBtn.click();
			})()`,
		},
		{
			Name:   "library-table",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const tableBtn = document.querySelector('.topbar [data-seg-value="table"]');
					if (tableBtn) tableBtn.click();
				}, 60);
			})()`, closeOverlays),
		},
		{
			// Retraction badges (comfortable rows: retracted, concern) and the detail banner. The fixture
			// papers are not retracted, so the flag is seeded as view state.
			Name:   "library-retraction",
			WaitMs: 400,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"], .vlist > div > div');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
					setTimeout(() => document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'retraction' } })), 150);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'retraction-clear' } }));
			})()`,
		},
		{
			Name:   "library-retraction-table",
			WaitMs: 400,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const tableBtn = document.querySelector('.topbar [data-seg-value="table"]');
					if (tableBtn) tableBtn.click();
					setTimeout(() => document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'retraction' } })), 150);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'retraction-clear' } }));
			})()`,
		},
		{
			Name:   "library-card-tab",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						const cardTab = document.querySelector('.insp-tabs [data-tab-id="card"]');
						if (cardTab) cardTab.click();
					}, 60);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const infoTab = document.querySelector('.insp-tabs [data-tab-id="info"]');
				if (infoTab) infoTab.click();
			})()`,
		},
		{
			// Card tab with a failed extraction: the headless fixtures run without an LLM provider, so the
			// failure banner is seeded through the ui-lint DOM event (src/app/uiLintSeed.ts).
			Name:   "library-card-failure",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						const cardTab = document.querySelector('.insp-tabs [data-tab-id="card"]');
						if (cardTab) cardTab.click();
						setTimeout(() => {
							document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', {
								detail: { kind: 'card-extract-error' },
							}));
						}, 120);
					}, 60);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'card-extract-error-clear' } }));
				const infoTab = document.querySelector('.insp-tabs [data-tab-id="info"]');
				if (infoTab) infoTab.click();
			})()`,
		},
		{
			Name:   "library-detail-actions",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow && !document.querySelector('.insp-title')) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						document.querySelectorAll('.insp-body').forEach((el) => { el.scrollTop = el.scrollHeight; });
					}, 120);
				}, 60);
			})()`, closeOverlays),
		},
		{
			Name:   "subscriptions-create",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/subscriptions';
				setTimeout(() => {
					const btn = document.querySelector('header.topbar button.ui-btn-primary');
					if (btn && !document.querySelector('.subs-form-name')) btn.click();
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const btn = document.querySelector('header.topbar button.ui-btn-primary');
				if (btn && document.querySelector('.subs-form-name')) btn.click();
			})()`,
		},
		{
			Name:       "library-detail-drawer",
			NarrowOnly: true,
			WaitMs:     250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
				}, 60);
			})()`, closeOverlays),
		},
		{
			Name:   "reader",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
			})()`, closeOverlays, pid),
		},
		{
			Name:   "reader-thumbnails",
			WaitMs: 900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="thumbnails"]');
					if (tab) { clearInterval(timer); tab.click(); }
					else {
						// Narrow widths start with the overlay sidebar closed: open it through the toolbar toggle.
						const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
						if (toggle && tries > 4 && tries %% 10 === 5) toggle.click();
						if (++tries > 60) clearInterval(timer);
					}
				}, 50);
			})()`, closeOverlays, pid),
			CleanupJS: `(() => {
				const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="outline"]');
				if (tab) tab.click();
				// Narrow widths: put the overlay sidebar back to its closed default.
				if (window.innerWidth <= 760 && tab) {
					const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
					if (toggle) toggle.click();
				}
			})()`,
		},
		{
			Name:   "reader-annotations",
			WaitMs: 900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="annotations"]');
					if (tab) { clearInterval(timer); tab.click(); }
					else {
						// Narrow widths start with the overlay sidebar closed: open it through the toolbar toggle.
						const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
						if (toggle && tries > 4 && tries %% 10 === 5) toggle.click();
						if (++tries > 60) clearInterval(timer);
					}
				}, 50);
			})()`, closeOverlays, annotatedPid),
			CleanupJS: `(() => {
				const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="outline"]');
				if (tab) tab.click();
				// Narrow widths: put the overlay sidebar back to its closed default.
				if (window.innerWidth <= 760 && tab) {
					const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
					if (toggle) toggle.click();
				}
			})()`,
		},
		{
			// Outline with the Attention paper on page 4, where two entries start: only one is marked current.
			Name:   "reader-outline-active",
			WaitMs: 1200,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const input = document.querySelector('.reader-page-input');
					if (input && document.querySelector('.reader-outline-btn')) {
						clearInterval(timer);
						input.value = '4';
						input.dispatchEvent(new Event('change', { bubbles: true }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays, pid),
		},
		{
			// The tool hint lives in the status bar, scoped to the tab where the tool was picked.
			Name:   "reader-highlight-tool",
			WaitMs: 900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const btn = document.querySelector('[data-action="reader-tool-highlight"]');
					if (btn) { clearInterval(timer); btn.click(); }
					else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays, pid),
			CleanupJS: `(() => {
				const btn = document.querySelector('[data-action="reader-tool-select"]');
				if (btn) btn.click();
			})()`,
		},
		{
			// The paper colour menu replaces the silent two-state toggle; it only exists in the wide toolbar.
			Name:     "reader-paper-menu",
			WideOnly: true,
			WaitMs:   900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const btn = document.querySelector('[data-action="reader-paper-menu"]');
					if (btn) { clearInterval(timer); btn.click(); }
					else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays, pid),
			CleanupJS: `(() => {
				const btn = document.querySelector('[data-action="reader-paper-menu"][aria-expanded="true"]');
				if (btn) btn.click();
			})()`,
		},
		{
			// The Edit comment dialog: textarea focused, Cmd/Ctrl+Enter saves.
			Name:   "reader-annotation-edit",
			WaitMs: 900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/reader/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="annotations"]');
					const card = document.querySelector('.reader-ann-card');
					if (card) { clearInterval(timer); card.click(); }
					else if (tab) tab.click();
					else {
						const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
						if (toggle && tries > 4 && tries %% 10 === 5) toggle.click();
					}
					if (++tries > 80) clearInterval(timer);
				}, 50);
			})()`, closeOverlays, annotatedPid),
			CleanupJS: `(() => {
				window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
				const tab = document.querySelector('.reader-sidebar-tabs [data-tab-id="outline"]');
				if (tab) tab.click();
				if (window.innerWidth <= 760 && tab) {
					const toggle = document.querySelector('[data-action="toggle-reader-sidebar"]');
					if (toggle) toggle.click();
				}
			})()`,
		},
		{
			Name:   "graph",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph/' + encodeURIComponent(%s);
			})()`, closeOverlays, pid),
		},
		{
			Name:   "graph-map-multiyear",
			WaitMs: 1200,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph';
				let tries = 0;
				const timer = setInterval(() => {
					const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
					const sw = document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]');
					const seg = document.querySelector('header.topbar [data-seg-value="map"]');
					if (filterBtn && !sw) {
						filterBtn.click();
					} else if (sw && seg) {
						clearInterval(timer);
						if (sw.getAttribute('aria-checked') !== 'true') sw.click();
						seg.click();
						if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
					} else if (++tries > 40) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
				if (filterBtn && !document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]')) filterBtn.click();
				setTimeout(() => {
					const sw = document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]');
					if (sw && sw.getAttribute('aria-checked') === 'true') sw.click();
					const seg = document.querySelector('header.topbar [data-seg-value="map"]');
					if (seg) seg.click();
					if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
				}, 60);
			})()`,
		},
		{
			Name:   "graph-timeline-multiyear",
			WaitMs: 1200,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph';
				let tries = 0;
				const timer = setInterval(() => {
					const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
					const sw = document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]');
					const seg = document.querySelector('header.topbar [data-seg-value="timeline"]');
					if (filterBtn && !sw) {
						filterBtn.click();
					} else if (sw && seg) {
						clearInterval(timer);
						if (sw.getAttribute('aria-checked') !== 'true') sw.click();
						seg.click();
						if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
					} else if (++tries > 40) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
				if (filterBtn && !document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]')) filterBtn.click();
				setTimeout(() => {
					const sw = document.querySelector('[data-testid="graph-include-unmatched"] [role="switch"]');
					if (sw && sw.getAttribute('aria-checked') === 'true') sw.click();
					const seg = document.querySelector('header.topbar [data-seg-value="map"]');
					if (seg) seg.click();
					if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
				}, 60);
			})()`,
		},
		{
			// Seeds the graph on a corpus paper that has no fixture citation edges
			// (YOLO, or the last listed paper) so the "No cached citation edges" card
			// renders next to a lone seed node and is checked for overlap.
			Name:   "graph-no-edges",
			WaitMs: 1500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph';
				let tries = 0;
				const timer = setInterval(() => {
					const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
					const sel = document.querySelector('.graph-seed-select select');
					if (filterBtn && !sel) {
						filterBtn.click();
					} else if (sel && sel.options.length > 1) {
						clearInterval(timer);
						const opts = Array.from(sel.options).filter((o) => o.value);
						const pick = opts.find((o) => /look once|1506\.02640/i.test(o.text)) || opts[opts.length - 1];
						if (pick) {
							sel.value = pick.value;
							sel.dispatchEvent(new Event('change', { bubbles: true }));
							if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
							// Press Fit once the lone seed is laid out: the fitted seed sits mid-canvas.
							setTimeout(() => {
								const fit = document.querySelector('.graph-controls button[aria-label][title]:last-of-type');
								if (fit) fit.click();
							}, 500);
						}
					} else if (++tries > 40) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
		},
		{
			// Timeline of a lone seed without edges: the empty citation axis (ticks, "log scale") is not drawn.
			Name:   "graph-timeline-no-edges",
			WaitMs: 1500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph';
				let tries = 0;
				const timer = setInterval(() => {
					const filterBtn = document.querySelector('header.topbar [data-action="graph-filters"]');
					const sel = document.querySelector('.graph-seed-select select');
					const seg = document.querySelector('header.topbar [data-seg-value="timeline"]');
					if (filterBtn && !sel) {
						filterBtn.click();
					} else if (sel && seg && sel.options.length > 1) {
						clearInterval(timer);
						const opts = Array.from(sel.options).filter((o) => o.value);
						const pick = opts.find((o) => /look once|1506\.02640/i.test(o.text)) || opts[opts.length - 1];
						if (pick) {
							sel.value = pick.value;
							sel.dispatchEvent(new Event('change', { bubbles: true }));
						}
						seg.click();
						if (filterBtn && filterBtn.getAttribute('aria-expanded') === 'true') filterBtn.click();
					} else if (++tries > 40) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const seg = document.querySelector('header.topbar [data-seg-value="map"]');
				if (seg) seg.click();
			})()`,
		},
		{
			// The expand dialog as an offline library renders it: privacy warning, approval-gated
			// providers and a disabled Run button. The headless fixture runs offline, so no seed is needed.
			Name:   "graph-expand-offline",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph/' + encodeURIComponent(%s);
				let tries = 0;
				const timer = setInterval(() => {
					const btn = document.querySelector('[data-action="graph-expand"]');
					if (btn && !btn.disabled) { clearInterval(timer); btn.click(); }
					else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays, pid),
		},
		{
			Name:   "graph-unknown-paper",
			WaitMs: 400,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/graph/' + encodeURIComponent('00000000-0000-7000-8000-000000000000');
			})()`, closeOverlays),
		},
		{
			Name:     "library-needs-review",
			WideOnly: true,
			WaitMs:   400,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const item = document.querySelector('.rail-scroll [data-nav-id="bucket-needs_review"]');
					if (item) item.click();
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const all = document.querySelector('.rail-scroll [data-nav-id="bucket-all"]');
				if (all) all.click();
			})()`,
		},
		{
			Name:   "library-notes-tab",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					// The seeded notes and annotations live on the second paper, the only member of the second folder.
					const folder = [...document.querySelectorAll('.rail-tree-node .ui-nav-item')].find((el) => el.textContent.includes('Transformers'));
					if (folder) folder.click();
					setTimeout(() => {
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						const tab = document.querySelector('.insp-tabs [data-tab-id="notes"]');
						if (tab) tab.click();
					}, 80);
					}, 120);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const infoTab = document.querySelector('.insp-tabs [data-tab-id="info"]');
				if (infoTab) infoTab.click();
				const all = document.querySelector('.rail-scroll [data-nav-id="bucket-all"]');
				if (all) all.click();
			})()`,
		},
		{
			// Notes tab with a draft typed in: the inline composer reveals its "New Note" action only then.
			Name:   "library-notes-compose",
			WaitMs: 900,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					const folder = [...document.querySelectorAll('.rail-tree-node .ui-nav-item')].find((el) => el.textContent.includes('Transformers'));
					if (folder) folder.click();
					setTimeout(() => {
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						const tab = document.querySelector('.insp-tabs [data-tab-id="notes"]');
						if (tab) tab.click();
						setTimeout(() => {
							const ta = document.getElementById('insp-note-composer');
							if (ta) {
								ta.value = 'Draft: compare the patch-size ablation against the appendix table.';
								ta.dispatchEvent(new Event('input', { bubbles: true }));
							}
						}, 120);
					}, 80);
					}, 120);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const ta = document.getElementById('insp-note-composer');
				if (ta) {
					ta.value = '';
					ta.dispatchEvent(new Event('input', { bubbles: true }));
				}
				const infoTab = document.querySelector('.insp-tabs [data-tab-id="info"]');
				if (infoTab) infoTab.click();
				const all = document.querySelector('.rail-scroll [data-nav-id="bucket-all"]');
				if (all) all.click();
			})()`,
		},
		{
			Name:   "library-annotations-tab",
			WaitMs: 300,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const listBtn = document.querySelector('.topbar [data-seg-value="list"]');
					if (listBtn) listBtn.click();
					// The seeded notes and annotations live on the second paper, the only member of the second folder.
					const folder = [...document.querySelectorAll('.rail-tree-node .ui-nav-item')].find((el) => el.textContent.includes('Transformers'));
					if (folder) folder.click();
					setTimeout(() => {
					const firstRow = document.querySelector('.ui-list-item, .list-row, .vlist [role="option"]');
					if (firstRow) firstRow.click();
					const inspToggle = document.querySelector('[data-action="toggle-inspector"], header.topbar button.ui-icon-btn:last-of-type, header.topbar > button.icon-btn:last-of-type');
					if (inspToggle && window.innerWidth < 1100 && !document.querySelector('aside.inspector.is-drawer, .ui-drawer-panel')) inspToggle.click();
					setTimeout(() => {
						const tab = document.querySelector('.insp-tabs [data-tab-id="annotations"]');
						if (tab) tab.click();
					}, 80);
					}, 120);
				}, 60);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const infoTab = document.querySelector('.insp-tabs [data-tab-id="info"]');
				if (infoTab) infoTab.click();
				const all = document.querySelector('.rail-scroll [data-nav-id="bucket-all"]');
				if (all) all.click();
			})()`,
		},
		{
			Name:   "discover",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/discover'; })()`, closeOverlays),
		},
		{
			// Partial results with one source pending and one failed: needs a slow source, which the fixture does not have.
			Name:   "discover-progress",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('.disc-sources')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-progress' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-progress-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-connected",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'connected-oauth' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-api-key",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'connected-key' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-expired",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'expired' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-connecting",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'connecting' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-key-form",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'key-form' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			// alphaXiv account row in a state the fixture cannot reach (no account, no browser): seeded as view state.
			Name:   "discover-alphaxiv-read-only",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/discover';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="alphaxiv-account"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv', state: 'read-only' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'discover-alphaxiv-clear' } }));
			})()`,
		},
		{
			Name:   "subscriptions",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/subscriptions'; })()`, closeOverlays),
		},
		{
			Name:   "jobs",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/jobs'; })()`, closeOverlays),
		},
		{
			Name:   "quick-paste",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/quick-paste'; })()`, closeOverlays),
		},
		{
			Name:   "settings-general",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings'; })()`, closeOverlays),
		},
		{
			Name:   "settings-language",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/language'; })()`, closeOverlays),
		},
		{
			Name:   "settings-privacy",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/privacy'; })()`, closeOverlays),
		},
		{
			// Offline mode: the per-feature network switches are suspended (disabled, with an explanation)
			// instead of showing ON beside "Offline". The web host cannot change the library's network mode
			// (the fixture runs no_upstream), so the mode is seeded as view state; the cleanup restores it.
			Name:   "settings-privacy-offline",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/privacy';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('.set-switch-grid')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'privacy-offline' } }));
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'privacy-offline-clear' } }));
			})()`,
		},
		{
			// An address that is not a full http(s) URL gets a localized inline hint under the approvals
			// form, not the backend's raw "unsupported scheme" toast. Driven through the real form.
			Name:   "settings-approvals-url-error",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/privacy';
				let tries = 0;
				const timer = setInterval(() => {
					const line = document.querySelector('[data-testid="approvals-form"]');
					if (line) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'approvals-rows' } }));
						const input = line.querySelector('input');
						input.value = 'export.arxiv.org';
						input.dispatchEvent(new Event('input', { bubbles: true }));
						Array.from(line.querySelectorAll('button')).pop().click();
						setTimeout(() => { document.querySelectorAll('.set-table-wrap').forEach((e) => { e.style.display = 'none'; }); (line.closest('section') || line).scrollIntoView({ block: 'start' }); }, 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				const input = document.querySelector('[data-testid="approvals-form"] input');
				if (input) { input.value = ''; input.dispatchEvent(new Event('input', { bubbles: true })); }
				document.querySelectorAll('.set-table-wrap').forEach((e) => { e.style.display = ''; });
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'approvals-rows-clear' } }));
			})()`,
		},
		{
			// Approval rows in every state: granted (Revoke), revoked (Approve again), long origin.
			Name:   "settings-approvals-rows",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/privacy';
				let tries = 0;
				const timer = setInterval(() => {
					const line = document.querySelector('[data-testid="approvals-form"]');
					if (line) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'approvals-rows' } }));
						setTimeout(() => { document.querySelectorAll('.set-table-wrap').forEach((e) => { e.style.display = 'none'; }); (document.querySelector('[data-testid="approvals-form"]')?.closest('section') || document.body).scrollIntoView({ block: 'start' }); }, 150);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.querySelectorAll('.set-table-wrap').forEach((e) => { e.style.display = ''; });
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'approvals-rows-clear' } }));
			})()`,
		},
		{
			// An operation error toast with its technical detail opened.
			Name:   "toast-error-details",
			WaitMs: 700,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings';
				setTimeout(() => {
					document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'toast-error' } }));
					setTimeout(() => document.querySelector('.toast-details summary')?.click(), 150);
				}, 300);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'toast-clear' } }));
			})()`,
		},
		{
			Name:   "settings-parsers",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/parsers'; })()`, closeOverlays),
		},
		{
			// MinerU cloud mode: the whole-PDF upload warning, the missing token and the missing approval.
			// The fixture has no MinerU account, so the mode is seeded as view state; the cleanup restores it.
			Name:   "settings-parsers-mineru-cloud",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/parsers';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="mineru-section"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud', mineru: 'needs-setup' } }));
						setTimeout(() => document.querySelector('[data-testid="mineru-section"]')?.scrollIntoView({ block: 'start' }), 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud-clear' } }));
			})()`,
		},
		{
			Name:   "settings-parsers-mineru-cloud-ready",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/parsers';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="mineru-section"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud', mineru: 'ready' } }));
						setTimeout(() => document.querySelector('[data-testid="mineru-section"]')?.scrollIntoView({ block: 'start' }), 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud-clear' } }));
			})()`,
		},
		{
			// PaddleOCR as a service the user runs: address and the capabilities its probe reported.
			Name:   "settings-parsers-paddleocr-local",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/parsers';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="paddleocr-section"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr', paddleocr: 'local' } }));
						setTimeout(() => document.querySelector('[data-testid="paddleocr-section"]')?.scrollIntoView({ block: 'start' }), 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr-clear' } }));
			})()`,
		},
		{
			// PaddleOCR on AI Studio before setup: the whole-PDF upload warning, the missing token and the missing approval.
			Name:   "settings-parsers-paddleocr-cloud",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/parsers';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="paddleocr-section"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr', paddleocr: 'cloud-needs-setup' } }));
						setTimeout(() => document.querySelector('[data-testid="paddleocr-section"]')?.scrollIntoView({ block: 'start' }), 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr-clear' } }));
			})()`,
		},
		{
			// PaddleOCR on AI Studio fully set up: token set, origin approved, capabilities listed.
			Name:   "settings-parsers-paddleocr-cloud-ready",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/parsers';
				let tries = 0;
				const timer = setInterval(() => {
					if (document.querySelector('[data-testid="paddleocr-section"]')) {
						clearInterval(timer);
						document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr', paddleocr: 'cloud-ready' } }));
						setTimeout(() => document.querySelector('[data-testid="paddleocr-section"]')?.scrollIntoView({ block: 'start' }), 100);
					} else if (++tries > 60) clearInterval(timer);
				}, 50);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'paddleocr-clear' } }));
			})()`,
		},
		{
			Name:   "settings-storage",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/storage'; })()`, closeOverlays),
		},
		{
			Name:   "settings-mcp",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/mcp'; })()`, closeOverlays),
		},
		{
			// Local MCP policy with write and private-visible switched on, so the
			// private warning and the enabled switches are audited in both themes.
			Name:   "settings-mcp-policy-on",
			WaitMs: 500,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/mcp';
				setTimeout(() => {
					for (const id of ['mcp-policy-write', 'mcp-policy-private']) {
						const sw = document.querySelector('[data-testid="' + id + '"] button[role="switch"]');
						if (sw && sw.getAttribute('aria-checked') !== 'true') sw.click();
					}
				}, 250);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				for (const id of ['mcp-policy-write', 'mcp-policy-private']) {
					const sw = document.querySelector('[data-testid="' + id + '"] button[role="switch"]');
					if (sw && sw.getAttribute('aria-checked') === 'true') sw.click();
				}
			})()`,
		},
		{
			Name:   "settings-remote",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/remote'; })()`, closeOverlays),
		},
		{
			Name:   "settings-secrets",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => { %s; window.location.hash = '#/settings/secrets'; })()`, closeOverlays),
		},
		{
			// A configured slot is seeded (the headless fixture has none) and its Clear button opens the confirmation.
			Name:   "settings-secrets-clear-confirm",
			WaitMs: 400,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				window.location.hash = '#/settings/secrets';
				setTimeout(() => {
					document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud', mineru: 'ready' } }));
					setTimeout(() => document.querySelector('.set-entry .ui-btn-danger')?.click(), 120);
				}, 150);
			})()`, closeOverlays),
			CleanupJS: `(() => {
				document.dispatchEvent(new CustomEvent('armari:ui-lint-seed', { detail: { kind: 'mineru-cloud-clear' } }));
			})()`,
		},
		{
			Name:   "dialog-import",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('header.topbar button.ui-btn-primary, .topbar button.ui-btn-primary, header.topbar button.btn-primary');
					if (btn) btn.click();
				}, 80);
			})()`, closeOverlays),
		},
		{
			Name:   "dialog-export",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('[data-action="open-export"], header.topbar button.ui-btn-secondary, .topbar button.ui-btn-secondary, header.topbar button.btn-secondary');
					if (btn) btn.click();
				}, 80);
			})()`, closeOverlays),
		},
		{
			// The headless web host cannot switch libraries (library.switch is
			// desktop-only), so the real menu never renders here. This state
			// injects the same markup the status-bar library switcher produces
			// (menuPopover items: checked radio item with count line, disabled
			// item with reason line, ruled "settings" item) above the status bar
			// so the menu styles are audited in every locale, size and theme.
			Name:   "library-switcher-menu",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					document.getElementById('ui-lint-library-menu')?.remove();
					const bar = document.querySelector('footer.statusbar');
					const trigger = bar && bar.querySelector('.st-btn');
					if (!bar || !trigger) return;
					const name = (trigger.querySelector('.st-lib-name') || trigger).textContent.trim();
					const settingsLabel = name + ' settings';
					const check = '<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M20 6 9 17l-5-5"/></svg>';
					const item = (label, desc, o) => '<button type="button" role="' + (o.radio ? 'menuitemradio' : 'menuitem') + '"' + (o.radio ? ' aria-checked="' + (o.checked ? 'true' : 'false') + '"' : '') + ' class="ui-menu-item' + (desc ? ' has-description' : '') + (o.rule ? ' has-rule' : '') + '"' + (o.disabled ? ' aria-disabled="true"' : '') + '><span class="ui-menu-check">' + (o.checked ? check : '') + '</span><span class="ui-menu-label">' + label + (desc ? '<span class="ui-menu-desc ui-truncate ui-truncate-1">' + desc + '</span>' : '') + '</span></button>';
					const menu = document.createElement('div');
					menu.id = 'ui-lint-library-menu';
					menu.className = 'ui-menu';
					menu.setAttribute('role', 'menu');
					menu.setAttribute('popover', 'manual');
					menu.setAttribute('aria-label', trigger.getAttribute('aria-label') || name);
					menu.style.position = 'fixed';
					const r = trigger.getBoundingClientRect();
					menu.style.left = Math.max(8, Math.round(r.left)) + 'px';
					menu.style.bottom = Math.round(window.innerHeight - r.top + 4) + 'px';
					menu.innerHTML = item(name, '12', { radio: true, checked: true }) + item(name + ' 2', '3', { radio: true }) + item(name + ' 3', 'Unavailable', { radio: true, disabled: true }) + item(settingsLabel, '', { rule: true });
					document.body.appendChild(menu);
					try { menu.showPopover(); } catch (e) { /* popover API unavailable: still audited as a fixed menu */ }
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => { document.getElementById('ui-lint-library-menu')?.remove(); })()`,
		},
		{
			// Passage hits from annotations: location badge, long quote windowed around the match, highlight on the original text.
			Name:   "dialog-palette-annotation-long",
			WaitMs: 1600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					else window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', metaKey: true, ctrlKey: true, bubbles: true }));
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (input) { input.value = "equivariance"; input.dispatchEvent(new Event('input', { bubbles: true })); }
					}, 300);
				}, 80);
			})()`, closeOverlays),
		},
		{
			// Passage hits from annotations: location badge, long quote windowed around the match, highlight on the original text.
			Name:   "dialog-palette-annotation-cjk",
			WaitMs: 1600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					else window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', metaKey: true, ctrlKey: true, bubbles: true }));
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (input) { input.value = "卷积网络"; input.dispatchEvent(new Event('input', { bubbles: true })); }
					}, 300);
				}, 80);
			})()`, closeOverlays),
		},
		{
			Name:   "dialog-palette",
			WaitMs: 250,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					else window.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', metaKey: true, ctrlKey: true, bubbles: true }));
				}, 80);
			})()`, closeOverlays),
		},
	}
	return append(specs, searchViewSpecs(closeOverlays)...)
}
