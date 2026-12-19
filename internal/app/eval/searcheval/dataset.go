package searcheval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/migrations"
)

const defaultEvalModelID = "synth/topic-256#d=256&q=int8"

// CorpusConfig controls synthetic standard test library generation (spec.md §9.5, §9.6).
type CorpusConfig struct {
	NumPapers      int
	NumFulltext    int
	ChunksPerPaper int
	Dim            int
	Seed           int64
}

// EvalQuery is a single evaluation test case for §9.5 (paper-level and/or passage-level).
type EvalQuery struct {
	ID             string   `json:"id"`
	Language       string   `json:"language,omitempty"` // "en", "zh", "ja"
	Category       string   `json:"category"`           // "lexical", "semantic", "hybrid", "cjk", "cross_lingual"
	Query          string   `json:"query"`
	RelevantPapers []string `json:"relevant_papers"`
	ExpectedQuotes []string `json:"expected_quotes"`
}

// ExternalChunk represents an optional structured chunk with section and page metadata.
type ExternalChunk struct {
	SectionPath string `json:"section_path,omitempty"`
	PageStart   int    `json:"page_start,omitempty"`
	PageEnd     int    `json:"page_end,omitempty"`
	Text        string `json:"text"`
	// Kind is the chunks.kind value ("text" when empty; "note" and "annotation"
	// for user-authored material expanded from ExternalPaper.Notes/Annotations).
	Kind string `json:"kind,omitempty"`
}

