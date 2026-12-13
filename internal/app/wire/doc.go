// Package wire adapts armari's domain packages together without creating cycles
// or leaking mygo dependencies into domain logic.
//
// It implements River sched job workers, mcpserver.Deps adapters, importer
// store/queue adapters, platform secret storage, SQLite annotation CRUD, and
// runtime reconfiguration of privacy, parser services, embedder, LLM, and MCP
// HTTP transport.
package wire
