package extract

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// BuiltinPaperCardSchemaID is the ID of the built-in paper card schema (spec.md §10.2).
	BuiltinPaperCardSchemaID = "paper_card"
	// BuiltinPaperCardSchemaName is the human-readable display name of the built-in schema.
	BuiltinPaperCardSchemaName = "论文卡片"
	// BuiltinPaperCardSchemaVersion is the current version of the built-in paper card schema.
	BuiltinPaperCardSchemaVersion = 1
)

// ErrSchemaNotFound is returned when a requested extraction schema does not exist.
var ErrSchemaNotFound = errors.New("extract: schema not found")

// Schema represents a row in the extraction_schemas table (spec.md §5.2, §10.2).
type Schema struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Version      int                 `json:"version"`
	JSONSchema   json.RawMessage     `json:"json_schema"`
	Instructions string              `json:"instructions"`
	Builtin      bool                `json:"builtin"`
	KeySpecs     map[string][]string `json:"key_specs,omitempty"`
}

// PaperCard is the typed representation of the built-in paper_card schema (spec.md §10.2).
type PaperCard struct {
	TLDR            string             `json:"tldr,omitempty"`
	PaperType       string             `json:"paper_type,omitempty"`
	ResearchProblem string             `json:"research_problem,omitempty"`
	Contributions   []ContributionItem `json:"contributions,omitempty"`
	Methods         []MethodItem       `json:"methods,omitempty"`
	Datasets        []DatasetItem      `json:"datasets,omitempty"`
	Results         []ResultItem       `json:"results,omitempty"`
	Limitations     []TextItem         `json:"limitations,omitempty"`
	FutureWork      []TextItem         `json:"future_work,omitempty"`
	CodeURL         string             `json:"code_url,omitempty"`
	Keywords        []string           `json:"keywords,omitempty"`
}

// ContributionItem is one entry in PaperCard.Contributions.
type ContributionItem struct {
	K    string `json:"k"`
	Text string `json:"text"`
}

