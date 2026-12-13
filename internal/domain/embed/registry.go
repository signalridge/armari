package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"net/url"
	"strconv"
	"strings"
)

const (
	// DefaultModelName is the default Ollama embedding model (spec.md §9.4).
	DefaultModelName = "qwen3-embedding:0.6b"

	// DefaultBuiltinProfile is the default F-12 built-in embedding profile.
	DefaultBuiltinProfile = "fast"

	// DefaultBuiltinModelName is the default F-12 built-in embedding model.
	DefaultBuiltinModelName = modelstore.DefaultFastModel

	// DefaultTargetDim is the truncated dimension used for Matryoshka-capable models (spec.md §9.4).
	DefaultTargetDim = 256

	// DefaultQwen3QueryInstruction is the retrieval task instruction from the
	// official Qwen3-Embedding model card ("Instruct: <task>\nQuery: <query>").
	DefaultQwen3QueryInstruction = "Given a web search query, retrieve relevant passages that answer the query"
)

// ErrInvalidModelConfig indicates missing or contradictory model configuration.
var ErrInvalidModelConfig = errors.New("embed: invalid model configuration")

// ModelEntry describes a known embedding model in the built-in registry.
type ModelEntry struct {
	Name               string
	NativeDim          int
	DefaultDim         int
	SupportsTruncation bool
	QueryInstruction   string
	QueryPrefix        string
	DocumentPrefix     string
}

var builtinModels = []ModelEntry{
	{
		Name:               "qwen3-embedding:0.6b",
		NativeDim:          1024,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "qwen3-embedding:4b",
		NativeDim:          2560,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "qwen3-embedding:8b",
		NativeDim:          4096,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		// Ollama's untagged qwen3-embedding points to the 8b model.
		Name:               "qwen3-embedding",
		NativeDim:          4096,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "Qwen/Qwen3-Embedding-0.6B",
		NativeDim:          1024,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "Qwen/Qwen3-Embedding-4B",
		NativeDim:          2560,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "Qwen/Qwen3-Embedding-8B",
		NativeDim:          4096,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryInstruction:   DefaultQwen3QueryInstruction,
	},
	{
		Name:               "nomic-embed-text",
		NativeDim:          768,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryPrefix:        "search_query: ",
		DocumentPrefix:     "search_document: ",
	},
	{
		Name:               "nomic-embed-text:v1.5",
		NativeDim:          768,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryPrefix:        "search_query: ",
		DocumentPrefix:     "search_document: ",
	},
	{
		Name:               "mxbai-embed-large",
		NativeDim:          1024,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
		QueryPrefix:        "Represent this sentence for searching relevant passages: ",
	},
	{
		Name:               "minishlab/potion-multilingual-128M",
		NativeDim:          256,
		DefaultDim:         256,
		SupportsTruncation: false,
	},
	{
		Name:               "potion-multilingual-128M",
		NativeDim:          256,
		DefaultDim:         256,
		SupportsTruncation: false,
	},
	{
		Name:               "fast",
		NativeDim:          256,
		DefaultDim:         256,
		SupportsTruncation: false,
	},
	{
		Name:               "intfloat/multilingual-e5-small",
		NativeDim:          384,
		DefaultDim:         384,
		SupportsTruncation: false,
		QueryPrefix:        "query: ",
		DocumentPrefix:     "passage: ",
	},
	{
		Name:               "multilingual-e5-small",
		NativeDim:          384,
		DefaultDim:         384,
		SupportsTruncation: false,
		QueryPrefix:        "query: ",
		DocumentPrefix:     "passage: ",
	},
	{
		Name:               "quality",
		NativeDim:          384,
		DefaultDim:         384,
		SupportsTruncation: false,
		QueryPrefix:        "query: ",
		DocumentPrefix:     "passage: ",
	},
	{
		Name:               "BAAI/bge-m3",
		NativeDim:          1024,
		DefaultDim:         1024,
		SupportsTruncation: false,
	},
	{
		Name:               "bge-m3",
		NativeDim:          1024,
		DefaultDim:         1024,
		SupportsTruncation: false,
	},
	{
		Name:               "max",
		NativeDim:          1024,
		DefaultDim:         1024,
		SupportsTruncation: false,
	},
	{
		Name:               "text-embedding-3-small",
		NativeDim:          1536,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
	},
	{
		Name:               "text-embedding-3-large",
		NativeDim:          3072,
		DefaultDim:         DefaultTargetDim,
		SupportsTruncation: true,
	},
	{
		Name:               "text-embedding-ada-002",
		NativeDim:          1536,
		DefaultDim:         1536,
		SupportsTruncation: false,
	},
}

var registryByName = func() map[string]ModelEntry {
	m := make(map[string]ModelEntry, len(builtinModels))
	for _, entry := range builtinModels {
		m[strings.ToLower(entry.Name)] = entry
	}
	return m
}()

// LookupModel looks up a model by name in the built-in registry.
// Exact matches (case-insensitive) take precedence; Ollama ":latest" suffixes
// fall back to the base model name.
func LookupModel(name string) (ModelEntry, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if entry, ok := registryByName[key]; ok {
		return entry, true
	}
	if base, ok := strings.CutSuffix(key, ":latest"); ok {
		if entry, ok := registryByName[base]; ok {
			return entry, true
		}
	}
	return ModelEntry{}, false
}

// ModelConfig configures an embedding model on a provider. Fields left zero/nil
// inherit defaults from the built-in model registry when known.
type ModelConfig struct {
	Provider           string
	Name               string
	Version            string
	NativeDim          int
	Dim                int
	SupportsTruncation *bool
	QueryInstruction   *string
	QueryPrefix        *string
	DocumentPrefix     *string
	Quantization       string // "int8" (default) or "float32"
}

