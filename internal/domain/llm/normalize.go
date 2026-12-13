package llm

import (
	"bytes"
	"encoding/json"
	"strings"
)

// stripOptionalNulls removes object properties whose value is JSON null when
// the corresponding property is optional (not in "required") and not explicitly
// nullable in schemaBytes. Providers running in strict JSON Schema mode (such as
// OpenAI and OpenCode Go) rewrite optional fields to nullable+required, so models
// emit null for omitted fields; stripping those nulls restores clean optional
// semantics expected by extract.ValidateJSONSchema (spec.md §10.2).
//
// Supports local JSON Pointer $ref (#/$defs/..., #/definitions/...), allOf,
// anyOf/oneOf wrappers, nested object properties, items, and object
// additionalProperties.
func stripOptionalNulls(schemaBytes, dataBytes json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(schemaBytes)) == 0 || len(bytes.TrimSpace(dataBytes)) == 0 {
		return dataBytes
	}
	var schemaObj map[string]any
	if err := json.Unmarshal(schemaBytes, &schemaObj); err != nil {
		return dataBytes
	}
	dec := json.NewDecoder(bytes.NewReader(dataBytes))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return dataBytes
	}
	cleaned, changed := pruneOptionalNullsValue(schemaObj, schemaObj, val)
	if !changed {
		return dataBytes
	}
	out, err := json.Marshal(cleaned)
	if err != nil {
		return dataBytes
	}
	return json.RawMessage(out)
}

type resolvedObjectSchema struct {
	props           map[string]map[string]any
	required        map[string]bool
	additionalProps map[string]any
}

func resolveRef(root map[string]any, ref string) map[string]any {
	if root == nil || !strings.HasPrefix(ref, "#/") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = root
	for _, raw := range parts {
		token := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		next, exists := m[token]
		if !exists {
			return nil
		}
		cur = next
	}
	out, _ := cur.(map[string]any)
	return out
}

func collectObjectSchema(root, schema map[string]any, visited map[string]bool, out *resolvedObjectSchema) {
	if schema == nil {
		return
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		if !visited[ref] {
			visited[ref] = true
			if target := resolveRef(root, ref); target != nil {
				collectObjectSchema(root, target, visited, out)
			}
		}
	}
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, item := range allOf {
			if sub, ok := item.(map[string]any); ok {
				collectObjectSchema(root, sub, visited, out)
			}
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		if out.props == nil {
			out.props = make(map[string]map[string]any, len(props))
		}
		for k, raw := range props {
			if pm, ok := raw.(map[string]any); ok {
				if existing, exists := out.props[k]; exists {
					// Merge duplicate property declarations from allOf branches.
					out.props[k] = map[string]any{"allOf": []any{existing, pm}}
				} else {
					out.props[k] = pm
				}
			}
		}
	}
	if reqRaw, ok := schema["required"].([]any); ok {
		if out.required == nil {
			out.required = make(map[string]bool, len(reqRaw))
		}
		for _, r := range reqRaw {
			if s, ok := r.(string); ok {
				out.required[s] = true
			}
		}
	}
	if addProps, ok := schema["additionalProperties"].(map[string]any); ok {
		if out.additionalProps == nil {
			out.additionalProps = addProps
		} else {
			out.additionalProps = map[string]any{"allOf": []any{out.additionalProps, addProps}}
		}
	}
}