// ExternalAnnotation is a user annotation attached to an external dataset paper.
// It is seeded as a kind='annotation' chunk with the same "quote\ncomment" text
// layout the product's chunk.ReplaceAttachmentAnnotationsTx writes.
type ExternalAnnotation struct {
	Page    int    `json:"page,omitempty"`
	Text    string `json:"text,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// ExternalDataset defines an optional JSON dataset file (e.g. LitSearch subset + quote pairs).
type ExternalDataset struct {
	Papers  []ExternalPaper `json:"papers"`
	Queries []EvalQuery     `json:"queries"`
}

// ExternalPaper represents a paper entry in an external JSON dataset.
type ExternalPaper struct {
	ID            string   `json:"id"`
	ArXivID       string   `json:"arxiv_id,omitempty"`
	LanguageFocus string   `json:"language_focus,omitempty"`
	Title         string   `json:"title"`
	Abstract      string   `json:"abstract"`
	Year          int      `json:"year"`
	Venue         string   `json:"venue"`
	Authors       []string `json:"authors"`
	Tags          []string `json:"tags"`
	Private       bool     `json:"private,omitempty"`
	// Notes are Markdown note bodies: indexed in paper_fts.notes and as kind='note' chunks.
	Notes []string `json:"notes,omitempty"`
	// Annotations are indexed as kind='annotation' chunks.
	Annotations   []ExternalAnnotation `json:"annotations,omitempty"`
	Chunks        []string             `json:"chunks,omitempty"`
	SectionChunks []ExternalChunk      `json:"section_chunks,omitempty"`
}

// SeedStats captures indexing timings for an evaluation corpus seed pass.
type SeedStats struct {
	ChunkCount int
	// Papers is the number of papers seeded (gold plus loaded distractors).
	Papers int
	// DistractorsLoaded / DistractorsSkipped count distractor manifest entries with and
	// without a parsed chunk file in the chunk cache (skipped: PDF missing or unparsable).
	DistractorsLoaded  int
	DistractorsSkipped int
	// DBBytes is the on-disk size of the seeded SQLite file after commit.
	DBBytes   int64
	EmbedMS   float64
	DBWriteMS float64
	TotalMS   float64
}

type topicSpec struct {
	name       string
	tag        string
	venue      string
	venueShort string
	keywords   []string
	paraphrase string
	semQuery   string // conceptual synonym query with zero verbatim overlap with paraphrase
	cjkTerm    string
	cjkPhrase  string
	bodyTerms  []string
}

// SamplePaperFields returns deterministic fields from the first evaluation topic for benchmarks.
func SamplePaperFields() (title, abstract, venue, tag, chunkText string) {
	t := evalTopics[0]
	return t.name, t.paraphrase, t.venue, t.tag, t.cjkPhrase + " " + t.paraphrase
}

var evalTopics = []topicSpec{
	{
		name:       "Contrastive Tabular Representation Learning",
		tag:        "tabular",
		venue:      "International Conference on Learning Representations",
		venueShort: "ICLR",
		keywords:   []string{"contrastive", "tabular", "corruption", "self-supervised"},
		paraphrase: "aligning perturbed feature views for structured spreadsheet records without labels",
		semQuery:   "unlabeled representation learning on relational table columns via noise augmentation",
		cjkTerm:    "表格对比学习",
		cjkPhrase:  "通过特征掩码与双视图对齐提升表格数据表征质量",
		bodyTerms:  []string{"SCARF", "random feature masking", "InfoNCE objective", "downstream classification"},
	},
	{
		name:       "KV-Cache Quantization and Eviction",
		tag:        "llm-inference",
		venue:      "Neural Information Processing Systems",
		venueShort: "NeurIPS",
		keywords:   []string{"kv-cache", "quantization", "eviction", "autoregressive"},
		paraphrase: "compressing attention state memory footprint during long-context token generation",
		semQuery:   "reducing transformer key-value buffer RAM usage in extended sequence decoding",
		cjkTerm:    "键值缓存压缩",
		cjkPhrase:  "长上下文推理阶段对注意力键值张量进行低比特量化与淘汰",
		bodyTerms:  []string{"per-channel int4", "heavy-hitter tokens", "streaming decoding", "HBM bandwidth"},
	},
	{
		name:       "Speculative Decoding Acceleration",
		tag:        "decoding",
		venue:      "International Conference on Machine Learning",
		venueShort: "ICML",
		keywords:   []string{"speculative", "draft", "verification", "latency"},
		paraphrase: "parallel target-model validation of guessed token sequences from a compact proposer",
		semQuery:   "accelerating language generation with auxiliary lightweight predictor verification",
		cjkTerm:    "投机采样",
		cjkPhrase:  "利用小模型草稿预测并由大模型并行校验以降低解码延迟",
		bodyTerms:  []string{"acceptance rate", "lossless sampling", "tree attention", "wall-clock speedup"},
	},
	{
		name:       "Retrieval-Augmented Evidence Grounding",
		tag:        "rag",
		venue:      "Association for Computational Linguistics",
		venueShort: "ACL",
		keywords:   []string{"retrieval", "grounding", "citation", "hallucination"},
		paraphrase: "anchoring generated answers to verifiable source excerpts from external corpora",
		semQuery:   "mitigating fabricated claims by linking model responses to trusted documents",
		cjkTerm:    "检索增强",
		cjkPhrase:  "将生成结果锚定到可追溯的原始文献片段以减少幻觉",
		bodyTerms:  []string{"reciprocal rank fusion", "dense passage index", "attribution precision", "multi-hop QA"},
	},
	{
		name:       "Graph Message Passing Expressivity",
		tag:        "gnn",
		venue:      "International Conference on Learning Representations",
		venueShort: "ICLR",
		keywords:   []string{"graph", "message-passing", "isomorphism", "spectral"},
		paraphrase: "distinguishing non-isomorphic network topologies beyond Weisfeiler-Lehman bounds",
		semQuery:   "increasing structural discrimination power of relational node neighborhood aggregators",
		cjkTerm:    "图神经网络",
		cjkPhrase:  "基于子结构编码增强图消息传递对拓扑同构的判别能力",
		bodyTerms:  []string{"subgraph aggregation", "Laplacian eigenvectors", "molecular property", "oversquashing"},
	},
	{
		name:       "Score-Based Diffusion Samplers",
		tag:        "diffusion",
		venue:      "Computer Vision and Pattern Recognition",
		venueShort: "CVPR",
		keywords:   []string{"diffusion", "score-matching", "flow", "denoising"},
		paraphrase: "reversing stochastic differential noise trajectories for high-fidelity synthesis",
		semQuery:   "iterative image generation via continuous probability ODE trajectory integration",
		cjkTerm:    "扩散模型",
		cjkPhrase:  "通过常微分概率流求解器在少步数下完成高质量图像生成",
		bodyTerms:  []string{"DDIM solver", "classifier-free guidance", "noise schedule", "FID score"},
	},
	{
		name:       "Embedded Vector Index Compaction",
		tag:        "database",
		venue:      "VLDB Endowment",
		venueShort: "VLDB",
		keywords:   []string{"sqlite", "quantized", "bitmap", "ann"},
		paraphrase: "in-process similarity search over int8 embeddings with predicate bitset filtering",
		semQuery:   "local desktop nearest-neighbor lookup combining flat memory vectors and bitmasks",
		cjkTerm:    "向量索引",
		cjkPhrase:  "在嵌入式数据库进程内实现带位图过滤的量化向量近邻检索",
		bodyTerms:  []string{"contiguous memory layout", "SIMD dot product", "incremental WAL sync", "p95 latency"},
	},
	{
		name:       "PDF Layout Coordinate Recovery",
		tag:        "document-ai",
		venue:      "Document Analysis and Recognition",
		venueShort: "ICDAR",
		keywords:   []string{"layout", "bounding-box", "two-column", "parsing"},
		paraphrase: "reconstructing reading order and normalized page rectangles from scholarly PDFs",
		semQuery:   "extracting multi-column scientific article geometry and visual region coordinates",
		cjkTerm:    "版面解析",
		cjkPhrase:  "恢复双栏学术论文的阅读顺序与页面坐标矩形定位",
		bodyTerms:  []string{"CropBox origin", "TEI XML alignment", "table markdown", "formula detection"},
	},
	{
		name:       "Federated Differential Privacy",
		tag:        "privacy",
		venue:      "IEEE Symposium on Security and Privacy",
		venueShort: "S&P",
		keywords:   []string{"federated", "differential-privacy", "gradient", "clipping"},
		paraphrase: "bounding per-client leakage during decentralized parameter aggregation rounds",
		semQuery:   "protecting distributed participant training updates with calibrated statistical noise",
		cjkTerm:    "差分隐私",
		cjkPhrase:  "在去中心化协作训练中通过梯度裁剪与加噪保障隐私预算",
		bodyTerms:  []string{"Renyi accounting", "secure aggregation", "non-IID clients", "utility tradeoff"},
	},
	{
		name:       "Mixture-of-Experts Routing Balance",
		tag:        "moe",
		venue:      "Neural Information Processing Systems",
		venueShort: "NeurIPS",
		keywords:   []string{"mixture-of-experts", "routing", "load-balancing", "sparse"},
		paraphrase: "preventing expert collapse via auxiliary capacity allocation across tokens",
		semQuery:   "stabilizing sparse subnetwork dispatch utilization across distributed GPUs",
		cjkTerm:    "混合专家",
		cjkPhrase:  "利用负载均衡损失避免稀疏门控路由中的专家坍缩现象",
		bodyTerms:  []string{"top-2 gating", "all-to-all dispatch", "token dropping", "FLOP efficiency"},
	},
	{
		name:       "Zero-Knowledge Proof Folding",
		tag:        "crypto",
		venue:      "CRYPTO",
		venueShort: "CRYPTO",
		keywords:   []string{"folding", "snark", "accumulation", "witness"},
		paraphrase: "amortizing recursive arithmetic constraint verification into single-step checks",
		semQuery:   "succinct cryptographic incrementality merging multi-instance circuit checks",
		cjkTerm:    "零知识证明",
		cjkPhrase:  "通过折叠方案将多步算术约束递归归约为单次轻量验证",
		bodyTerms:  []string{"relaxed R1CS", "Pedersen commitment", "prover overhead", "Nova scheme"},
	},
	{
		name:       "Compiler Loop Vectorization",
		tag:        "compilers",
		venue:      "Programming Language Design and Implementation",
		venueShort: "PLDI",
		keywords:   []string{"polyhedral", "simd", "vectorization", "alias"},
		paraphrase: "transforming affine nested iterations for wide register parallel execution",
		semQuery:   "static dependency analysis emitting hardware data-parallel lane instructions",
		cjkTerm:    "循环向量化",
		cjkPhrase:  "结合多面体依赖分析自动将嵌套循环映射至宽指令流水线",
		bodyTerms:  []string{"LLVM IR pass", "stride-1 access", "dependence graph", "register pressure"},
	},
}

// SynthEmbedder is a deterministic offline embedder mapping topic vocabulary and
// query strings into L2-normalized vectors in R^dim for repeatable quality & scale eval.
type SynthEmbedder struct {
	modelID string
	dim     int
	anchors [][]float32 // one orthogonal-ish anchor per topic
}

// NewSynthEmbedder builds a deterministic SynthEmbedder for dim dimensions.
func NewSynthEmbedder(dim int) *SynthEmbedder {
	if dim <= 0 {
		dim = 256
	}
	rng := rand.New(rand.NewSource(42))
	anchors := make([][]float32, len(evalTopics))
	for t := range evalTopics {
		v := make([]float32, dim)
		for d := 0; d < dim; d++ {
			v[d] = float32(rng.NormFloat64())
		}
		normed, _ := embed.NormalizeL2(v)
		anchors[t] = normed
	}
	return &SynthEmbedder{
		modelID: defaultEvalModelID,
		dim:     dim,
		anchors: anchors,
	}
}

func (e *SynthEmbedder) ModelID() string { return e.modelID }
func (e *SynthEmbedder) Dim() int        { return e.dim }

func (e *SynthEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = e.projectText(text)
	}
	return out, nil
}

func (e *SynthEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	return e.projectText(text), nil
}

// projectText creates an L2-normalized vector weighted toward matching topic anchors
// plus deterministic hashed n-gram features so semantically related paraphrases align.
func (e *SynthEmbedder) projectText(text string) []float32 {
	low := strings.ToLower(text)
	vec := make([]float32, e.dim)

	topicHits := 0
	for ti, tp := range evalTopics {
		weight := float32(0)
		for _, kw := range tp.keywords {
			if strings.Contains(low, strings.ToLower(kw)) {
				weight += 2.0
			}
		}
		for _, bt := range tp.bodyTerms {
			if strings.Contains(low, strings.ToLower(bt)) {
				weight += 2.0
			}
		}
		if strings.Contains(text, tp.cjkTerm) {
			weight += 3.0
		}
		// Match paraphrase concepts (word overlap >= 2 meaningful words).
		paraWords := strings.Fields(tp.paraphrase)
		overlap := 0
		for _, pw := range paraWords {
			if len(pw) >= 5 && strings.Contains(low, pw) {
				overlap++
			}
		}
		if overlap >= 2 {
			weight += float32(overlap) * 1.8
		}
		// Match conceptual semantic-query synonyms onto the same topic anchor.
		semWords := strings.Fields(tp.semQuery)
		semOverlap := 0
		for _, sw := range semWords {
			if len(sw) >= 5 && strings.Contains(low, sw) {
				semOverlap++
			}
		}
		if semOverlap >= 2 {
			weight += float32(semOverlap) * 1.8
		}
		if weight > 0 {
			topicHits++
			for d := 0; d < e.dim; d++ {
				vec[d] += weight * e.anchors[ti][d]
			}
		}
	}

	// Add hashed character trigram residual so specific entities/phrases also align.
	h := fnv.New64a()
	runes := []rune(low)
	for i := 0; i < len(runes); i++ {
		end := min(len(runes), i+4)
		h.Reset()
		_, _ = h.Write([]byte(string(runes[i:end])))
		hv := h.Sum64()
		idx := int(hv % uint64(e.dim))
		sign := float32(1.0)
		if (hv>>63)&1 == 1 {
			sign = -1.0
		}
		scale := float32(0.08)
		if topicHits == 0 {
			scale = 1.0
		}
		vec[idx] += sign * scale
	}

	normed, err := embed.NormalizeL2(vec)
	if err != nil {
		out := make([]float32, e.dim)
		out[0] = 1
		return out
	}
	return normed
}

// OpenEvalDB opens a SQLite evaluation database with WAL/FK/cache pragmas.
func OpenEvalDB(dbPath string) (*sql.DB, error) {
	return openEvalDB(dbPath)
}

func openEvalDB(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA cache_size=-65536;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %q: %w", pragma, err)
		}
	}
	return db, nil
}

func ensureNewDBPath(dbPath string) error {
	if _, err := os.Stat(dbPath); err == nil {
		return fmt.Errorf("database %s already exists; refusing to delete or overwrite", dbPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat database %s: %w", dbPath, err)
	}
	return nil
}

// SeedSyntheticCorpus builds a fresh SQLite database at dbPath populated with
// cfg.NumPapers papers (cfg.NumFulltext with fulltext chunks) and returns
// ground-truth evaluation queries covering lexical, semantic, hybrid, and CJK cases.
func SeedSyntheticCorpus(ctx context.Context, dbPath string, cfg CorpusConfig) ([]EvalQuery, *SynthEmbedder, error) {
	if cfg.NumPapers <= 0 {
		cfg.NumPapers = 10_000
	}
	if cfg.NumFulltext <= 0 || cfg.NumFulltext > cfg.NumPapers {
		cfg.NumFulltext = min(cfg.NumPapers, 5_000)
	}
	if cfg.ChunksPerPaper <= 0 {
		cfg.ChunksPerPaper = 80
	}
	if cfg.Dim <= 0 {
		cfg.Dim = 256
	}
	if cfg.Seed == 0 {
		cfg.Seed = 20261205
	}

	if err := ensureNewDBPath(dbPath); err != nil {
		return nil, nil, err
	}

	db, err := openEvalDB(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	if err := applyEvalMigrations(ctx, db); err != nil {
		return nil, nil, err
	}

	emb := NewSynthEmbedder(cfg.Dim)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
		VALUES (?, 'synth', 'topic-256', ?, ?, 1, 'int8', '', 1)`,
		emb.ModelID(), cfg.Dim, cfg.Dim,
	); err != nil {
		return nil, nil, fmt.Errorf("insert model: %w", err)
	}

	rng := rand.New(rand.NewSource(cfg.Seed))
	baseTime := int64(1_700_000_000_000)

	// Precompute topic-specific int8 vectors and small orthogonal jitter patterns
	// to keep 400k embedding generation fast (<2s) while preserving realistic cosine geometry.
	topicBaseVecs := make([][]float32, len(evalTopics))
	for i := range evalTopics {
		topicBaseVecs[i] = emb.anchors[i]
	}

	// Select one "needle" paper per topic (among the first len(evalTopics) fulltext papers)
	// with unique landmark passages for deterministic quality evaluation.
	var evalQueries []EvalQuery
	broadTargets := [][]string{nil, nil, nil}
	broadTerms := []string{"benchmarking", "scalability", "evaluation"}
	metaOnlyCount := min(6, max(0, cfg.NumPapers-cfg.NumFulltext))

	const batchPapers = 250
	for start := 0; start < cfg.NumPapers; start += batchPapers {
		end := min(start+batchPapers, cfg.NumPapers)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, nil, err
		}

		paperStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, year, venue, venue_short, citation_key, doi, arxiv_id, rating, added_at, updated_at)
			VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		paperFTSStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO paper_fts (rowid, title, creators, abstract, venue, tags, notes)
			VALUES (?, ?, ?, ?, ?, ?, '')`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		tagInsertStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO tags (id, name) VALUES (?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		paperTagStmt, err := tx.PrepareContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id) VALUES (?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		creatorStmt, err := tx.PrepareContext(ctx, `INSERT INTO creators (id, family, given) VALUES (?, ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		paperCreatorStmt, err := tx.PrepareContext(ctx, `INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 0)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		attStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 102400, 1000, 12, 'ok', ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}
		embStmt, err := tx.PrepareContext(ctx, `INSERT INTO paper_embeddings (paper_id, model_id, input_hash, vec, updated_at) VALUES (?, ?, 'synth', ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return nil, nil, err
		}

		for idx := start; idx < end; idx++ {
			seq := int64(idx + 1)
			uid, err := uuid.NewV7()
			if err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			paperID := uid.String()
			tp := evalTopics[idx%len(evalTopics)]
			topicIdx := idx % len(evalTopics)
			year := 2018 + (idx % 8)
			rating := idx % 6
			addedAt := baseTime + int64(idx)*1000
			isNeedle := idx < len(evalTopics)
			isMetaOnlyNeedle := idx >= cfg.NumFulltext && idx < cfg.NumFulltext+metaOnlyCount
			metaSlot := idx - cfg.NumFulltext

			var title, abstract string
			var doiVal, arxivVal any
			if isNeedle {
				extraBroad := ""
				if idx < 9 {
					btIdx := idx % len(broadTerms)
					extraBroad = " " + broadTerms[btIdx]
					broadTargets[btIdx] = append(broadTargets[btIdx], paperID)
				}
				title = fmt.Sprintf("Landmark Study on %s (%s)%s #%d", tp.name, tp.cjkTerm, extraBroad, idx)
				abstract = fmt.Sprintf("We investigate %s and %s. %s.",
					strings.Join(tp.keywords, " "), tp.bodyTerms[0], tp.cjkPhrase)
				if idx < 6 {
					doiStr := fmt.Sprintf("10.1145/eval.%04d.%d", year, idx)
					arxivStr := fmt.Sprintf("2401.%05d", 10000+idx)
					doiVal = doiStr
					arxivVal = arxivStr
					switch idx % 3 {
					case 0:
						evalQueries = append(evalQueries, EvalQuery{
							ID:             fmt.Sprintf("q-ident-ck-%d", idx),
							Category:       "identifier",
							Query:          fmt.Sprintf("scholar%d_%d", year, idx),
							RelevantPapers: []string{paperID},
						})
					case 1:
						evalQueries = append(evalQueries, EvalQuery{
							ID:             fmt.Sprintf("q-ident-doi-%d", idx),
							Category:       "identifier",
							Query:          doiStr,
							RelevantPapers: []string{paperID},
						})
					case 2:
						evalQueries = append(evalQueries, EvalQuery{
							ID:             fmt.Sprintf("q-ident-arxiv-%d", idx),
							Category:       "identifier",
							Query:          arxivStr,
							RelevantPapers: []string{paperID},
						})
					}
				}
			} else if isMetaOnlyNeedle {
				tok := fmt.Sprintf("monograph%02d", metaSlot)
				title = fmt.Sprintf("Unparsed %s on %s and %s", tok, tp.name, tp.keywords[0])
				abstract = fmt.Sprintf("Comprehensive metadata-only %s analysis of %s in %s.", tok, tp.name, tp.venueShort)
				evalQueries = append(evalQueries, EvalQuery{
					ID:             fmt.Sprintf("q-metaonly-%d", metaSlot),
					Category:       "metadata_only",
					Query:          fmt.Sprintf("%s %s", tok, tp.keywords[0]),
					RelevantPapers: []string{paperID},
				})
			} else {
				title = fmt.Sprintf("Empirical Study #%d: %s with %s", idx, tp.name, tp.bodyTerms[idx%len(tp.bodyTerms)])
				abstract = fmt.Sprintf("Experimental analysis #%d covering %s in %s benchmarks.",
					idx, tp.keywords[idx%len(tp.keywords)], tp.venueShort)
			}

			authorGiven := fmt.Sprintf("Author%d", idx%200)
			authorFamily := fmt.Sprintf("Scholar%d", (idx/200)%50)
			citeKey := fmt.Sprintf("scholar%d_%d", year, idx)

			if _, err := paperStmt.ExecContext(ctx,
				paperID, seq, title, abstract, year, tp.venue, tp.venueShort, citeKey, doiVal, arxivVal, rating, addedAt, addedAt,
			); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			if _, err := paperFTSStmt.ExecContext(ctx, seq,
				ftsindex.IndexText(title),
				ftsindex.IndexText(authorGiven+" "+authorFamily),
				ftsindex.IndexText(abstract),
				ftsindex.IndexText(tp.venue+" "+tp.venueShort),
				ftsindex.IndexText(tp.tag),
			); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			tagID := "tag-" + tp.tag
			if _, err := tagInsertStmt.ExecContext(ctx, tagID, tp.tag); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			if _, err := paperTagStmt.ExecContext(ctx, paperID, tagID); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			creatorID := fmt.Sprintf("cr-%d", idx)
			if _, err := creatorStmt.ExecContext(ctx, creatorID, authorFamily, authorGiven); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}
			if _, err := paperCreatorStmt.ExecContext(ctx, paperID, creatorID); err != nil {
				_ = tx.Rollback()
				return nil, nil, err
			}

			if idx < cfg.NumFulltext {
				attID := fmt.Sprintf("att-%d", idx)
				sha := fmt.Sprintf("%064x", idx+1)
				if _, err := attStmt.ExecContext(ctx,
					attID, paperID, fmt.Sprintf("%s/paper-%d.pdf", paperID, idx), sha, addedAt,
				); err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}

				blocks := make([]docjson.Block, 0, cfg.ChunksPerPaper+4)
				maxPage := 0
				lastSec := ""
				for c := 0; c < cfg.ChunksPerPaper; c++ {
					page := c / 7
					if page > maxPage {
						maxPage = page
					}
					sec := fmt.Sprintf("Section %d", (c/10)+1)
					if sec != lastSec {
						blocks = append(blocks, docjson.Block{
							ID:          fmt.Sprintf("h-%d-%d", idx, c),
							Type:        docjson.BlockHeading,
							Level:       1,
							SectionPath: []string{sec},
							Text:        sec,
							Spans:       []docjson.Span{docjson.RectSpan(page, model.Rect{72, 80, 320, 100})},
						})
						lastSec = sec
					}

					var ctext string
					if isNeedle && c == 0 {
						ctext = fmt.Sprintf("Landmark finding for %s (%s): %s outperforms baseline using %s.",
							tp.name, tp.cjkTerm, tp.bodyTerms[0], tp.bodyTerms[1])
						evalQueries = append(evalQueries,
							EvalQuery{
								ID:             fmt.Sprintf("q-lex-%d", topicIdx),
								Category:       "lexical",
								Query:          fmt.Sprintf("%s %s", tp.bodyTerms[0], tp.bodyTerms[1]),
								RelevantPapers: []string{paperID},
								ExpectedQuotes: []string{fmt.Sprintf("%s outperforms baseline using %s", tp.bodyTerms[0], tp.bodyTerms[1])},
							},
							EvalQuery{
								ID:             fmt.Sprintf("q-cjk-%d", topicIdx),
								Category:       "cjk",
								Query:          tp.cjkTerm,
								RelevantPapers: []string{paperID},
								ExpectedQuotes: []string{tp.cjkTerm},
							},
						)
					} else if isNeedle && c == 1 {
						ctext = fmt.Sprintf("Core mechanism of study %d: %s under strict resource limits.", idx, tp.paraphrase)
						evalQueries = append(evalQueries, EvalQuery{
							ID:             fmt.Sprintf("q-sem-%d", topicIdx),
							Category:       "semantic",
							Query:          tp.semQuery,
							RelevantPapers: []string{paperID},
							ExpectedQuotes: []string{tp.paraphrase},
						})
					} else if isNeedle && c == 2 {
						ctext = fmt.Sprintf("Combined evaluation %d: %s achieves %s with %s.",
							idx, tp.bodyTerms[2], tp.paraphrase, tp.bodyTerms[3])
						evalQueries = append(evalQueries, EvalQuery{
							ID:             fmt.Sprintf("q-hyb-%d", topicIdx),
							Category:       "hybrid",
							Query:          fmt.Sprintf("%s %s", tp.bodyTerms[2], tp.paraphrase),
							RelevantPapers: []string{paperID},
							ExpectedQuotes: []string{tp.bodyTerms[2]},
						})
					} else {
						kw := tp.keywords[c%len(tp.keywords)]
						bt := tp.bodyTerms[(c+idx)%len(tp.bodyTerms)]
						ctext = fmt.Sprintf("Section %d paragraph %d for paper %d discusses %s and %s in experimental runs.",
							(c/10)+1, c, idx, kw, bt)
						// Plant body-mention distractors for identifier, metadata_only, and broad_term categories
						// so ranking must genuinely prioritize exact identifiers, L2 title/abstract pseudo-blocks,
						// and title hits over casual body mentions (P1-3).
						if c == 0 && idx >= len(evalTopics) && idx < len(evalTopics)+18 {
							targetIdx := (idx - len(evalTopics)) % 6
							targetYear := 2018 + (targetIdx % 8)
							ctext += fmt.Sprintf(" Earlier work scholar%d_%d (10.1145/eval.%04d.%d, 2401.%05d) studied this.",
								targetYear, targetIdx, targetYear, targetIdx, 10000+targetIdx)
						}
						if c == 1 && metaOnlyCount > 0 && idx >= len(evalTopics) && idx < len(evalTopics)+18 {
							slot := (idx - len(evalTopics)) % metaOnlyCount
							ctext += fmt.Sprintf(" See also monograph%02d for %s background.", slot, kw)
						}
						if c == 0 && idx >= len(evalTopics) && idx%3 == 0 {
							ctext += " Standard " + broadTerms[(idx/3)%len(broadTerms)] + " protocols are applied."
						}
					}

					blocks = append(blocks, docjson.Block{
						ID:          fmt.Sprintf("b-%d-%d", idx, c),
						Type:        docjson.BlockParagraph,
						SectionPath: []string{sec},
						Text:        ctext,
						Spans:       []docjson.Span{docjson.RectSpan(page, model.Rect{72, 120, 520, 210})},
					})
				}

				pages := make([]docjson.Page, maxPage+1)
				for pi := range pages {
					pages[pi] = docjson.Page{Index: pi, Width: 612, Height: 792, Label: fmt.Sprintf("%d", pi+1)}
				}
				doc := &docjson.Document{
					Parser:           "builtin",
					ParserVersion:    "2.0.0",
					ConfigHash:       "eval-synth",
					AttachmentSHA256: sha,
					Pages:            pages,
					Blocks:           blocks,
				}
				prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha, doc, addedAt)
				if err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}
				if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}

				var paperVec []float32
				if isNeedle {
					paperVec = emb.projectText(title + " " + abstract + " " + tp.paraphrase + " " + tp.semQuery)
				} else {
					paperVec = makeTopicJitteredVec(topicBaseVecs[topicIdx], rng, false)
				}
				qVec := embed.QuantizeInt8(paperVec)
				if _, err := embStmt.ExecContext(ctx, paperID, emb.ModelID(), vindex.EncodeInt8(qVec), addedAt); err != nil {
					_ = tx.Rollback()
					return nil, nil, err
				}
			}
		}

		for _, stmt := range []*sql.Stmt{
			paperStmt, paperFTSStmt, tagInsertStmt, paperTagStmt,
			creatorStmt, paperCreatorStmt, attStmt, embStmt,
		} {
			_ = stmt.Close()
		}
		if err := tx.Commit(); err != nil {
			return nil, nil, err
		}
	}

	for i, term := range broadTerms {
		if len(broadTargets[i]) > 0 {
			evalQueries = append(evalQueries, EvalQuery{
				ID:             fmt.Sprintf("q-broad-%d", i),
				Category:       "broad_term",
				Query:          term,
				RelevantPapers: broadTargets[i],
			})
		}
	}

	return evalQueries, emb, nil
}

