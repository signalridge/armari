// Package devicemigrations embeds the numbered SQLite schema migrations for
// device.db (starting at 0001_init.sql, followed by contiguous 0002_*.sql, ...).
// Keep already-released migration files immutable and add a new numbered file
// for every schema change so existing databases auto-migrate safely on startup.
package devicemigrations

import "embed"

// FS holds the embedded device.db SQL migration files.
//
//go:embed *.sql
var FS embed.FS
