// Package device manages the device-local SQLite state database (device.db)
// stored in the application data directory.
//
// It persists library registry bindings, per-(library, purpose, origin)
// outbound approvals, PAT/OAuth token hashes, periodic quota counters, window
// geometry states, and bounded-retention security audit logs. device.db is
// excluded from library backups and follows the pre-1.0 single-script schema
// fingerprint rule (returning ErrSchemaMismatch without deleting or modifying
// incompatible files).
package device