// ModelSpec is the resolved, immutable model specification used by an Embedder.
type ModelSpec struct {
	ID                 string
	Provider           string
	Name               string
	Version            string
	NativeDim          int
	Dim                int
	SupportsTruncation bool
	QueryInstruction   string
	QueryPrefix        string
	DocumentPrefix     string
	Quantization       string
}

// ResolveModel merges cfg with the built-in model registry, validates dimensions,
// and computes the canonical ModelID.
func ResolveModel(cfg ModelConfig) (ModelSpec, error) {
	provider := strings.TrimSpace(cfg.Provider)
	if provider == "" {
		return ModelSpec{}, fmt.Errorf("%w: provider must not be empty", ErrInvalidModelConfig)
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return ModelSpec{}, fmt.Errorf("%w: model name must not be empty", ErrInvalidModelConfig)
	}

	spec := ModelSpec{
		Provider:     provider,
		Name:         name,
		Version:      strings.TrimSpace(cfg.Version),
		Quantization: strings.TrimSpace(cfg.Quantization),
	}
	if spec.Quantization == "" {
		spec.Quantization = "int8"
	}
	if spec.Quantization != "int8" && spec.Quantization != "float32" {
		return ModelSpec{}, fmt.Errorf("%w: unsupported quantization %q", ErrInvalidModelConfig, spec.Quantization)
	}

	entry, known := LookupModel(name)
	if known {
		spec.NativeDim = entry.NativeDim
		spec.SupportsTruncation = entry.SupportsTruncation
		spec.QueryInstruction = entry.QueryInstruction
		spec.QueryPrefix = entry.QueryPrefix
		spec.DocumentPrefix = entry.DocumentPrefix
	}

	if cfg.NativeDim > 0 {
		spec.NativeDim = cfg.NativeDim
	}
	if cfg.SupportsTruncation != nil {
		spec.SupportsTruncation = *cfg.SupportsTruncation
	}
	if cfg.QueryInstruction != nil {
		spec.QueryInstruction = *cfg.QueryInstruction
	}
	if cfg.QueryPrefix != nil {
		spec.QueryPrefix = *cfg.QueryPrefix
	}
	if cfg.DocumentPrefix != nil {
		spec.DocumentPrefix = *cfg.DocumentPrefix
	}

	switch {
	case cfg.Dim > 0:
		spec.Dim = cfg.Dim
	case known && entry.DefaultDim > 0 && spec.SupportsTruncation:
		spec.Dim = entry.DefaultDim
	case spec.NativeDim > 0:
		spec.Dim = spec.NativeDim
	default:
		return ModelSpec{}, fmt.Errorf("%w: unknown model %q requires native_dim or dim", ErrInvalidModelConfig, name)
	}

	if spec.NativeDim == 0 {
		spec.NativeDim = spec.Dim
	}
	if spec.Dim <= 0 {
		return ModelSpec{}, fmt.Errorf("%w: dim must be positive", ErrInvalidModelConfig)
	}
	if spec.Dim > spec.NativeDim {
		return ModelSpec{}, fmt.Errorf("%w: dim %d exceeds native_dim %d", ErrInvalidModelConfig, spec.Dim, spec.NativeDim)
	}
	if !spec.SupportsTruncation && spec.Dim != spec.NativeDim {
		return ModelSpec{}, fmt.Errorf("%w: model %q does not support truncation from %d to %d", ErrInvalidModelConfig, name, spec.NativeDim, spec.Dim)
	}

	spec.ID = FormatModelID(spec)
	return spec, nil
}

// FormatModelID computes the canonical identifier combining provider, model name,
// version/digest, target dimension, quantization, and instruction/prefix fingerprint
// (spec.md §5.3, §9.4).
func FormatModelID(spec ModelSpec) string {
	h := sha256.New()
	writeLenPrefixed(h, spec.QueryInstruction)
	writeLenPrefixed(h, spec.QueryPrefix)
	writeLenPrefixed(h, spec.DocumentPrefix)
	instHash := hex.EncodeToString(h.Sum(nil))[:12]

	id := spec.Provider + "/" + spec.Name +
		"#d=" + strconv.Itoa(spec.Dim) +
		"&q=" + spec.Quantization +
		"&i=" + instHash
	if v := strings.TrimSpace(spec.Version); v != "" {
		id += "&v=" + url.QueryEscape(v)
	}
	return id
}

// FormatQuery formats a user search query with the model's instruction or query prefix.
func (s ModelSpec) FormatQuery(query string) string {
	if s.QueryInstruction != "" {
		return "Instruct: " + s.QueryInstruction + "\nQuery: " + s.QueryPrefix + query
	}
	if s.QueryPrefix != "" {
		return s.QueryPrefix + query
	}
	return query
}

// FormatDocument formats a document chunk with the model's document prefix (none for Qwen3).
func (s ModelSpec) FormatDocument(text string) string {
	if s.DocumentPrefix != "" {
		return s.DocumentPrefix + text
	}
	return text
}

// DocumentInputHash computes the embeddings.input_hash value for a document text
// using this model's ID, dimension, and document prefix (spec.md §8.6).
func (s ModelSpec) DocumentInputHash(text string) string {
	return ComputeInputHash(s.ID, s.Dim, s.DocumentPrefix, text)
}

// QueryInputHash computes the input hash for a query text using this model's
// ID, dimension, and query instruction/prefix.
func (s ModelSpec) QueryInputHash(query string) string {
	prefix := s.QueryPrefix
	if s.QueryInstruction != "" {
		prefix = "Instruct: " + s.QueryInstruction + "\nQuery: " + prefix
	}
	return ComputeInputHash(s.ID, s.Dim, prefix, query)
}
