package docjson

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/model"
)

// PageRect matches one {"page": <0-based>, "rect": [x1,y1,x2,y2]} entry stored
// in chunks.rects.
type PageRect struct {
	Page int        `json:"page"`
	Rect model.Rect `json:"rect"`
}

// ParseChunkRects parses the JSON array stored in chunks.rects. Empty strings,
// "null", and "[]" return nil, nil.
func ParseChunkRects(raw string) ([]PageRect, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" || s == "[]" {
		return nil, nil
	}
	var entries []PageRect
	if err := json.Unmarshal([]byte(s), &entries); err != nil {
		return nil, fmt.Errorf("parse chunk rects: %w", err)
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return entries, nil
}

// ChunkLocatorOptions configures BuildChunkLocator for callers with different
// page-fallback and quote-truncation semantics.
type ChunkLocatorOptions struct {
	AttachmentID string
	SHA256       string
	PageStart    *int
	Rects        []PageRect
	Quote        string
	// MaxQuoteRunes trims and truncates Quote to at most this many runes when > 0.
	// When <= 0, Quote is kept verbatim.
	MaxQuoteRunes int
	// FallbackAllRects returns all chunk rects when no rect matches the resolved
	// PageIndex. When false, falling back to Rects[0].Page happens only when
	// PageStart is nil.
	FallbackAllRects bool
}

// BuildChunkLocator constructs a model.Locator from chunk geometry and metadata.
// Content without an AttachmentID (such as abstracts or notes) returns nil.
func BuildChunkLocator(opts ChunkLocatorOptions) *model.Locator {
	if opts.AttachmentID == "" {
		return nil
	}

	pageIndex := 0
	hasPageStart := opts.PageStart != nil && *opts.PageStart >= 0
	if hasPageStart {
		pageIndex = *opts.PageStart
	} else if len(opts.Rects) > 0 && opts.Rects[0].Page >= 0 {
		pageIndex = opts.Rects[0].Page
	}

	var rects []model.Rect
	for _, entry := range opts.Rects {
		if entry.Page == pageIndex {
			rects = append(rects, entry.Rect)
		}
	}
	if len(rects) == 0 && len(opts.Rects) > 0 {
		if opts.FallbackAllRects {
			for _, entry := range opts.Rects {
				rects = append(rects, entry.Rect)
			}
		} else if !hasPageStart {
			pageIndex = opts.Rects[0].Page
			for _, entry := range opts.Rects {
				if entry.Page == pageIndex {
					rects = append(rects, entry.Rect)
				}
			}
		}
	}

	quote := opts.Quote
	if opts.MaxQuoteRunes > 0 {
		quote = truncateRunes(strings.TrimSpace(quote), opts.MaxQuoteRunes)
	}

	return &model.Locator{
		AttachmentID: opts.AttachmentID,
		SHA256:       opts.SHA256,
		PageIndex:    pageIndex,
		Rects:        rects,
		Quote:        quote,
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}