func resolveItemSchema(root, schema map[string]any, visited map[string]bool) map[string]any {
	if schema == nil {
		return nil
	}
	if itemSchema, ok := schema["items"].(map[string]any); ok {
		return itemSchema
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" && !visited[ref] {
		visited[ref] = true
		if target := resolveRef(root, ref); target != nil {
			if found := resolveItemSchema(root, target, visited); found != nil {
				return found
			}
		}
	}
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, item := range allOf {
			if sub, ok := item.(map[string]any); ok {
				if found := resolveItemSchema(root, sub, visited); found != nil {
					return found
				}
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[key].([]any); ok {
			for _, br := range branches {
				if sub, ok := br.(map[string]any); ok && !isPureNullSchema(sub) {
					if found := resolveItemSchema(root, sub, visited); found != nil {
						return found
					}
				}
			}
		}
	}
	return nil
}

func isPureNullSchema(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	t, ok := schema["type"].(string)
	return ok && strings.EqualFold(t, "null")
}

func unwrapUnionForValue(root, schema map[string]any, val any) map[string]any {
	for _, key := range []string{"anyOf", "oneOf"} {
		branches, ok := schema[key].([]any)
		if !ok {
			continue
		}
		var nonNull []map[string]any
		for _, br := range branches {
			if m, ok := br.(map[string]any); ok && !isPureNullSchema(m) {
				nonNull = append(nonNull, m)
			}
		}
		if len(nonNull) == 1 {
			return nonNull[0]
		}
		switch val.(type) {
		case map[string]any:
			for _, cand := range nonNull {
				var obj resolvedObjectSchema
				collectObjectSchema(root, cand, make(map[string]bool), &obj)
				if obj.props != nil || obj.additionalProps != nil {
					return cand
				}
			}
		case []any:
			for _, cand := range nonNull {
				if resolveItemSchema(root, cand, make(map[string]bool)) != nil {
					return cand
				}
			}
		}
	}
	return nil
}

func pruneOptionalNullsValue(root, schema map[string]any, val any) (any, bool) {
	if schema == nil || val == nil {
		return val, false
	}
	switch v := val.(type) {
	case map[string]any:
		var obj resolvedObjectSchema
		collectObjectSchema(root, schema, make(map[string]bool), &obj)
		if obj.props == nil && obj.additionalProps == nil {
			if branch := unwrapUnionForValue(root, schema, val); branch != nil {
				collectObjectSchema(root, branch, make(map[string]bool), &obj)
			}
		}
		if obj.props == nil && obj.additionalProps == nil {
			return v, false
		}
		changed := false
		for k, elem := range v {
			propSchema := obj.props[k]
			if propSchema == nil {
				propSchema = obj.additionalProps
			}
			if elem == nil {
				if !obj.required[k] && !schemaAllowsNull(root, propSchema, make(map[string]bool)) {
					delete(v, k)
					changed = true
				}
				continue
			}
			if propSchema != nil {
				if next, c := pruneOptionalNullsValue(root, propSchema, elem); c {
					v[k] = next
					changed = true
				}
			}
		}
		return v, changed
	case []any:
		itemSchema := resolveItemSchema(root, schema, make(map[string]bool))
		if itemSchema == nil {
			return v, false
		}
		changed := false
		for i, elem := range v {
			if next, c := pruneOptionalNullsValue(root, itemSchema, elem); c {
				v[i] = next
				changed = true
			}
		}
		return v, changed
	default:
		return val, false
	}
}

func schemaAllowsNull(root, schema map[string]any, visited map[string]bool) bool {
	if schema == nil {
		return false
	}
	if nullable, ok := schema["nullable"].(bool); ok && nullable {
		return true
	}
	switch t := schema["type"].(type) {
	case string:
		if strings.EqualFold(t, "null") {
			return true
		}
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && strings.EqualFold(s, "null") {
				return true
			}
		}
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" && !visited[ref] {
		visited[ref] = true
		if target := resolveRef(root, ref); target != nil && schemaAllowsNull(root, target, visited) {
			return true
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := schema[key].([]any); ok {
			for _, br := range branches {
				if m, ok := br.(map[string]any); ok && schemaAllowsNull(root, m, visited) {
					return true
				}
			}
		}
	}
	if allOf, ok := schema["allOf"].([]any); ok && len(allOf) > 0 {
		allAllow := true
		for _, br := range allOf {
			m, ok := br.(map[string]any)
			if !ok || !schemaAllowsNull(root, m, visited) {
				allAllow = false
				break
			}
		}
		if allAllow {
			return true
		}
	}
	return false
}
