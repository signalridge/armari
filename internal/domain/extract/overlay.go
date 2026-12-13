package extract

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// Edit represents one row in the extraction_edits table (spec.md §5.2, §10.5).
type Edit struct {
	PaperID       string          `json:"paper_id"`
	SchemaID      string          `json:"schema_id"`
	Path          string          `json:"path"`
	Op            string          `json:"op"` // set | remove | add
	Value         json.RawMessage `json:"value,omitempty"`
	SchemaVersion int             `json:"schema_version"`
	Locator       *model.Locator  `json:"locator,omitempty"`
	UpdatedAt     int64           `json:"updated_at"`
}

// ItemAnnotation summarizes edit and version-compatibility status for one path
// after overlaying user edits onto machine extraction results (spec.md §10.5).
type ItemAnnotation struct {
	Path                  string `json:"path"`
	Edited                bool   `json:"edited,omitempty"`
	Confirmed             bool   `json:"confirmed,omitempty"`
	FromPreviousVersion   bool   `json:"from_previous_version,omitempty"`
	SchemaVersionMismatch bool   `json:"schema_version_mismatch,omitempty"`
	EditSchemaVersion     int    `json:"edit_schema_version,omitempty"`
}

// ApplyOverlay merges user edits from extraction_edits onto machine extraction
// data and evidence without mutating the machine inputs (spec.md §10.5).
func ApplyOverlay(machineData json.RawMessage, machineEvidence []Evidence, machineSchemaVersion int, edits []Edit) (json.RawMessage, []Evidence, []ItemAnnotation, error) {
	dataMap := make(map[string]any)
	if len(machineData) > 0 {
		if err := json.Unmarshal(machineData, &dataMap); err != nil {
			return nil, nil, nil, fmt.Errorf("extract: unmarshal machine data: %w", err)
		}
	}

	evidenceOut := make([]Evidence, len(machineEvidence))
	for i, ev := range machineEvidence {
		cp := ev
		if ev.Locator != nil {
			locCopy := *ev.Locator
			if len(ev.Locator.Rects) > 0 {
				locCopy.Rects = append([]model.Rect(nil), ev.Locator.Rects...)
			}
			cp.Locator = &locCopy
		}
		evidenceOut[i] = cp
	}

	if len(edits) == 0 {
		outBytes, err := json.Marshal(dataMap)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("extract: marshal overlaid data: %w", err)
		}
		return json.RawMessage(outBytes), evidenceOut, nil, nil
	}

	sortedEdits := make([]Edit, len(edits))
	copy(sortedEdits, edits)
	sort.SliceStable(sortedEdits, func(i, j int) bool {
		oi, oj := opOrder(sortedEdits[i].Op), opOrder(sortedEdits[j].Op)
		if oi != oj {
			return oi < oj
		}
		if sortedEdits[i].UpdatedAt != sortedEdits[j].UpdatedAt {
			return sortedEdits[i].UpdatedAt < sortedEdits[j].UpdatedAt
		}
		return sortedEdits[i].Path < sortedEdits[j].Path
	})

	annByPath := make(map[string]*ItemAnnotation)
	markAnnotation := func(path string, schemaVer int, fn func(*ItemAnnotation)) {
		ann, ok := annByPath[path]
		if !ok {
			ann = &ItemAnnotation{Path: path}
			annByPath[path] = ann
		}
		if machineSchemaVersion > 0 && schemaVer > 0 && schemaVer != machineSchemaVersion {
			ann.SchemaVersionMismatch = true
			ann.EditSchemaVersion = schemaVer
		}
		fn(ann)
	}

	for _, ed := range sortedEdits {
		pp, err := ParsePath(ed.Path)
		if err != nil {
			continue
		}

		switch ed.Op {
		case "add":
			val, hasVal, err := decodeEditValue(ed.Value)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("extract: decode edit value for %q: %w", ed.Path, err)
			}
			if hasVal {
				applyAdd(dataMap, pp, val)
				annPath := canonicalItemOrFieldPath(pp)
				markAnnotation(annPath, ed.SchemaVersion, func(a *ItemAnnotation) {
					a.Edited = true
				})
			}
			if ed.Locator != nil {
				applyConfirmEvidence(&evidenceOut, ed.Path, pp, ed.Locator)
				markAnnotation(canonicalItemOrFieldPath(pp), ed.SchemaVersion, func(a *ItemAnnotation) {
					a.Confirmed = true
				})
			}

		case "set":
			val, hasVal, err := decodeEditValue(ed.Value)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("extract: decode edit value for %q: %w", ed.Path, err)
			}
			if hasVal {
				fromPrev := applySet(dataMap, pp, val)
				annPath := canonicalItemOrFieldPath(pp)
				markAnnotation(annPath, ed.SchemaVersion, func(a *ItemAnnotation) {
					a.Edited = true
					if fromPrev {
						a.FromPreviousVersion = true
					}
				})
			}
			if ed.Locator != nil {
				applyConfirmEvidence(&evidenceOut, ed.Path, pp, ed.Locator)
				markAnnotation(canonicalItemOrFieldPath(pp), ed.SchemaVersion, func(a *ItemAnnotation) {
					a.Confirmed = true
				})
			}

		case "remove":
			var val any
			var hasVal bool
			if len(ed.Value) > 0 {
				val, hasVal, _ = decodeEditValue(ed.Value)
			}
			applyRemove(dataMap, &evidenceOut, pp, val, hasVal)
			markAnnotation(canonicalItemOrFieldPath(pp), ed.SchemaVersion, func(a *ItemAnnotation) {
				a.Edited = true
			})
		}
	}

	outBytes, err := json.Marshal(dataMap)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("extract: marshal overlaid data: %w", err)
	}

	annList := make([]ItemAnnotation, 0, len(annByPath))
	for _, a := range annByPath {
		annList = append(annList, *a)
	}
	sort.Slice(annList, func(i, j int) bool {
		return annList[i].Path < annList[j].Path
	})

	return json.RawMessage(outBytes), evidenceOut, annList, nil
}

