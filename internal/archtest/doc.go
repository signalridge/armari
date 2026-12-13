// Package archtest enforces repository-wide architectural boundaries via Go
// AST import analysis: layer direction (transport -> app -> domain -> platform),
// mygo exclusivity, headless dependency closure, op/domain isolation, testkit
// isolation, and pure-Go (no cgo) compliance (M-A-22).
package archtest
