package extract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// stableKeyHexLen is the prefix length of the SHA-256 hex digest used for
// array item stable keys (k). 12 hex chars = 48 bits.
const stableKeyHexLen = 12

// ComputeStableKey returns a deterministic stable key from normalized field values (spec.md §10.2).
func ComputeStableKey(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		norm := normalizeKeyPart(f)
		_, _ = h.Write([]byte(strconv.Itoa(len(norm))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(norm))
	}
	return hex.EncodeToString(h.Sum(nil))[:stableKeyHexLen]
}

func normalizeKeyPart(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(s), " ")
}

func itemStableKey(item map[string]any, keyFields []string) string {
	if len(keyFields) > 0 {
		parts := make([]string, len(keyFields))
		nonEmpty := false
		for i, field := range keyFields {
			parts[i] = anyToKeyString(item[field])
			if normalizeKeyPart(parts[i]) != "" {
				nonEmpty = true
			}
		}
		if nonEmpty {
			return ComputeStableKey(parts...)
		}
	}

	// Fallback: hash all fields except "k" in deterministic key order.
	keys := make([]string, 0, len(item))
	for k := range item {
		if k == "k" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		parts = append(parts, k, anyToKeyString(item[k]))
	}
	return ComputeStableKey(parts...)
}

func anyToKeyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

// AssignStableKeys computes and writes the stable key "k" into every object in
// arrays listed in keySpecs (or any object array if not present in keySpecs).
// It returns a map of arrayField -> originalIndex -> stableKey.
func AssignStableKeys(data map[string]any, keySpecs map[string][]string) map[string]map[int]string {
	indexMap := make(map[string]map[int]string)
	for field, raw := range data {
		arr, ok := raw.([]any)
		if !ok {
			continue
		}
		keyFields := keySpecs[field]
		fieldIdxMap := make(map[int]string, len(arr))
		for i, elem := range arr {
			obj, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			k := itemStableKey(obj, keyFields)
			obj["k"] = k
			fieldIdxMap[i] = k
		}
		if len(fieldIdxMap) > 0 {
			indexMap[field] = fieldIdxMap
		}
	}
	return indexMap
}

// ParsedPath identifies a scalar field, an array item (by key k or numeric index),
// or a subfield within an array item (e.g. "results[k=3f9a].value").
type ParsedPath struct {
	Field    string
	HasKey   bool
	Key      string
	HasIndex bool
	Index    int
	SubField string
}

// ParsePath parses an extraction field/evidence/edit path.
func ParsePath(path string) (ParsedPath, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return ParsedPath{}, fmt.Errorf("extract: empty path")
	}

	bracketStart := strings.IndexByte(p, '[')
	if bracketStart < 0 {
		if dot := strings.IndexByte(p, '.'); dot >= 0 {
			return ParsedPath{
				Field:    p[:dot],
				SubField: p[dot+1:],
			}, nil
		}
		return ParsedPath{Field: p}, nil
	}

	field := p[:bracketStart]
	if field == "" {
		return ParsedPath{}, fmt.Errorf("extract: invalid path %q: missing field name", path)
	}
	bracketEnd := strings.IndexByte(p[bracketStart:], ']')
	if bracketEnd < 0 {
		return ParsedPath{}, fmt.Errorf("extract: invalid path %q: unclosed bracket", path)
	}
	bracketEnd += bracketStart

	selector := p[bracketStart+1 : bracketEnd]
	rest := p[bracketEnd+1:]
	var subField string
	if rest != "" {
		if !strings.HasPrefix(rest, ".") || len(rest) == 1 {
			return ParsedPath{}, fmt.Errorf("extract: invalid path %q: malformed suffix %q", path, rest)
		}
		subField = rest[1:]
	}

	if strings.HasPrefix(selector, "k=") {
		key := strings.TrimPrefix(selector, "k=")
		if key == "" {
			return ParsedPath{}, fmt.Errorf("extract: invalid path %q: empty key", path)
		}
		return ParsedPath{
			Field:    field,
			HasKey:   true,
			Key:      key,
			SubField: subField,
		}, nil
	}

	idx, err := strconv.Atoi(selector)
	if err != nil || idx < 0 {
		return ParsedPath{}, fmt.Errorf("extract: invalid path %q: bad selector %q", path, selector)
	}
	return ParsedPath{
		Field:    field,
		HasIndex: true,
		Index:    idx,
		SubField: subField,
	}, nil
}

// FormatKeyPath formats a canonical key-addressed path like "results[k=3f9a]" or "results[k=3f9a].value".
func FormatKeyPath(field, key, subField string) string {
	base := fmt.Sprintf("%s[k=%s]", field, key)
	if subField != "" {
		return base + "." + subField
	}
	return base
}

// RemapEvidencePath rewrites index-based paths like "results[0].value" to
// stable-key paths like "results[k=3f9a].value" using indexMap.
func RemapEvidencePath(path string, indexMap map[string]map[int]string) string {
	pp, err := ParsePath(path)
	if err != nil {
		return strings.TrimSpace(path)
	}
	if pp.HasIndex {
		if m, ok := indexMap[pp.Field]; ok {
			if k, ok := m[pp.Index]; ok {
				return FormatKeyPath(pp.Field, k, pp.SubField)
			}
		}
	}
	return strings.TrimSpace(path)
}
