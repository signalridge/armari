// Package secret manages credential storage, status probing, and configuration
// secret-reference resolution across desktop keychain, environment variables,
// read-only credential files, explicit opt-in plaintext files, and memory.
//
// Transport layers expose only write/delete/status operations via Service; raw
// secret retrieval is restricted to internal backend callers via Store.
package secret
