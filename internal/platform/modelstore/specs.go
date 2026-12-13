package modelstore

import (
	"slices"
	"strings"
)

const (
	// DefaultFastModel is the default F-12 built-in static embedding model.
	DefaultFastModel = "minishlab/potion-multilingual-128M"
	// DefaultQualityModel is the default built-in transformer embedding model.
	DefaultQualityModel = "intfloat/multilingual-e5-small"
	// DefaultMaxModel is the high-accuracy multilingual transformer embedding model.
	DefaultMaxModel = "BAAI/bge-m3"
	// DefaultRerankerModel is the default opt-in cross-encoder reranker model.
	DefaultRerankerModel = "BAAI/bge-reranker-base"

	// MaxModelDownloadFileBytes is the hard per-file ceiling for model downloads and verification (3 GiB).
	MaxModelDownloadFileBytes int64 = 3 * 1024 * 1024 * 1024
	// MaxModelDownloadTotalBytes is the hard aggregate ceiling for one model revision (3 GiB).
	MaxModelDownloadTotalBytes int64 = 3 * 1024 * 1024 * 1024
	// MaxPreparedModelRecordBytes bounds model.toml reads.
	MaxPreparedModelRecordBytes int64 = 64 * 1024
	// MaxModelInstallJournalBytes bounds model install journal reads.
	MaxModelInstallJournalBytes int64 = 64 * 1024
)

// ModelKind identifies whether a catalog model is an embedding model or a reranker.
type ModelKind string

const (
	// KindEmbedding denotes a text embedding model.
	KindEmbedding ModelKind = "embedding"
	// KindReranker denotes a cross-encoder reranking model.
	KindReranker ModelKind = "reranker"
)

// ModelPooling identifies how token hidden states are pooled into a single vector.
type ModelPooling string

const (
	// PoolingNone applies to static token-lookup models (potion/model2vec).
	PoolingNone ModelPooling = "none"
	// PoolingMean averages non-padding token hidden states.
	PoolingMean ModelPooling = "mean"
	// PoolingCls extracts the first ([CLS] / <s>) token hidden state.
	PoolingCls ModelPooling = "cls"
)

// ModelFileSpec pins the exact byte size and SHA-256 hex digest of a model file.
type ModelFileSpec struct {
	Path   string
	Size   int64
	SHA256 string
}

// ModelProfileSpec defines a named built-in embedding profile.
type ModelProfileSpec struct {
	Name               string
	Provider           string
	Model              string
	ModelRevision      string
	Dimension          int
	SupportsTruncation bool
	Normalize          bool
	BatchSize          int
	QueryInstruction   string
	QueryPrefix        string
	DocumentPrefix     string
	Pooling            ModelPooling
	// LowPriority marks heavier transformer profiles (quality, max) that run
	// indexing jobs at low background priority so interactive/fast tasks stay responsive.
	LowPriority bool
}

// ModelSpec defines a pinned model in armari's built-in catalog.
type ModelSpec struct {
	CanonicalID      string
	Aliases          []string
	Kind             ModelKind
	Profile          *ModelProfileSpec
	Provider         string
	License          string
	ModelRevision    string
	UpstreamRevision string
	RequiredFiles    []string
	ONNXFile         string
	SafetensorsFile  string
	ExpectedFiles    []ModelFileSpec
	Pooling          ModelPooling
	Preparable       bool
	Downloadable     bool
	Loadable         bool
}

