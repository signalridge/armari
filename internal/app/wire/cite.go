package wire

import (
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
)

// PaperToCiteEntry converts a model.Paper into a cite.Entry for citation key
// generation and bibliography export.
func PaperToCiteEntry(p model.Paper) cite.Entry {
	return library.PaperToCiteEntry(p)
}

// ExportPapersCitations formats papers in format ("bibtex", "biblatex", "ris", "csl-json").
func ExportPapersCitations(papers []model.Paper, format string) (string, error) {
	entries := make([]cite.Entry, 0, len(papers))
	for _, p := range papers {
		entries = append(entries, library.PaperToCiteEntry(p))
	}
	var (
		b   []byte
		err error
	)
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "bibtex":
		b, err = cite.ExportBibTeX(entries)
	case "biblatex":
		b, err = cite.ExportBibLaTeX(entries)
	case "ris":
		b, err = cite.ExportRIS(entries)
	case "csl-json", "csljson", "csl":
		b, err = cite.ExportCSLJSON(entries)
	default:
		return "", fmt.Errorf("wire: unsupported citation format %q", format)
	}
	if err != nil {
		return "", err
	}
	return string(b), nil
}
