package main

import "fmt"

// searchViewSpecs covers the library search experience: results, passage grouping, a CJK query against
// English papers and the empty state with the match-any chip. Each commits the query like a user (palette, Shift+Enter).
func searchViewSpecs(closeOverlays string) []ViewSpec {
	return []ViewSpec{
		{
			// Search results through the palette's commit path (Shift+Enter), as a user would run it.
			Name:        "library-search-results",
			DesktopOnly: true,
			WaitMs:      1800,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (!input) return;
						input.value = "learning"; input.dispatchEvent(new Event('input', { bubbles: true }));
						setTimeout(() => {
							input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true }));
							
						}, 400);
					}, 300);
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => { const c = document.querySelector('.topbar-search .ui-icon-btn, .win-titlebar-search-compact .ui-icon-btn'); if (c) c.click(); })()`,
		},
		{
			// Search results through the palette's commit path (Shift+Enter), as a user would run it.
			Name:        "library-search-passages",
			DesktopOnly: true,
			WaitMs:      1800,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (!input) return;
						input.value = "learning"; input.dispatchEvent(new Event('input', { bubbles: true }));
						setTimeout(() => {
							input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true }));
							setTimeout(() => { const g = document.querySelector('.topbar [data-seg-value="passage"]'); if (g) g.click(); }, 900);
						}, 400);
					}, 300);
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => { const c = document.querySelector('.topbar-search .ui-icon-btn, .win-titlebar-search-compact .ui-icon-btn'); if (c) c.click(); })()`,
		},
		{
			// Search results through the palette's commit path (Shift+Enter), as a user would run it.
			Name:        "library-search-cjk",
			DesktopOnly: true,
			WaitMs:      1800,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (!input) return;
						input.value = "学习"; input.dispatchEvent(new Event('input', { bubbles: true }));
						setTimeout(() => {
							input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true }));
							
						}, 400);
					}, 300);
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => { const c = document.querySelector('.topbar-search .ui-icon-btn, .win-titlebar-search-compact .ui-icon-btn'); if (c) c.click(); })()`,
		},
		{
			// Search results through the palette's commit path (Shift+Enter), as a user would run it.
			Name:        "library-search-empty",
			DesktopOnly: true,
			WaitMs:      1800,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const btn = document.querySelector('button.cmd-trigger');
					if (btn) btn.click();
					setTimeout(() => {
						const input = document.querySelector('.pal-input');
						if (!input) return;
						input.value = "learn zzqxv"; input.dispatchEvent(new Event('input', { bubbles: true }));
						setTimeout(() => {
							input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true }));
							
						}, 400);
					}, 300);
				}, 80);
			})()`, closeOverlays),
			CleanupJS: `(() => { const c = document.querySelector('.topbar-search .ui-icon-btn, .win-titlebar-search-compact .ui-icon-btn'); if (c) c.click(); })()`,
		},
		{
			// A built-in bucket with no papers explains itself (MCP Added is empty in the fixture library).
			Name:   "library-bucket-mcp-empty",
			WaitMs: 600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const b = document.querySelector('[data-nav-id="bucket-mcp_added"]');
					if (b) b.click();
				}, 120);
			})()`, closeOverlays),
			CleanupJS: `(() => { const b = document.querySelector('[data-nav-id="bucket-all"]'); if (b) b.click(); })()`,
		},
		{
			// Built-in bucket view (unread) with its own empty state or scoped subbar.
			Name:   "library-bucket-unread",
			WaitMs: 600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const b = document.querySelector('[data-nav-id="bucket-unread"]');
					if (b) b.click();
				}, 120);
			})()`, closeOverlays),
			CleanupJS: `(() => { const b = document.querySelector('[data-nav-id="bucket-all"]'); if (b) b.click(); })()`,
		},
		{
			// Built-in bucket view (needs_review) with its own empty state or scoped subbar.
			Name:   "library-bucket-needs-review",
			WaitMs: 600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const b = document.querySelector('[data-nav-id="bucket-needs_review"]');
					if (b) b.click();
				}, 120);
			})()`, closeOverlays),
			CleanupJS: `(() => { const b = document.querySelector('[data-nav-id="bucket-all"]'); if (b) b.click(); })()`,
		},
		{
			// Built-in bucket view (trash) with its own empty state or scoped subbar.
			Name:   "library-bucket-trash",
			WaitMs: 600,
			PrepJS: fmt.Sprintf(`(() => {
				%s;
				if (window.location.hash !== '#/library') window.location.hash = '#/library';
				setTimeout(() => {
					const b = document.querySelector('[data-nav-id="bucket-trash"]');
					if (b) b.click();
				}, 120);
			})()`, closeOverlays),
			CleanupJS: `(() => { const b = document.querySelector('[data-nav-id="bucket-all"]'); if (b) b.click(); })()`,
		},
	}
}