func opOrder(op string) int {
	switch op {
	case "add":
		return 0
	case "set":
		return 1
	case "remove":
		return 2
	default:
		return 3
	}
}

func decodeEditValue(raw json.RawMessage) (any, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false, nil
	}
	var val any
	if err := json.Unmarshal(raw, &val); err != nil {
		return nil, false, err
	}
	return val, true, nil
}

func canonicalItemOrFieldPath(pp ParsedPath) string {
	if pp.HasKey {
		return FormatKeyPath(pp.Field, pp.Key, "")
	}
	return pp.Field
}

func applyAdd(data map[string]any, pp ParsedPath, val any) {
	arr, _ := data[pp.Field].([]any)
	switch v := val.(type) {
	case map[string]any:
		cloned := cloneJSONMap(v)
		k, _ := cloned["k"].(string)
		if pp.HasKey {
			k = pp.Key
		} else if strings.TrimSpace(k) == "" {
			k = itemStableKey(cloned, nil)
		}
		if k != "" {
			cloned["k"] = k
			if idx := findIndexByKey(arr, k); idx >= 0 {
				arr[idx] = cloned
				data[pp.Field] = arr
				return
			}
		}
		data[pp.Field] = append(arr, cloned)
	case string:
		data[pp.Field] = appendStringUnique(arr, v)
	}
}

func appendStringUnique(arr []any, v string) []any {
	norm := strings.TrimSpace(v)
	for _, existing := range arr {
		if s, ok := existing.(string); ok && strings.EqualFold(strings.TrimSpace(s), norm) {
			return arr
		}
	}
	return append(arr, v)
}

func applySet(data map[string]any, pp ParsedPath, val any) (fromPreviousVersion bool) {
	if !pp.HasKey && !pp.HasIndex {
		if pp.SubField != "" {
			sub, _ := data[pp.Field].(map[string]any)
			if sub == nil {
				sub = make(map[string]any)
			}
			sub[pp.SubField] = val
			data[pp.Field] = sub
			return false
		}
		data[pp.Field] = val
		return false
	}

	arr, _ := data[pp.Field].([]any)
	if pp.HasKey {
		idx := findIndexByKey(arr, pp.Key)
		if idx < 0 {
			// Key not found in new machine extraction: keep as standalone item marked
			// from_previous_version (spec.md §10.5).
			item := make(map[string]any)
			if pp.SubField == "" {
				if obj, ok := val.(map[string]any); ok {
					item = cloneJSONMap(obj)
				}
			} else {
				item[pp.SubField] = val
			}
			item["k"] = pp.Key
			data[pp.Field] = append(arr, item)
			return true
		}

		obj, ok := arr[idx].(map[string]any)
		if !ok {
			obj = map[string]any{"k": pp.Key}
		}
		if pp.SubField == "" {
			if newObj, ok := val.(map[string]any); ok {
				obj = cloneJSONMap(newObj)
				obj["k"] = pp.Key
			}
		} else {
			obj[pp.SubField] = val
		}
		arr[idx] = obj
		data[pp.Field] = arr
		return false
	}

	if pp.HasIndex && pp.Index >= 0 && pp.Index < len(arr) {
		if pp.SubField == "" {
			arr[pp.Index] = val
		} else if obj, ok := arr[pp.Index].(map[string]any); ok {
			obj[pp.SubField] = val
			arr[pp.Index] = obj
		}
		data[pp.Field] = arr
	}
	return false
}

