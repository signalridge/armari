package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// TreeReader provides read-only access to the files of a sync tree (a git
// commit, a directory on disk, or an in-memory map).
type TreeReader interface {
	ListFiles() ([]string, error)
	ReadFile(relPath string) ([]byte, bool, error)
}

// MapTreeReader implements TreeReader over an in-memory map of slash paths to bytes.
type MapTreeReader struct {
	Files map[string][]byte
}

// ListFiles returns all file paths sorted lexicographically.
func (m *MapTreeReader) ListFiles() ([]string, error) {
	paths := make([]string, 0, len(m.Files))
	for p := range m.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// ReadFile returns the bytes at relPath if present.
func (m *MapTreeReader) ReadFile(relPath string) ([]byte, bool, error) {
	if m == nil || m.Files == nil {
		return nil, false, nil
	}
	b, ok := m.Files[relPath]
	return b, ok, nil
}

// ParseSnapshot reads all sync metadata, global files, and paper bundles from tree.
func ParseSnapshot(tree TreeReader) (*SyncDirSnapshot, error) {
	snap := &SyncDirSnapshot{
		Meta:   ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: make(map[string]*SyncPaperBundle),
	}
	if tree == nil {
		return snap, nil
	}
	files, err := tree.ListFiles()
	if err != nil {
		return nil, err
	}

	if raw, ok, err := tree.ReadFile("armari.json"); err != nil {
		return nil, err
	} else if ok {
		if err := decodeJSONUseNumber(raw, &snap.Meta); err != nil {
			return nil, fmt.Errorf("parse armari.json: %w", err)
		}
	}

	if raw, ok, err := tree.ReadFile("collections.json"); err != nil {
		return nil, err
	} else if ok {
		if err := decodeJSONUseNumber(raw, &snap.Collections); err != nil {
			return nil, fmt.Errorf("parse collections.json: %w", err)
		}
	}

	if raw, ok, err := tree.ReadFile("tags.json"); err != nil {
		return nil, err
	} else if ok {
		if err := decodeJSONUseNumber(raw, &snap.Tags); err != nil {
			return nil, fmt.Errorf("parse tags.json: %w", err)
		}
	}

	if raw, ok, err := tree.ReadFile("smart-filters.json"); err != nil {
		return nil, err
	} else if ok {
		if err := decodeJSONUseNumber(raw, &snap.SmartFilters); err != nil {
			return nil, fmt.Errorf("parse smart-filters.json: %w", err)
		}
	}

	if raw, ok, err := tree.ReadFile("extraction-schemas.json"); err != nil {
		return nil, err
	} else if ok {
		if err := decodeJSONUseNumber(raw, &snap.ExtractionSchemas); err != nil {
			return nil, fmt.Errorf("parse extraction-schemas.json: %w", err)
		}
	}

	// Group paper files under papers/<shard>/<paper_id>/...
	for _, p := range files {
		if _, err := ValidateSyncRelPath(p); err != nil {
			return nil, fmt.Errorf("invalid sync tree path %q: %w", p, err)
		}
		if !strings.HasPrefix(p, "papers/") {
			continue
		}
		parts := strings.Split(p, "/")
		if len(parts) < 4 {
			continue
		}
		if err := ValidateSyncID(parts[1]); err != nil {
			return nil, fmt.Errorf("invalid paper shard in %q: %w", p, err)
		}
		paperID := parts[2]
		if err := ValidateSyncID(paperID); err != nil {
			return nil, fmt.Errorf("invalid paper id in %q: %w", p, err)
		}
		rest := strings.Join(parts[3:], "/")
		bundle := snap.Papers[paperID]
		if bundle == nil {
			bundle = &SyncPaperBundle{
				Annotations:     make(map[string]SyncAnnotation),
				ExtractionEdits: make(map[string]map[string]SyncExtractionEdit),
				Notes:           make(map[string]SyncNote),
			}
			snap.Papers[paperID] = bundle
		}

		switch {
		case rest == "paper.json":
			raw, ok, err := tree.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := decodeJSONUseNumber(raw, &bundle.Paper); err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
				if bundle.Paper.ID == "" {
					bundle.Paper.ID = paperID
				}
				if err := ValidateSyncID(bundle.Paper.ID); err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
				if bundle.Paper.ID != paperID {
					return nil, fmt.Errorf("parse %s: paper id %q does not match path id %q", p, bundle.Paper.ID, paperID)
				}
				for _, att := range bundle.Paper.Attachments {
					if att.LinkMode == model.LinkManaged && strings.TrimSpace(att.Path) != "" {
						if _, err := ValidateSyncRelPath(att.Path); err != nil {
							return nil, fmt.Errorf("parse %s: attachment %s: %w", p, att.ID, err)
						}
					}
				}
			}
		case rest == "annotations.json":
			raw, ok, err := tree.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if ok && len(bytes.TrimSpace(raw)) > 0 {
				if err := decodeJSONUseNumber(raw, &bundle.Annotations); err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
			}
		case rest == "extraction-edits.json":
			raw, ok, err := tree.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if ok && len(bytes.TrimSpace(raw)) > 0 {
				if err := decodeJSONUseNumber(raw, &bundle.ExtractionEdits); err != nil {
					return nil, fmt.Errorf("parse %s: %w", p, err)
				}
			}
		case strings.HasPrefix(rest, "notes/") && strings.HasSuffix(rest, ".md"):
			noteFile := strings.TrimPrefix(rest, "notes/")
			if strings.Contains(noteFile, "/") {
				continue
			}
			noteID := strings.TrimSuffix(noteFile, ".md")
			if err := ValidateSyncID(noteID); err != nil {
				return nil, fmt.Errorf("invalid note id in %q: %w", p, err)
			}
			raw, ok, err := tree.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if ok {
				note := ParseNoteFile(paperID, noteID, raw)
				if err := ValidateSyncID(note.ID); err != nil {
					return nil, fmt.Errorf("parse %s: invalid note id: %w", p, err)
				}
				bundle.Notes[note.ID] = note
			}
		}
	}

	// Remove empty paper placeholders that had no paper.json (e.g. stray files).
	for pid, b := range snap.Papers {
		if b.Paper.ID == "" {
			delete(snap.Papers, pid)
		}
	}

	return snap, nil
}

func decodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}