func makeTopicJitteredVec(base []float32, rng *rand.Rand, suppress bool) []float32 {
	out := make([]float32, len(base))
	// Background chunks sit further from the exact needle query by adding noise.
	noiseScale := float32(0.85)
	if suppress {
		noiseScale = 1.2
	}
	for i, b := range base {
		out[i] = b*0.35 + float32(rng.Float64()*2-1)*noiseScale
	}
	n, _ := embed.NormalizeL2(out)
	return n
}

// LoadExternalDataset loads an ExternalDataset from either a single JSON file
// or a directory containing manifest.json, papers/*.json, and queries.json.
func LoadExternalDataset(path string) (*ExternalDataset, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat dataset %s: %w", path, err)
	}
	if !info.IsDir() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read dataset %s: %w", path, err)
		}
		var ds ExternalDataset
		if err := json.Unmarshal(raw, &ds); err != nil {
			return nil, fmt.Errorf("parse dataset %s: %w", path, err)
		}
		return &ds, nil
	}

	manifestRaw, err := os.ReadFile(filepath.Join(path, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read dataset manifest %s/manifest.json: %w", path, err)
	}
	var manifest struct {
		Papers []ExternalPaper `json:"papers"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, fmt.Errorf("parse dataset manifest: %w", err)
	}

	papersRoot, err := os.OpenRoot(filepath.Join(path, "papers"))
	if err != nil {
		return nil, fmt.Errorf("open dataset papers dir %s/papers: %w", path, err)
	}
	defer papersRoot.Close()

	for i := range manifest.Papers {
		p := &manifest.Papers[i]
		candidates := make([]string, 0, 2)
		for _, rawID := range []string{p.ArXivID, p.ID} {
			id := strings.TrimSpace(rawID)
			if id == "" {
				continue
			}
			if !isSafeDatasetPaperKey(id) {
				return nil, fmt.Errorf("invalid paper identifier %q (path separators and traversal are forbidden)", id)
			}
			candidates = append(candidates, id+".json")
		}

		loadedFile := false
		for _, relFile := range candidates {
			rawPaper, rErr := papersRoot.ReadFile(relFile)
			if rErr != nil {
				if errors.Is(rErr, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("read paper chunks %s/papers/%s: %w", path, relFile, rErr)
			}
			var pf ExternalPaper
			if err := json.Unmarshal(rawPaper, &pf); err != nil {
				return nil, fmt.Errorf("parse paper chunks %s/papers/%s: %w", path, relFile, err)
			}
			if len(pf.SectionChunks) > 0 {
				p.SectionChunks = pf.SectionChunks
			}
			if len(pf.Chunks) > 0 {
				p.Chunks = pf.Chunks
			}
			loadedFile = true
			break
		}
		if len(p.SectionChunks) == 0 && len(p.Chunks) == 0 {
			if !loadedFile {
				return nil, fmt.Errorf("load paper chunks for %q (%s): missing chunk file under %s/papers", p.ID, p.Title, path)
			}
			return nil, fmt.Errorf("load paper chunks for %q (%s): chunk file under %s/papers contains 0 chunks", p.ID, p.Title, path)
		}
	}

	qRaw, err := os.ReadFile(filepath.Join(path, "queries.json"))
	if err != nil {
		return nil, fmt.Errorf("read dataset queries %s/queries.json: %w", path, err)
	}
	var qWrap struct {
		Queries []EvalQuery `json:"queries"`
	}
	if err := json.Unmarshal(qRaw, &qWrap); err == nil && qWrap.Queries != nil {
		return &ExternalDataset{Papers: manifest.Papers, Queries: qWrap.Queries}, nil
	}
	var qList []EvalQuery
	if err := json.Unmarshal(qRaw, &qList); err != nil {
		return nil, fmt.Errorf("parse dataset queries %s/queries.json: %w", path, err)
	}
	return &ExternalDataset{Papers: manifest.Papers, Queries: qList}, nil
}

func isSafeDatasetPaperKey(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return false
	}
	return true
}

// SeedExternalDataset loads an external JSON dataset (e.g. LitSearch / public arXiv subset)
// into a SQLite database at dbPath using SynthEmbedder and returns its evaluation queries.
func SeedExternalDataset(ctx context.Context, dbPath, jsonPath string, dim int) ([]EvalQuery, *SynthEmbedder, error) {
	synth := NewSynthEmbedder(dim)
	queries, _, err := SeedExternalDatasetWithEmbedder(ctx, dbPath, jsonPath, dim, synth)
	if err != nil {
		return nil, nil, err
	}
	return queries, synth, nil
}

// SeedExternalDatasetWithEmbedder loads an external JSON dataset into a SQLite
// database at dbPath, computing chunk embeddings with emb (or NewSynthEmbedder(dim)
// when emb is nil), and returns its evaluation queries and active embedder.
func SeedExternalDatasetWithEmbedder(ctx context.Context, dbPath, jsonPath string, dim int, emb embed.Embedder) ([]EvalQuery, embed.Embedder, error) {
	queries, usedEmb, _, err := SeedExternalDatasetWithStats(ctx, dbPath, jsonPath, dim, emb)
	return queries, usedEmb, err
}

// SeedExternalDatasetWithStats loads an external JSON dataset (file or directory)
// into dbPath, computing chunk embeddings with emb and returning timing stats.
func SeedExternalDatasetWithStats(ctx context.Context, dbPath, datasetPath string, dim int, emb embed.Embedder) ([]EvalQuery, embed.Embedder, SeedStats, error) {
	return SeedExternalDatasetWithDistractors(ctx, dbPath, datasetPath, DistractorSpec{}, dim, emb)
}

// SeedExternalDatasetWithDistractors is SeedExternalDatasetWithStats with an optional
// distractor pool added to the corpus. Gold labels and queries come from datasetPath only.
func SeedExternalDatasetWithDistractors(ctx context.Context, dbPath, datasetPath string, dist DistractorSpec, dim int, emb embed.Embedder) ([]EvalQuery, embed.Embedder, SeedStats, error) {
	var stats SeedStats
	if err := ensureNewDBPath(dbPath); err != nil {
		return nil, nil, stats, err
	}
	ds, err := LoadExternalDataset(datasetPath)
	if err != nil {
		return nil, nil, stats, err
	}
	if dist.ManifestPath != "" {
		extra, skipped, err := LoadDistractors(dist, ds.Papers)
		if err != nil {
			return nil, nil, stats, err
		}
		ds.Papers = append(ds.Papers, extra...)
		stats.DistractorsLoaded = len(extra)
		stats.DistractorsSkipped = skipped
	}
	stats.Papers = len(ds.Papers)

	if emb == nil {
		emb = NewSynthEmbedder(dim)
	}
	_, isSynth := emb.(*SynthEmbedder)

	totalStart := time.Now()
	paperChunks := make([][]ExternalChunk, len(ds.Papers))
	paperEmbedInputs := make([]string, len(ds.Papers))
	hasPrivate := false
	totalBlocks := 0
	for i, p := range ds.Papers {
		if p.Private {
			hasPrivate = true
		}
		chunks := p.SectionChunks
		if len(chunks) == 0 && len(p.Chunks) > 0 {
			chunks = make([]ExternalChunk, len(p.Chunks))
			for j, text := range p.Chunks {
				chunks[j] = ExternalChunk{SectionPath: "Body", Text: text}
			}
		}
		paperChunks[i] = chunks
		totalBlocks += len(chunks)

		var parts []string
		if t := strings.TrimSpace(p.Title); t != "" {
			parts = append(parts, t)
		}
		if a := strings.TrimSpace(p.Abstract); a != "" {
			parts = append(parts, a)
		}
		seenHeadings := make(map[string]struct{})
		for _, ch := range chunks {
			sec := strings.TrimSpace(ch.SectionPath)
			if sec != "" && sec != "Body" {
				if _, dup := seenHeadings[sec]; !dup {
					seenHeadings[sec] = struct{}{}
					parts = append(parts, sec)
				}
			}
			if isSynth && strings.TrimSpace(ch.Text) != "" {
				parts = append(parts, strings.TrimSpace(ch.Text))
			}
		}
		if isSynth {
			for _, u := range userChunks(p) {
				parts = append(parts, u.Text)
			}
		}
		paperEmbedInputs[i] = strings.Join(parts, "\n")
	}
	stats.ChunkCount = totalBlocks

	var paperVecs [][]float32
	if len(paperEmbedInputs) > 0 {
		embStart := time.Now()
		if !hasPrivate {
			embCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
				Kind:    privacy.KindEmbed,
				Private: false,
				Source:  "searcheval",
			})
			paperVecs, err = emb.EmbedDocuments(embCtx, paperEmbedInputs)
			if err != nil {
				return nil, nil, stats, fmt.Errorf("embed external dataset papers: %w", err)
			}
			if len(paperVecs) != len(paperEmbedInputs) {
				return nil, nil, stats, fmt.Errorf("embed external dataset: got %d vectors for %d papers", len(paperVecs), len(paperEmbedInputs))
			}
		} else {
			paperVecs = make([][]float32, len(ds.Papers))
			for i, p := range ds.Papers {
				pCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
					Kind:    privacy.KindEmbed,
					PaperID: p.ID,
					Private: p.Private,
					Source:  "searcheval",
				})
				vecs, embErr := emb.EmbedDocuments(pCtx, []string{paperEmbedInputs[i]})
				if embErr != nil {
					return nil, nil, stats, fmt.Errorf("embed paper %s (private=%t): %w", p.ID, p.Private, embErr)
				}
				if len(vecs) != 1 {
					return nil, nil, stats, fmt.Errorf("embed paper %s: got %d vectors for 1 paper", p.ID, len(vecs))
				}
				paperVecs[i] = vecs[0]
			}
		}
		stats.EmbedMS = float64(time.Since(embStart).Microseconds()) / 1000.0
	} else if vr, ok := emb.(interface {
		ResolveVersion(context.Context) (embed.ModelSpec, error)
	}); ok {
		if _, err := vr.ResolveVersion(ctx); err != nil {
			return nil, nil, stats, fmt.Errorf("resolve embedder model version: %w", err)
		}
	}

	dbStart := time.Now()
	db, err := openEvalDB(dbPath)
	if err != nil {
		return nil, nil, stats, err
	}
	defer db.Close()

	if err := applyEvalMigrations(ctx, db); err != nil {
		return nil, nil, stats, err
	}

	modelSpec, hasSpec := embedModelSpec(emb)
	supportsTrunc := 0
	if modelSpec.SupportsTruncation {
		supportsTrunc = 1
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		modelSpec.ID, modelSpec.Provider, modelSpec.Name, modelSpec.NativeDim, modelSpec.Dim,
		supportsTrunc, modelSpec.Quantization, modelSpec.QueryInstruction,
	); err != nil {
		return nil, nil, stats, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, stats, err
	}
	defer func() { _ = tx.Rollback() }()

	baseTime := time.Now().UnixMilli()
	for i, p := range ds.Papers {
		seq := int64(i + 1)
		privInt := 0
		if p.Private {
			privInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, year, venue, arxiv_id, private, added_at, updated_at)
			VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, seq, p.Title, p.Abstract, p.Year, p.Venue, p.ArXivID, privInt, baseTime+seq, baseTime+seq,
		); err != nil {
			return nil, nil, stats, err
		}

		// Fold notes and annotations into paper_fts.notes and persist them in notes/annotations tables.
		var noteParts []string
		for ni, n := range p.Notes {
			if t := strings.TrimSpace(n); t != "" {
				noteParts = append(noteParts, t)
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO notes (id, paper_id, body_md, created_at, updated_at)
					VALUES (?, ?, ?, ?, ?)`,
					fmt.Sprintf("note-%s-%d", p.ID, ni), p.ID, t, baseTime+seq, baseTime+seq,
				); err != nil {
					return nil, nil, stats, err
				}
			}
		}

		attID := fmt.Sprintf("att-ext-%s", p.ID)
		sha := fmt.Sprintf("%064x", i+1)
		needAtt := len(paperChunks[i]) > 0 || len(p.Annotations) > 0
		if needAtt {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, 1024, ?, 1, 'ok', ?)`,
				attID, p.ID, fmt.Sprintf("%s/main.pdf", p.ID), sha, baseTime+seq, baseTime+seq,
			); err != nil {
				return nil, nil, stats, err
			}
		}
		for ai, a := range p.Annotations {
			t, c := strings.TrimSpace(a.Text), strings.TrimSpace(a.Comment)
			if t != "" {
				noteParts = append(noteParts, t)
			}
			if c != "" {
				noteParts = append(noteParts, c)
			}
			if t != "" || c != "" {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO annotations (id, attachment_id, type, color, text, comment, page_index, sort_index, rects, created_at, updated_at)
					VALUES (?, ?, 'highlight', 'yellow', ?, ?, ?, ?, '[]', ?, ?)`,
					fmt.Sprintf("ann-%s-%d", p.ID, ai), attID, t, c, a.Page, fmt.Sprintf("%05d", ai), baseTime+seq, baseTime+seq,
				); err != nil {
					return nil, nil, stats, err
				}
			}
		}

		if err := ftsindex.InsertPaper(ctx, tx, seq, ftsindex.PaperDoc{
			Title:    p.Title,
			Creators: strings.Join(p.Authors, " "),
			Abstract: p.Abstract,
			Venue:    p.Venue,
			Tags:     strings.Join(p.Tags, " "),
			Notes:    strings.Join(noteParts, "\n"),
		}); err != nil {
			return nil, nil, stats, err
		}

		if len(paperChunks[i]) > 0 {
			blocks := make([]docjson.Block, 0, len(paperChunks[i])*2)
			maxPage := 0
			lastSec := ""
			for ord, ch := range paperChunks[i] {
				if ch.PageEnd > maxPage {
					maxPage = ch.PageEnd
				}
				if ch.PageStart > maxPage {
					maxPage = ch.PageStart
				}
				sec := strings.TrimSpace(ch.SectionPath)
				if sec == "" {
					sec = "Body"
				}
				if sec != lastSec && sec != "Body" {
					blocks = append(blocks, docjson.Block{
						ID:          fmt.Sprintf("h-%d-%d", i, ord),
						Type:        docjson.BlockHeading,
						Level:       1,
						SectionPath: []string{sec},
						Text:        sec,
						Spans:       []docjson.Span{docjson.PageSpan(ch.PageStart)},
					})
					lastSec = sec
				}
				blocks = append(blocks, docjson.Block{
					ID:          fmt.Sprintf("b-%d-%d", i, ord),
					Type:        docjson.BlockParagraph,
					SectionPath: []string{sec},
					Text:        ch.Text,
					Spans:       []docjson.Span{docjson.PageSpan(ch.PageStart)},
				})
			}
			pages := make([]docjson.Page, maxPage+1)
			for pi := range pages {
				pages[pi] = docjson.Page{Index: pi, Width: 612, Height: 792, Label: fmt.Sprintf("%d", pi+1)}
			}
			doc := &docjson.Document{
				Parser:           "builtin",
				ParserVersion:    "2.0.0",
				ConfigHash:       "eval-ext",
				AttachmentSHA256: sha,
				Pages:            pages,
				Blocks:           blocks,
			}
			prep, err := paperdoc.PrepareFromDoc(p.ID, attID, sha, doc, baseTime+seq)
			if err != nil {
				return nil, nil, stats, err
			}
			if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
				return nil, nil, stats, err
			}
		}

		if i < len(paperVecs) && len(paperVecs[i]) > 0 {
			inputHash := "ext"
			if hasSpec {
				inputHash = modelSpec.DocumentInputHash(paperEmbedInputs[i])
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO paper_embeddings (paper_id, model_id, input_hash, vec, updated_at) VALUES (?, ?, ?, ?, ?)`,
				p.ID, modelSpec.ID, inputHash, vindex.EncodeInt8(embed.QuantizeInt8(paperVecs[i])), baseTime+seq,
			); err != nil {
				return nil, nil, stats, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, stats, err
	}
	stats.DBWriteMS = float64(time.Since(dbStart).Microseconds()) / 1000.0
	stats.TotalMS = float64(time.Since(totalStart).Microseconds()) / 1000.0
	if fi, err := os.Stat(dbPath); err == nil {
		stats.DBBytes = fi.Size()
	}
	return ds.Queries, emb, stats, nil
}

func applyEvalMigrations(ctx context.Context, db *sql.DB) error {
	for _, name := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		ddl, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if _, err := db.ExecContext(ctx, string(ddl)); err != nil {
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
	}
	return nil
}

// userChunks expands a paper's notes and annotations into chunks, mirroring the
// text the product stores for them.
func userChunks(p ExternalPaper) []ExternalChunk {
	var out []ExternalChunk
	for _, n := range p.Notes {
		if t := strings.TrimSpace(n); t != "" {
			out = append(out, ExternalChunk{SectionPath: "Note", Text: t, Kind: "note"})
		}
	}
	for _, a := range p.Annotations {
		t, c := strings.TrimSpace(a.Text), strings.TrimSpace(a.Comment)
		body := t
		switch {
		case t != "" && c != "":
			body = t + "\n" + c
		case t == "":
			body = c
		}
		if body != "" {
			out = append(out, ExternalChunk{PageStart: a.Page, PageEnd: a.Page, Text: body, Kind: "annotation"})
		}
	}
	return out
}

func embedModelSpec(emb embed.Embedder) (embed.ModelSpec, bool) {
	if sp, ok := emb.(interface{ Spec() embed.ModelSpec }); ok {
		return sp.Spec(), true
	}
	provider := "eval"
	name := emb.ModelID()
	if _, isSynth := emb.(*SynthEmbedder); isSynth {
		provider = "synth"
		name = "topic-256"
	}
	return embed.ModelSpec{
		ID:                 emb.ModelID(),
		Provider:           provider,
		Name:               name,
		NativeDim:          emb.Dim(),
		Dim:                emb.Dim(),
		SupportsTruncation: true,
		Quantization:       "int8",
	}, false
}