// MethodItem is one entry in PaperCard.Methods.
type MethodItem struct {
	K           string `json:"k"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// DatasetItem is one entry in PaperCard.Datasets.
type DatasetItem struct {
	K    string `json:"k"`
	Name string `json:"name"`
	Role string `json:"role,omitempty"` // train | eval | both
}

// ResultItem is one experimental measurement for a single system (spec.md §10.2).
type ResultItem struct {
	K          string `json:"k"`
	Task       string `json:"task,omitempty"`
	Dataset    string `json:"dataset"`
	Metric     string `json:"metric"`
	System     string `json:"system"`
	Value      string `json:"value"`
	Unit       string `json:"unit,omitempty"`
	IsProposed bool   `json:"is_proposed"`
}

// TextItem is a keyed text entry used for limitations and future_work.
type TextItem struct {
	K    string `json:"k"`
	Text string `json:"text"`
}

var builtinPaperCardKeySpecs = map[string][]string{
	"contributions": {"text"},
	"methods":       {"name"},
	"datasets":      {"name"},
	"results":       {"task", "dataset", "metric", "system"},
	"limitations":   {"text"},
	"future_work":   {"text"},
}

const builtinPaperCardInstructions = `Extract a structured paper card from the provided paper chunks.
Rules:
1. Only extract facts explicitly supported by the paper text. Omit or leave empty any field with no supporting evidence.
2. In "results", record at most ONE system and ONE concrete non-empty value per row (never blank whitespace or punctuation placeholders). Put the proposed method and each baseline on separate rows using "is_proposed" (true for the paper's proposed method, false for baselines).
3. For every extracted field or array item, include an exact verbatim "quote" in the "evidence" array referencing ONLY valid schema paths (for example "tldr", "methods[0]", "results[0]"). Do not emit evidence paths for fields outside the schema (such as "title" or "authors").
4. For every entry in "results[i]", emit one matching quote on path "results[i]" (do not split into ".value" or ".metric" sub-paths) containing the dataset name, metric name, and numeric value (for tables, cite a verbatim prose sentence or caption/header + row span that states them).
5. Do not invent URLs, metrics, datasets, or numbers.`

var builtinPaperCardJSONSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "tldr": {
      "type": "string",
      "description": "One-sentence summary of the paper."
    },
    "paper_type": {
      "type": "string",
      "enum": ["method", "empirical", "survey", "benchmark", "theory", "system", "position", "other"]
    },
    "research_problem": {
      "type": "string"
    },
    "contributions": {
      "type": "array",
      "x-key-fields": ["text"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["text"],
        "properties": {
          "k": { "type": "string" },
          "text": { "type": "string", "minLength": 1 }
        }
      }
    },
    "methods": {
      "type": "array",
      "x-key-fields": ["name"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["name"],
        "properties": {
          "k": { "type": "string" },
          "name": { "type": "string", "minLength": 1 },
          "description": { "type": "string" }
        }
      }
    },
    "datasets": {
      "type": "array",
      "x-key-fields": ["name"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["name"],
        "properties": {
          "k": { "type": "string" },
          "name": { "type": "string", "minLength": 1 },
          "role": { "type": "string", "enum": ["train", "eval", "both"] }
        }
      }
    },
    "results": {
      "type": "array",
      "x-key-fields": ["task", "dataset", "metric", "system"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["dataset", "metric", "system", "value", "is_proposed"],
        "properties": {
          "k": { "type": "string" },
          "task": { "type": "string" },
          "dataset": { "type": "string", "minLength": 1 },
          "metric": { "type": "string", "minLength": 1 },
          "system": { "type": "string", "minLength": 1 },
          "value": { "type": "string", "minLength": 1 },
          "unit": { "type": "string" },
          "is_proposed": { "type": "boolean" }
        }
      }
    },
    "limitations": {
      "type": "array",
      "x-key-fields": ["text"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["text"],
        "properties": {
          "k": { "type": "string" },
          "text": { "type": "string", "minLength": 1 }
        }
      }
    },
    "future_work": {
      "type": "array",
      "x-key-fields": ["text"],
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["text"],
        "properties": {
          "k": { "type": "string" },
          "text": { "type": "string", "minLength": 1 }
        }
      }
    },
    "code_url": {
      "type": "string"
    },
    "keywords": {
      "type": "array",
      "items": { "type": "string" }
    }
  }
}`)

// BuiltinPaperCardSchema returns the built-in paper_card schema definition.
func BuiltinPaperCardSchema() Schema {
	schemaCopy := make([]byte, len(builtinPaperCardJSONSchema))
	copy(schemaCopy, builtinPaperCardJSONSchema)
	return Schema{
		ID:           BuiltinPaperCardSchemaID,
		Name:         BuiltinPaperCardSchemaName,
		Version:      BuiltinPaperCardSchemaVersion,
		JSONSchema:   schemaCopy,
		Instructions: builtinPaperCardInstructions,
		Builtin:      true,
		KeySpecs:     cloneKeySpecs(builtinPaperCardKeySpecs),
	}
}

func cloneKeySpecs(src map[string][]string) map[string][]string {
	out := make(map[string][]string, len(src))
	for k, v := range src {
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// extractKeySpecs reads x-key-fields annotations from a JSON Schema and merges
// built-in defaults if schemaID is BuiltinPaperCardSchemaID.
func extractKeySpecs(schemaID string, rawSchema []byte) map[string][]string {
	specs := make(map[string][]string)
	if schemaID == BuiltinPaperCardSchemaID {
		specs = cloneKeySpecs(builtinPaperCardKeySpecs)
	}
	var root map[string]any
	if err := json.Unmarshal(rawSchema, &root); err != nil {
		return specs
	}
	props, ok := root["properties"].(map[string]any)
	if !ok {
		return specs
	}
	for propName, propRaw := range props {
		propObj, ok := propRaw.(map[string]any)
		if !ok {
			continue
		}
		rawKeys, ok := propObj["x-key-fields"].([]any)
		if !ok {
			continue
		}
		var fields []string
		for _, item := range rawKeys {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				fields = append(fields, strings.TrimSpace(s))
			}
		}
		if len(fields) > 0 {
			specs[propName] = fields
		}
	}
	return specs
}

// EnsureBuiltinSchemas inserts or updates built-in extraction schemas when missing or older.
func EnsureBuiltinSchemas(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("extract: db is nil")
	}
	s := BuiltinPaperCardSchema()
	_, err := db.ExecContext(ctx, `
		INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin)
		VALUES (?, ?, ?, ?, ?, 1)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			version = excluded.version,
			json_schema = excluded.json_schema,
			instructions = excluded.instructions,
			builtin = 1
		WHERE extraction_schemas.builtin = 1
			AND (extraction_schemas.version < excluded.version
				OR (extraction_schemas.version = excluded.version
					AND (extraction_schemas.json_schema <> excluded.json_schema
						OR extraction_schemas.instructions <> excluded.instructions)))
	`, s.ID, s.Name, s.Version, string(s.JSONSchema), s.Instructions)
	if err != nil {
		return fmt.Errorf("ensure builtin schema %q: %w", s.ID, err)
	}
	return nil
}

// SaveSchema inserts or updates an extraction schema in extraction_schemas.
func SaveSchema(ctx context.Context, db *sql.DB, s Schema) error {
	if db == nil {
		return errors.New("extract: db is nil")
	}
	if strings.TrimSpace(s.ID) == "" {
		return errors.New("extract: schema id is required")
	}
	if strings.TrimSpace(s.Name) == "" {
		s.Name = s.ID
	}
	if s.Version <= 0 {
		s.Version = 1
	}
	if !json.Valid(s.JSONSchema) {
		return errors.New("extract: schema json_schema must be valid JSON")
	}
	builtinInt := 0
	if s.Builtin {
		builtinInt = 1
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			version = excluded.version,
			json_schema = excluded.json_schema,
			instructions = excluded.instructions,
			builtin = excluded.builtin
	`, s.ID, s.Name, s.Version, string(s.JSONSchema), s.Instructions, builtinInt)
	if err != nil {
		return fmt.Errorf("save schema %q: %w", s.ID, err)
	}
	return nil
}

// GetSchema loads a schema by ID from extraction_schemas.
func GetSchema(ctx context.Context, db *sql.DB, schemaID string) (*Schema, error) {
	if db == nil {
		return nil, errors.New("extract: db is nil")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	var s Schema
	var rawJSON string
	var builtinInt int
	err := db.QueryRowContext(ctx, `
		SELECT id, name, version, json_schema, instructions, builtin
		FROM extraction_schemas
		WHERE id = ?
	`, schemaID).Scan(&s.ID, &s.Name, &s.Version, &rawJSON, &s.Instructions, &builtinInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrSchemaNotFound, schemaID)
	}
	if err != nil {
		return nil, fmt.Errorf("query schema %q: %w", schemaID, err)
	}
	s.JSONSchema = json.RawMessage(rawJSON)
	s.Builtin = builtinInt != 0
	s.KeySpecs = extractKeySpecs(s.ID, s.JSONSchema)
	return &s, nil
}
