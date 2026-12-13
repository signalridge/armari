// Package migrations embeds the pre-1.0 SQLite schema initialization script
// (0001_init.sql). Before 1.0, schema changes are made directly in 0001_init.sql
// without adding incremental migrations.
package migrations

import "embed"

// FS holds the embedded SQL schema file (0001_init.sql).
//
//go:embed *.sql
var FS embed.FS
