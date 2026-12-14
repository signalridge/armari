// Package migrations embeds the numbered SQLite schema migrations for armari.db
// (starting at 0001_init.sql, followed by contiguous 0002_*.sql, 0003_*.sql, ...).
// Keep already-released migration files immutable and add a new numbered file
// for every schema change so existing databases auto-migrate safely on startup.
package migrations

import "embed"

// FS holds the embedded armari.db SQL migration files.
//
//go:embed *.sql
var FS embed.FS