func applyRemove(data map[string]any, evidence *[]Evidence, pp ParsedPath, val any, hasVal bool) {
	if !pp.HasKey && !pp.HasIndex {
		if hasVal {
			if s, ok := val.(string); ok {
				if arr, ok := data[pp.Field].([]any); ok {
					data[pp.Field] = filterStrings(arr, func(es string) bool {
						return strings.EqualFold(strings.TrimSpace(es), strings.TrimSpace(s))
					})
					return
				}
			}
		}
		delete(data, pp.Field)
		removeEvidencePrefix(evidence, pp.Field)
		return
	}

	arr, ok := data[pp.Field].([]any)
	if !ok {
		return
	}
	if pp.HasKey {
		idx := findIndexByKey(arr, pp.Key)
		if idx < 0 {
			if pp.SubField == "" {
				if hasVal {
					if s, ok := val.(string); ok {
						data[pp.Field] = filterStrings(arr, func(es string) bool {
							return strings.EqualFold(strings.TrimSpace(es), strings.TrimSpace(s))
						})
						return
					}
				}
				data[pp.Field] = filterStrings(arr, func(es string) bool {
					return ComputeStableKey(es) == pp.Key
				})
			}
			return
		}
		if pp.SubField == "" {
			arr = append(arr[:idx], arr[idx+1:]...)
			data[pp.Field] = arr
			removeEvidencePrefix(evidence, FormatKeyPath(pp.Field, pp.Key, ""))
		} else if obj, ok := arr[idx].(map[string]any); ok {
			delete(obj, pp.SubField)
			arr[idx] = obj
			data[pp.Field] = arr
		}
		return
	}

	if pp.HasIndex && pp.Index >= 0 && pp.Index < len(arr) {
		if pp.SubField == "" {
			arr = append(arr[:pp.Index], arr[pp.Index+1:]...)
			data[pp.Field] = arr
		} else if obj, ok := arr[pp.Index].(map[string]any); ok {
			delete(obj, pp.SubField)
			arr[pp.Index] = obj
			data[pp.Field] = arr
		}
	}
}

func applyConfirmEvidence(evidence *[]Evidence, rawPath string, pp ParsedPath, loc *model.Locator) {
	locCopy := *loc
	if len(loc.Rects) > 0 {
		locCopy.Rects = append([]model.Rect(nil), loc.Rects...)
	}

	// Exact path match first.
	for i := range *evidence {
		if (*evidence)[i].Path == rawPath {
			(*evidence)[i].Check = CheckConfirmed
			(*evidence)[i].Locator = &locCopy
			if locCopy.Quote != "" {
				(*evidence)[i].Quote = locCopy.Quote
			}
			return
		}
	}

	// If confirming an array item (e.g. "results[k=3f9a]") and existing evidence
	// points at a subfield (e.g. "results[k=3f9a].value"), update that entry.
	if pp.HasKey && pp.SubField == "" {
		prefix := FormatKeyPath(pp.Field, pp.Key, "") + "."
		for i := range *evidence {
			if strings.HasPrefix((*evidence)[i].Path, prefix) {
				(*evidence)[i].Check = CheckConfirmed
				(*evidence)[i].Locator = &locCopy
				if locCopy.Quote != "" {
					(*evidence)[i].Quote = locCopy.Quote
				}
				return
			}
		}
	}

	*evidence = append(*evidence, Evidence{
		Path:    rawPath,
		Quote:   locCopy.Quote,
		Locator: &locCopy,
		Check:   CheckConfirmed,
	})
}

func removeEvidencePrefix(evidence *[]Evidence, prefix string) {
	out := (*evidence)[:0]
	for _, ev := range *evidence {
		if ev.Path == prefix || strings.HasPrefix(ev.Path, prefix+".") {
			continue
		}
		out = append(out, ev)
	}
	*evidence = out
}

func findIndexByKey(arr []any, key string) int {
	for i, elem := range arr {
		obj, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if k, _ := obj["k"].(string); k == key {
			return i
		}
	}
	return -1
}

func filterStrings(arr []any, shouldRemove func(string) bool) []any {
	filtered := make([]any, 0, len(arr))
	for _, elem := range arr {
		if es, ok := elem.(string); ok && shouldRemove(es) {
			continue
		}
		filtered = append(filtered, elem)
	}
	return filtered
}

func cloneJSONMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
