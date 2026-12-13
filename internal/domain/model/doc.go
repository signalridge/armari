// Package model holds the plain cross-domain data types shared by two or more
// packages: papers, creators, attachments, annotations, locators, jobs,
// search hits, open-access provenance, and service status. It has no business
// state or external dependencies and imports only the Go standard library so
// every layer can share these types without import cycles.
//
// Field names follow migrations/0001_init.sql; JSON tags follow the shapes
// the frontend and MCP clients see (spec.md §5.6, §5.7, §9.2, §11.2).
//
// Placement rule: types belong in concept-named files here only when shared by
// at least two non-model packages. Single-package types belong in their owning
// package; op request/response views belong in internal/app/ops.
package model