var catalogSpecs = []ModelSpec{
	{
		CanonicalID: DefaultFastModel,
		Aliases: []string{
			"fast",
			"potion-multilingual-128M",
			DefaultFastModel,
		},
		Kind: KindEmbedding,
		Profile: &ModelProfileSpec{
			Name:               "fast",
			Provider:           "builtin",
			Model:              DefaultFastModel,
			ModelRevision:      "potion-multilingual-128M@1",
			Dimension:          256,
			SupportsTruncation: false,
			Normalize:          true,
			BatchSize:          32,
			Pooling:            PoolingNone,
			LowPriority:        false,
		},
		Provider:         "builtin",
		License:          "MIT",
		ModelRevision:    "potion-multilingual-128M@1",
		UpstreamRevision: "73908c3438cf03b6a01bcb9611d62b23d0726f08",
		RequiredFiles: []string{
			"model.safetensors",
			"tokenizer.json",
			"config.json",
		},
		SafetensorsFile: "model.safetensors",
		ExpectedFiles: []ModelFileSpec{
			{
				Path:   "model.safetensors",
				Size:   512_361_560,
				SHA256: "14b5eb39cb4ce5666da8ad1f3dc6be4346e9b2d601c073302fa0a31bf7943397",
			},
			{
				Path:   "tokenizer.json",
				Size:   18_616_131,
				SHA256: "19f1909063da3cfe3bd83a782381f040dccea475f4816de11116444a73e1b6a1",
			},
			{
				Path:   "config.json",
				Size:   271,
				SHA256: "595e4cab2093732efd5dbe084fd5c1826b5eea693b73b4c1fd971672867d2e54",
			},
		},
		Pooling:      PoolingNone,
		Preparable:   true,
		Downloadable: true,
		Loadable:     true,
	},
	{
		CanonicalID: DefaultQualityModel,
		Aliases: []string{
			"quality",
			"multilingual-e5-small",
			DefaultQualityModel,
		},
		Kind: KindEmbedding,
		Profile: &ModelProfileSpec{
			Name:               "quality",
			Provider:           "builtin",
			Model:              DefaultQualityModel,
			ModelRevision:      "multilingual-e5-small@1",
			Dimension:          384,
			SupportsTruncation: false,
			Normalize:          true,
			BatchSize:          8,
			QueryPrefix:        "query: ",
			DocumentPrefix:     "passage: ",
			Pooling:            PoolingMean,
			LowPriority:        true,
		},
		Provider:         "builtin",
		License:          "MIT",
		ModelRevision:    "multilingual-e5-small@1",
		UpstreamRevision: "614241f622f53c4eeff9890bdc4f31cfecc418b3",
		RequiredFiles: []string{
			"onnx/model.onnx",
			"tokenizer.json",
			"config.json",
			"special_tokens_map.json",
			"tokenizer_config.json",
		},
		ONNXFile: "onnx/model.onnx",
		ExpectedFiles: []ModelFileSpec{
			{
				Path:   "onnx/model.onnx",
				Size:   470_268_510,
				SHA256: "ca456c06b3a9505ddfd9131408916dd79290368331e7d76bb621f1cba6bc8665",
			},
			{
				Path:   "tokenizer.json",
				Size:   17_082_730,
				SHA256: "0b44a9d7b51c3c62626640cda0e2c2f70fdacdc25bbbd68038369d14ebdf4c39",
			},
			{
				Path:   "config.json",
				Size:   655,
				SHA256: "69137736cab8b8903a07fe8afaafdda25aac55415a12a55d1bffa9f581abf959",
			},
			{
				Path:   "special_tokens_map.json",
				Size:   167,
				SHA256: "d05497f1da52c5e09554c0cd874037a083e1dc1b9cfd48034d1c717f1afc07a7",
			},
			{
				Path:   "tokenizer_config.json",
				Size:   443,
				SHA256: "a1d6bc8734a6f635dc158508bef000f8e2e5a759c7d92f984b2c86e5ff53425b",
			},
		},
		Pooling:      PoolingMean,
		Preparable:   true,
		Downloadable: true,
		Loadable:     true,
	},
	{
		CanonicalID: DefaultMaxModel,
		Aliases: []string{
			"max",
			"bge-m3",
			DefaultMaxModel,
		},
		Kind: KindEmbedding,
		Profile: &ModelProfileSpec{
			Name:               "max",
			Provider:           "builtin",
			Model:              DefaultMaxModel,
			ModelRevision:      "bge-m3@1",
			Dimension:          1024,
			SupportsTruncation: false,
			Normalize:          true,
			BatchSize:          4,
			Pooling:            PoolingCls,
			LowPriority:        true,
		},
		Provider:         "builtin",
		License:          "MIT",
		ModelRevision:    "bge-m3@1",
		UpstreamRevision: "5617a9f61b028005a4858fdac845db406aefb181",
		RequiredFiles: []string{
			"onnx/model.onnx",
			"onnx/model.onnx_data",
			"onnx/Constant_7_attr__value",
			"tokenizer.json",
			"config.json",
			"special_tokens_map.json",
			"tokenizer_config.json",
		},
		ONNXFile: "onnx/model.onnx",
		ExpectedFiles: []ModelFileSpec{
			{
				Path:   "onnx/model.onnx",
				Size:   724_923,
				SHA256: "f84251230831afb359ab26d9fd37d5936d4d9bb5d1d5410e66442f630f24435b",
			},
			{
				Path:   "onnx/model.onnx_data",
				Size:   2_266_820_608,
				SHA256: "1eebfb28493f67bba03ce0ef64bfdc7fc5a3bd9d7493f818bb1d78cd798416b4",
			},
			{
				Path:   "onnx/Constant_7_attr__value",
				Size:   65_552,
				SHA256: "cdf16f72c5d07b36484056e601ed9687f78477e5d85cee85a34f2406b7fb5906",
			},
			{
				Path:   "tokenizer.json",
				Size:   17_098_108,
				SHA256: "21106b6d7dab2952c1d496fb21d5dc9db75c28ed361a05f5020bbba27810dd08",
			},
			{
				Path:   "config.json",
				Size:   687,
				SHA256: "26159e7ad065073448460117eb24b7a4572f6f4e78eadff65dc0a11c052449fa",
			},
			{
				Path:   "special_tokens_map.json",
				Size:   964,
				SHA256: "8c785abebea9ae3257b61681b4e6fd8365ceafde980c21970d001e834cf10835",
			},
			{
				Path:   "tokenizer_config.json",
				Size:   444,
				SHA256: "a62b2b6784f990259fddef5f16388693a8043be4f69179e6a5257eeb3f9abac4",
			},
		},
		Pooling:      PoolingCls,
		Preparable:   true,
		Downloadable: true,
		Loadable:     true,
	},
	{
		CanonicalID: DefaultRerankerModel,
		Aliases: []string{
			"reranker",
			"bge-reranker-base",
			DefaultRerankerModel,
		},
		Kind:             KindReranker,
		Provider:         "builtin",
		License:          "MIT",
		ModelRevision:    "bge-reranker-base@1",
		UpstreamRevision: "2cfc18c9415c912f9d8155881c133215df768a70",
		RequiredFiles: []string{
			"onnx/model.onnx",
			"tokenizer.json",
			"config.json",
			"special_tokens_map.json",
			"tokenizer_config.json",
		},
		ONNXFile: "onnx/model.onnx",
		ExpectedFiles: []ModelFileSpec{
			{
				Path:   "onnx/model.onnx",
				Size:   1_112_459_588,
				SHA256: "15b9a8c3da82eddf263df571281166e00e9308fe19d077084b642ebfcaf06d2b",
			},
			{
				Path:   "tokenizer.json",
				Size:   17_098_107,
				SHA256: "9eb652ac4e40cc093272bbbe0f55d521cf67570060227109b5cdc20945a4489e",
			},
			{
				Path:   "config.json",
				Size:   799,
				SHA256: "289adf7ada1eb6b4afa7589a48a032d45a076cf2e46dcdb3b4cabc33be14f708",
			},
			{
				Path:   "special_tokens_map.json",
				Size:   279,
				SHA256: "d5469a60db23249c7f8945013d78df30b44b6bf686c6bb4740f4223f77b1b535",
			},
			{
				Path:   "tokenizer_config.json",
				Size:   443,
				SHA256: "a1d6bc8734a6f635dc158508bef000f8e2e5a759c7d92f984b2c86e5ff53425b",
			},
		},
		Preparable:   true,
		Downloadable: true,
		Loadable:     true,
	},
}

