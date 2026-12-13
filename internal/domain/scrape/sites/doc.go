// Package sites implements armari's data-driven publisher-site scraping: the
// embedded site spec table (sites.json), the Zotero-style embedded-metadata
// extractors, the CSS-subset DOM helpers, and the per-site translators that
// enhance parsed HTML or fetch citation exports.
//
// It builds on domain/scrape only through the small surface in
// scrape/siteapi.go (Patch, ScrapeError and a handful of text/HTTP helpers),
// so domain/scrape itself has no knowledge of individual sites.
package sites
