package importer

import "errors"

// Outcome describes the per-item result of an import operation.
type Outcome string

const (
	OutcomeCreated   Outcome = "created"
	OutcomeDuplicate Outcome = "duplicate"
	OutcomeFailed    Outcome = "failed"
)

// Sentinel errors returned by import parsing and classification helpers.
var (
	ErrInvalidIdentifier = errors.New("importer: unrecognized DOI, arXiv or PubMed identifier")
	ErrUnsupportedFormat = errors.New("importer: unsupported bibliography format")
	ErrNoRecognizedInput = errors.New("importer: no DOI, arXiv ID, or bibliography entries found")
)

// ImportOptions carries paper metadata options applied when constructing
// model.Paper records from parsed bibliography entries.
type ImportOptions struct {
	Private      bool
	CollectionID string
	TagIDs       []string
}

// BibFormat identifies a supported bibliography serialization format.
type BibFormat string

const (
	BibFormatAuto    BibFormat = ""
	BibFormatBibTeX  BibFormat = "bibtex"
	BibFormatRIS     BibFormat = "ris"
	BibFormatEndNote BibFormat = "endnote"
	BibFormatCSLJSON BibFormat = "csl-json"
)