// Catalog returns a copy of all known pinned models in the catalog.
func Catalog() []ModelSpec {
	out := make([]ModelSpec, len(catalogSpecs))
	for i, s := range catalogSpecs {
		out[i] = cloneModelSpec(s)
	}
	return out
}

func cloneModelSpec(s ModelSpec) ModelSpec {
	s.Aliases = slices.Clone(s.Aliases)
	s.RequiredFiles = slices.Clone(s.RequiredFiles)
	s.ExpectedFiles = slices.Clone(s.ExpectedFiles)
	if s.Profile != nil {
		p := *s.Profile
		s.Profile = &p
	}
	return s
}

// LookupSpec resolves a canonical model ID, short name, or profile name (case-insensitive)
// to its pinned ModelSpec.
func LookupSpec(idOrAlias string) (ModelSpec, bool) {
	needle := strings.ToLower(strings.TrimSpace(idOrAlias))
	if needle == "" {
		return ModelSpec{}, false
	}
	for _, s := range catalogSpecs {
		if strings.ToLower(s.CanonicalID) == needle {
			return cloneModelSpec(s), true
		}
		for _, a := range s.Aliases {
			if strings.ToLower(a) == needle {
				return cloneModelSpec(s), true
			}
		}
	}
	return ModelSpec{}, false
}

// BuiltinProfiles returns all built-in embedding profile specs (`fast`, `quality`, `max`).
func BuiltinProfiles() []ModelProfileSpec {
	var out []ModelProfileSpec
	for _, s := range catalogSpecs {
		if s.Kind == KindEmbedding && s.Profile != nil && s.Loadable {
			out = append(out, *s.Profile)
		}
	}
	return out
}

// ResolveProfile looks up a built-in embedding profile by profile name ("fast",
// "quality", "max") or model alias/ID.
func ResolveProfile(nameOrModel string) (ModelProfileSpec, bool) {
	spec, ok := LookupSpec(nameOrModel)
	if !ok || spec.Kind != KindEmbedding || spec.Profile == nil {
		return ModelProfileSpec{}, false
	}
	return *spec.Profile, true
}

// ExpectedFile looks up relative inside files.
func ExpectedFile(files []ModelFileSpec, relative string) (ModelFileSpec, bool) {
	for _, f := range files {
		if f.Path == relative {
			return f, true
		}
	}
	return ModelFileSpec{}, false
}
