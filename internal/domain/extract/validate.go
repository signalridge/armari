package extract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// BuildExtractionEnvelopeSchema wraps a card JSON schema in the {data, evidence}
// envelope expected from the LLM (spec.md §10.3 step 2). Custom x-* extension
// keywords are stripped from the LLM-facing copy for strict provider compatibility.
func BuildExtractionEnvelopeSchema(cardSchemaJSON []byte) (json.RawMessage, error) {
	var rawCard any
	if err := json.Unmarshal(cardSchemaJSON, &rawCard); err != nil {
		return nil, fmt.Errorf("extract: parse card schema: %w", err)
	}
	cleanedCard := stripExtensionKeys(rawCard)

	envelope := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"data", "evidence"},
		"properties": map[string]any{
			"data": cleanedCard,
			"evidence": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"path", "quote"},
					"properties": map[string]any{
						"path":  map[string]any{"type": "string"},
						"quote": map[string]any{"type": "string"},
					},
				},
			},
		},
	}

	b, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("extract: marshal envelope schema: %w", err)
	}
	return json.RawMessage(b), nil
}

func stripExtensionKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if strings.HasPrefix(k, "x-") {
				continue
			}
			out[k] = stripExtensionKeys(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = stripExtensionKeys(elem)
		}
		return out
	default:
		return v
	}
}

// ValidateJSONSchema validates dataBytes against schemaBytes and returns a slice
// of human-readable validation errors (empty when valid).
func ValidateJSONSchema(schemaBytes, dataBytes []byte) ([]string, error) {
	var schemaObj map[string]any
	if err := json.Unmarshal(schemaBytes, &schemaObj); err != nil {
		return nil, fmt.Errorf("extract: parse schema: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(dataBytes))
	dec.UseNumber()
	var data any
	if err := dec.Decode(&data); err != nil {
		return []string{fmt.Sprintf("$: invalid JSON: %v", err)}, nil
	}
	var errs []string
	validateValue("$", schemaObj, data, &errs)
	return errs, nil
}

func validateValue(path string, schema map[string]any, val any, errs *[]string) {
	if schema == nil {
		return
	}

	if allOf, ok := schema["allOf"].([]any); ok {
		for _, sub := range allOf {
			if subMap, ok := sub.(map[string]any); ok {
				validateValue(path, subMap, val, errs)
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		matched := false
		var branchErrs []string
		for _, sub := range anyOf {
			subMap, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			var tmp []string
			validateValue(path, subMap, val, &tmp)
			if len(tmp) == 0 {
				matched = true
				break
			}
			branchErrs = append(branchErrs, tmp...)
		}
		if !matched {
			*errs = append(*errs, fmt.Sprintf("%s: value did not match anyOf (%s)", path, strings.Join(branchErrs, "; ")))
			return
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		matches := 0
		for _, sub := range oneOf {
			subMap, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			var tmp []string
			validateValue(path, subMap, val, &tmp)
			if len(tmp) == 0 {
				matches++
			}
		}
		if matches != 1 {
			*errs = append(*errs, fmt.Sprintf("%s: expected exactly 1 oneOf match, got %d", path, matches))
			return
		}
	}

	if rawType, ok := schema["type"]; ok {
		if !matchesSchemaType(rawType, val) {
			*errs = append(*errs, fmt.Sprintf("%s: expected type %v, got %s", path, rawType, jsonTypeName(val)))
			return
		}
	}

	if constVal, ok := schema["const"]; ok {
		if !jsonDeepEqual(val, constVal) {
			*errs = append(*errs, fmt.Sprintf("%s: expected constant %v", path, constVal))
		}
	}

	if enumRaw, ok := schema["enum"].([]any); ok {
		matched := false
		for _, candidate := range enumRaw {
			if jsonDeepEqual(val, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			*errs = append(*errs, fmt.Sprintf("%s: value %v is not one of enum %v", path, val, enumRaw))
		}
	}

	switch x := val.(type) {
	case string:
		if minLen, ok := asInt(schema["minLength"]); ok && len([]rune(x)) < minLen {
			*errs = append(*errs, fmt.Sprintf("%s: string length %d < minLength %d", path, len([]rune(x)), minLen))
		}
		if maxLen, ok := asInt(schema["maxLength"]); ok && len([]rune(x)) > maxLen {
			*errs = append(*errs, fmt.Sprintf("%s: string length %d > maxLength %d", path, len([]rune(x)), maxLen))
		}
		if pat, ok := schema["pattern"].(string); ok && pat != "" {
			re, err := regexp.Compile(pat)
			if err != nil {
				*errs = append(*errs, fmt.Sprintf("%s: invalid schema pattern %q: %v", path, pat, err))
			} else if !re.MatchString(x) {
				*errs = append(*errs, fmt.Sprintf("%s: string %q does not match pattern %q", path, x, pat))
			}
		}

	case json.Number, float64:
		if num, ok := asFloat(x); ok {
			if minVal, ok := asFloat(schema["minimum"]); ok && num < minVal {
				*errs = append(*errs, fmt.Sprintf("%s: %v < minimum %v", path, num, minVal))
			}
			if maxVal, ok := asFloat(schema["maximum"]); ok && num > maxVal {
				*errs = append(*errs, fmt.Sprintf("%s: %v > maximum %v", path, num, maxVal))
			}
		}

	case []any:
		if minItems, ok := asInt(schema["minItems"]); ok && len(x) < minItems {
			*errs = append(*errs, fmt.Sprintf("%s: array length %d < minItems %d", path, len(x), minItems))
		}
		if maxItems, ok := asInt(schema["maxItems"]); ok && len(x) > maxItems {
			*errs = append(*errs, fmt.Sprintf("%s: array length %d > maxItems %d", path, len(x), maxItems))
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, item := range x {
				validateValue(fmt.Sprintf("%s[%d]", path, i), itemSchema, item, errs)
			}
		}

	case map[string]any:
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				field, ok := r.(string)
				if !ok {
					continue
				}
				if _, exists := x[field]; !exists {
					*errs = append(*errs, fmt.Sprintf("%s: missing required property %q", path, field))
				}
			}
		}

		props, _ := schema["properties"].(map[string]any)
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			childPath := path + "." + k
			if props != nil {
				if propSchema, exists := props[k].(map[string]any); exists {
					validateValue(childPath, propSchema, x[k], errs)
					continue
				}
			}
			if ap, hasAP := schema["additionalProperties"]; hasAP {
				switch apTyped := ap.(type) {
				case bool:
					if !apTyped {
						*errs = append(*errs, fmt.Sprintf("%s: unexpected additional property %q", path, k))
					}
				case map[string]any:
					validateValue(childPath, apTyped, x[k], errs)
				}
			}
		}
	}
}

func matchesSchemaType(rawType any, val any) bool {
	switch t := rawType.(type) {
	case string:
		return matchesSingleType(t, val)
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && matchesSingleType(s, val) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesSingleType(expected string, val any) bool {
	switch expected {
	case "null":
		return val == nil
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "number":
		_, ok := asFloat(val)
		return ok
	case "integer":
		f, ok := asFloat(val)
		return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	default:
		return true
	}
}

func jsonTypeName(val any) string {
	switch val.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case json.Number, float64:
		return "number"
	default:
		return fmt.Sprintf("%T", val)
	}
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		i, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func jsonDeepEqual(a, b any) bool {
	if fa, okA := asFloat(a); okA {
		if fb, okB := asFloat(b); okB {
			return fa == fb
		}
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}
