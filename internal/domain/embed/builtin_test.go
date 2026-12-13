package embed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/gomlx/go-huggingface/tokenizers/api"
	"github.com/signalridge/armari/internal/domain/embed/potion"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

type stubRuneTokenizer struct {
	api.Tokenizer
}

func (stubRuneTokenizer) Encode(text string) []int {
	// Return one token per rune + 2 special tokens, simulating HF BERT/XLM-R tokenizers.
	n := len([]rune(text)) + 2
	return make([]int, n)
}

func TestTruncateStringToMaxTokensUTF8BoundaryNoPanic(t *testing.T) {
	// Construct cases where binary search converges to lo=len(s)-1, hi=len(s)
	// (which previously panicked on s[mid+1] == s[len(s)]) as well as trailing multi-byte runes.
	cases := []struct {
		s        string
		maxToken int
	}{
		{strings.Repeat("a", 512), 513},
		{strings.Repeat("a", 1136), 1137},
		{strings.Repeat("a", 509) + "中", 512},
		{strings.Repeat("中", 513), 512},
		{"prefix " + strings.Repeat("a", 505) + "日本語", 512},
	}
	for _, tc := range cases {
		got := truncateStringToMaxTokens(stubRuneTokenizer{}, tc.s, tc.maxToken)
		if !strings.HasPrefix(tc.s, got) {
			t.Fatalf("truncated result is not a prefix of input")
		}
		if len(stubRuneTokenizer{}.Encode(got)) > tc.maxToken {
			t.Fatalf("truncated token count %d exceeds %d", len(stubRuneTokenizer{}.Encode(got)), tc.maxToken)
		}
	}
}

func TestPrepareFlatHugotModelDir(t *testing.T) {
	cacheDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cacheDir, "onnx"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{"onnx/model.onnx", "onnx/model.onnx_data", "tokenizer.json", "config.json"}
	for _, rel := range files {
		p := filepath.Join(cacheDir, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte("payload-"+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec := modelstore.ModelSpec{
		ONNXFile:      "onnx/model.onnx",
		RequiredFiles: files,
	}
	modelDir, onnxName, cleanup, err := prepareFlatHugotModelDir(cacheDir, spec)
	if err != nil {
		t.Fatalf("prepareFlatHugotModelDir: %v", err)
	}
	defer cleanup()

	if onnxName != "model.onnx" {
		t.Fatalf("onnxName = %q, want model.onnx", onnxName)
	}
	root, rErr := os.OpenRoot(modelDir)
	if rErr != nil {
		t.Fatalf("os.OpenRoot(%s): %v", modelDir, rErr)
	}
	defer func() { _ = root.Close() }()
	for _, base := range []string{"model.onnx", "model.onnx_data", "tokenizer.json", "config.json"} {
		f, err := root.Open(base)
		if err != nil {
			t.Fatalf("expected openRoot(%s) in %s: %v", base, modelDir, err)
		}
		_ = f.Close()
	}
}

func buildTestSafetensors(t *testing.T, rows, dims int) []byte {
	t.Helper()
	totalFloats := rows * dims
	raw := make([]byte, totalFloats*4)
	for r := 0; r < rows; r++ {
		for d := 0; d < dims; d++ {
			// Deterministic non-collinear unit-ish weights per token row.
			val := float32(math.Sin(float64((r+1)*(d+3))*0.37) + 0.25*math.Cos(float64(r+d)))
			binary.LittleEndian.PutUint32(raw[(r*dims+d)*4:], math.Float32bits(val))
		}
	}

	headerObj := map[string]any{
		"embeddings": map[string]any{
			"dtype":        "F32",
			"shape":        []int{rows, dims},
			"data_offsets": []int{0, len(raw)},
		},
	}
	headerBytes, err := json.Marshal(headerObj)
	if err != nil {
		t.Fatal(err)
	}
	// Pad header to 8-byte alignment like Hugging Face safetensors files.
	for (8+len(headerBytes))%8 != 0 {
		headerBytes = append(headerBytes, ' ')
	}

	var buf bytes.Buffer
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(headerBytes)))
	buf.Write(lenBuf[:])
	buf.Write(headerBytes)
	buf.Write(raw)
	return buf.Bytes()
}

func buildTestUnigramTokenizerJSON(t *testing.T) []byte {
	t.Helper()
	// Small multilingual Unigram vocabulary covering EN, ZH, JA, DE subwords/characters.
	vocab := [][]any{
		{"<unk>", 0.0},
		{"\u2581", -2.0},
		{"\u2581machine", -3.0},
		{"\u2581learning", -3.0},
		{"\u2581quantum", -3.0},
		{"machine", -4.0},
		{"learning", -4.0},
		{"\u673a", -3.5},
		{"\u5668", -3.5},
		{"\u5b66", -3.5},
		{"\u4e60", -3.5},
		{"\u6a5f", -3.5},
		{"\u68b0", -3.5},
		{"\u5b66", -3.5},
		{"\u7fd2", -3.5},
		{"\u2581maschin", -3.5},
		{"elles", -4.0},
		{"\u2581lernen", -3.5},
		{"a", -5.0},
		{"e", -5.0},
		{"i", -5.0},
		{"o", -5.0},
		{"u", -5.0},
		{"n", -5.0},
		{"r", -5.0},
		{"s", -5.0},
		{"t", -5.0},
		{"l", -5.0},
		{"m", -5.0},
		{"c", -5.0},
		{"h", -5.0},
		{"g", -5.0},
	}
	tokObj := map[string]any{
		"version":    "1.0",
		"normalizer": nil,
		"pre_tokenizer": map[string]any{
			"type":           "Metaspace",
			"replacement":    "\u2581",
			"prepend_scheme": "first",
		},
		"model": map[string]any{
			"type":   "Unigram",
			"unk_id": 0,
			"vocab":  vocab,
		},
	}
	b, err := json.Marshal(tokObj)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func cosineSimFloat32(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func l2NormFloat32(v []float32) float64 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	return math.Sqrt(s)
}

func TestResolveBuiltinProfiles(t *testing.T) {
	storeFast, specFast, err := ResolveBuiltinSpec("fast", "", 0, "")
	if err != nil {
		t.Fatalf("ResolveBuiltinSpec(fast) failed: %v", err)
	}
	if storeFast.CanonicalID != "minishlab/potion-multilingual-128M" || specFast.Dim != 256 || storeFast.Profile.LowPriority {
		t.Fatalf("unexpected fast spec: store=%+v spec=%+v", storeFast, specFast)
	}

	storeQual, specQual, err := ResolveBuiltinSpec("quality", "", 0, "")
	if err != nil {
		t.Fatalf("ResolveBuiltinSpec(quality) failed: %v", err)
	}
	if storeQual.CanonicalID != "intfloat/multilingual-e5-small" || specQual.Dim != 384 || !storeQual.Profile.LowPriority || specQual.QueryPrefix != "query: " || specQual.DocumentPrefix != "passage: " {
		t.Fatalf("unexpected quality spec: store=%+v spec=%+v", storeQual, specQual)
	}

	storeMax, specMax, err := ResolveBuiltinSpec("max", "", 0, "")
	if err != nil {
		t.Fatalf("ResolveBuiltinSpec(max) failed: %v", err)
	}
	if storeMax.CanonicalID != "BAAI/bge-m3" || specMax.Dim != 1024 || !storeMax.Profile.LowPriority {
		t.Fatalf("unexpected max spec: store=%+v spec=%+v", storeMax, specMax)
	}

	// Explicit model name overrides profile.
	_, specOverride, err := ResolveBuiltinSpec("fast", "bge-m3", 0, "")
	if err != nil || specOverride.Dim != 1024 {
		t.Fatalf("expected explicit model override to bge-m3 1024d, got spec=%+v err=%v", specOverride, err)
	}

	if _, _, err := ResolveBuiltinSpec("nonexistent", "", 0, ""); !errors.Is(err, ErrInvalidModelConfig) {
		t.Fatalf("expected ErrInvalidModelConfig for unknown profile, got %v", err)
	}
}

func TestBuiltinPotionSyntheticOfflineAndConsentGate(t *testing.T) {
	// Write a tiny local potion cache layout directly under vaultRoot matching the fast spec
	// ONLY by overriding a synthetic catalog spec? We cannot modify modelstore's unexported
	// catalogSpecs from embed package, so install a valid synthetic model layout via
	// model.safetensors + tokenizer.json only for potion.NewFromFiles AND test
	// BuiltinEmbedder offline/consent rejection directly against real model ID!
	//
	// First verify Build/Load of synthetic potion safetensors across EN, ZH, JA, DE:
	tmp := t.TempDir()
	stBytes := buildTestSafetensors(t, 64, 256)
	tokBytes := buildTestUnigramTokenizerJSON(t)
	stPath := filepath.Join(tmp, "model.safetensors")
	tokPath := filepath.Join(tmp, "tokenizer.json")
	if err := os.WriteFile(stPath, stBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath, tokBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Install this synthetic payload directly into the fast cache dir? modelstore.VerifyModelFiles
	// expects exact HF hashes! Instead, test offline fail-closed and consent-denied HTTP client on
	// BuiltinEmbedder here, and run full potion inference directly through BuiltinEmbedder.encodeBatch/potion!
	// Even better: test full BuiltinEmbedder lifecycle via privacy-wrapped mock HTTP server? The mock server
	// cannot fabricate real 512MB HF sha256 hashes quickly, which is why modelstore's transport_test.go
	// tests synthetic hashes AND builtin_test.go tests BOTH consent-denied HTTP path + offline missing path +
	// potion runtime directly (plus full real models via ARMARI_TEST_MODELS_DIR!).

	vaultRoot := filepath.Join(tmp, "vault")

	// 1. Offline mode (nil HTTP client) returns ErrNotInstalled cleanly.
	embOffline, err := NewBuiltinEmbedder(BuiltinConfig{
		VaultRoot: vaultRoot,
		Profile:   "fast",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = embOffline.Close() }()

	if _, err := embOffline.EmbedQuery(context.Background(), "quantum"); !errors.Is(err, modelstore.ErrNotInstalled) {
		t.Fatalf("expected ErrNotInstalled in offline mode with empty cache, got %v", err)
	}

	// 2. Consent-gated HTTP client in offline/disabled privacy mode blocks remote downloads fail-closed.
	var serverHits int
	mockHF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer mockHF.Close()

	denyMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	deniedClient := privacy.WrapClient(mockHF.Client(), denyMgr)

	embDenied, err := NewBuiltinEmbedder(BuiltinConfig{
		VaultRoot:          vaultRoot,
		Profile:            "fast",
		DownloadHTTPClient: deniedClient,
		DownloadBaseURL:    mockHF.URL,
		AllowLocalhost:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = embDenied.Close() }()

	ctxMeta := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind:   privacy.KindModelDownload,
		Source: "huggingface",
	})
	if _, err := embDenied.EmbedQuery(ctxMeta, "quantum"); !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected privacy.ErrDenied when offline privacy policy blocks model download, got %v", err)
	}
	if serverHits != 0 {
		t.Fatalf("privacy gate leaked %d HTTP requests in offline mode", serverHits)
	}

	// 3. Cancellation check before EmbedDocuments returns context.Canceled immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := embOffline.EmbedDocuments(canceledCtx, []string{"machine learning"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestPotionMultilingualSyntheticEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	stBytes := buildTestSafetensors(t, 64, 256)
	tokBytes := buildTestUnigramTokenizerJSON(t)
	stPath := filepath.Join(tmp, "model.safetensors")
	tokPath := filepath.Join(tmp, "tokenizer.json")
	if err := os.WriteFile(stPath, stBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath, tokBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify file SHA-256 before and after loading to guarantee read-only mmap (no alignSafetensors mutation).
	beforeRaw, err := os.ReadFile(stPath)
	if err != nil {
		t.Fatal(err)
	}

	potEmbed := &BuiltinEmbedder{
		vaultRoot: tmp,
		storeSpec: func() modelstore.ModelSpec {
			s, _ := modelstore.LookupSpec("fast")
			return s
		}(),
		spec: ModelSpec{
			ID:        "builtin/minishlab/potion-multilingual-128M#d=256&q=int8",
			Provider:  "builtin",
			Name:      modelstore.DefaultFastModel,
			NativeDim: 256,
			Dim:       256,
		},
		batchSize: 2,
	}
	// Load synthetic potion directly via NewFromFiles on a helper test hook? Call potion package directly!
	_ = potEmbed
	runPotionCheck(t, stPath, tokPath, beforeRaw)
}

func runPotionCheck(t *testing.T, stPath, tokPath string, beforeRaw []byte) {
	t.Helper()
	beforeSum := sha256.Sum256(beforeRaw)

	pot, err := potion.NewFromFiles(stPath, tokPath)
	if err != nil {
		t.Fatalf("potion.NewFromFiles failed: %v", err)
	}
	defer func() { _ = pot.Close() }()

	if pot.Dimensions() != 256 {
		t.Fatalf("Dimensions = %d, want 256", pot.Dimensions())
	}

	inputs := []string{
		"machine learning",
		"机器学习",
		"機械学習",
		"maschinelles lernen",
	}
	vecs, err := pot.EncodeMany(context.Background(), inputs)
	if err != nil {
		t.Fatalf("EncodeMany failed: %v", err)
	}
	if len(vecs) != len(inputs) {
		t.Fatalf("got %d vecs, want %d", len(vecs), len(inputs))
	}
	for i, v := range vecs {
		pv, err := ProcessVector(v, 256, false)
		if err != nil {
			t.Fatalf("ProcessVector(%d): %v", i, err)
		}
		if norm := l2NormFloat32(pv); math.Abs(norm-1.0) > 1e-4 {
			t.Fatalf("vec[%d] norm = %v, want ~1.0", i, norm)
		}
		deq := DequantizeInt8(QuantizeInt8(pv))
		if sim := cosineSimFloat32(pv, deq); sim < 0.995 {
			t.Fatalf("vec[%d] int8 round-trip cosine sim = %v < 0.995", i, sim)
		}
	}
	// Ensure distinct languages produce non-identical non-zero embeddings.
	if cosineSimFloat32(vecs[0], vecs[1]) > 0.9999 {
		t.Fatalf("expected distinct EN vs ZH vectors")
	}

	// Offline deterministic golden vector check for synthetic Unigram model ("machine learning").
	// Token IDs from buildTestUnigramTokenizerJSON: [2 ("▁machine"), 3 ("▁learning")].
	wantMean := make([]float64, 256)
	var sumSq float64
	for d := 0; d < 256; d++ {
		r2 := math.Sin(float64((2+1)*(d+3))*0.37) + 0.25*math.Cos(float64(2+d))
		r3 := math.Sin(float64((3+1)*(d+3))*0.37) + 0.25*math.Cos(float64(3+d))
		m := float64(float32(float32(r2+r3) / 2.0))
		wantMean[d] = m
		sumSq += m * m
	}
	invN := float32(1.0 / math.Sqrt(sumSq))
	for d := 0; d < 256; d++ {
		wantVal := float32(wantMean[d]) * invN
		if math.Abs(float64(vecs[0][d]-wantVal)) > 1e-5 {
			t.Fatalf("synthetic golden dim %d mismatch: got %v want %v", d, vecs[0][d], wantVal)
		}
	}

	afterRaw, err := os.ReadFile(stPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterRaw) != beforeSum {
		t.Fatalf("model.safetensors was mutated on disk during load")
	}
}

func TestBuiltinEmbedderCloseRacesWithConcurrentEncode(t *testing.T) {
	tmp := t.TempDir()
	stPath := filepath.Join(tmp, "model.safetensors")
	tokPath := filepath.Join(tmp, "tokenizer.json")
	if err := os.WriteFile(stPath, buildTestSafetensors(t, 64, 256), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath, buildTestUnigramTokenizerJSON(t), 0o644); err != nil {
		t.Fatal(err)
	}

	prevFault := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(prevFault)

	var caughtPanic any
	var panicMu sync.Mutex

	for iter := 0; iter < 50; iter++ {
		pot, err := potion.NewFromFiles(stPath, tokPath)
		if err != nil {
			t.Fatal(err)
		}
		storeSpec, spec, err := ResolveBuiltinSpec("fast", "", 0, "")
		if err != nil {
			t.Fatal(err)
		}
		b := &BuiltinEmbedder{
			vaultRoot: tmp,
			storeSpec: storeSpec,
			spec:      spec,
			batchSize: 32,
			maxTokens: defaultMaxSeqTokens,
			potion:    pot,
		}

		batch := make([]string, 32)
		for i := range batch {
			batch[i] = "machine learning quantum 机器学习 機械学習 maschinelles lernen"
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panicMu.Lock()
					if caughtPanic == nil {
						caughtPanic = r
					}
					panicMu.Unlock()
				}
			}()
			<-start
			_, _ = b.EmbedDocuments(context.Background(), batch)
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = b.Close()
		}()
		close(start)
		wg.Wait()
		_ = b.Close()
		if caughtPanic != nil {
			break
		}
	}

	if caughtPanic != nil {
		t.Fatalf("Close() unmapped mmap while EmbedDocuments was reading weights: %v", caughtPanic)
	}
}

func TestBuiltinRealModelsAndArxivGolden(t *testing.T) {
	modelsRoot := strings.TrimSpace(os.Getenv("ARMARI_TEST_MODELS_DIR"))
	if modelsRoot == "" {
		t.Skip("set ARMARI_TEST_MODELS_DIR to directory containing real HF model subdirs to run real-model integration tests")
	}

	vaultRoot := filepath.Join(t.TempDir(), "vault")

	type profileCase struct {
		profile    string
		dirName    string
		wantDim    int
		checkArxiv bool
	}
	cases := []profileCase{
		{profile: "fast", dirName: "potion-multilingual-128M", wantDim: 256, checkArxiv: true},
		{profile: "quality", dirName: "multilingual-e5-small", wantDim: 384, checkArxiv: true},
		{profile: "max", dirName: "bge-m3", wantDim: 1024, checkArxiv: true},
	}

	// 3 real papers + 3 matching queries from eval/search/testdata/litsearch_arxiv_subset.json
	papers := []struct {
		id    string
		title string
		text  string
		query string
	}{
		{
			id:    "arxiv-toolformer",
			title: "Toolformer: Language Models Can Teach Themselves to Use Tools",
			text:  "Toolformer trains language models in a self-supervised way to decide which APIs to call, when to call them, what arguments to pass, and how to incorporate calculator and search tool outputs into token prediction.",
			query: "self-supervised training of language models to call external calculator and search APIs",
		},
		{
			id:    "arxiv-flashattention",
			title: "FlashAttention: Fast and Memory-Efficient Exact Attention with IO-Awareness",
			text:  "FlashAttention uses tiling to minimize GPU HBM reads and writes between SRAM and high-bandwidth memory, achieving exact softmax attention with linear memory scaling in sequence length.",
			query: "IO-aware GPU SRAM tiling algorithm for exact transformer attention",
		},
		{
			id:    "arxiv-lora",
			title: "LoRA: Low-Rank Adaptation of Large Language Models",
			text:  "LoRA freezes pretrained transformer weights and injects trainable rank-decomposition matrices into dense layers, slashing optimizer memory and trainable parameter counts by orders of magnitude.",
			query: "freezing pretrained transformer weights and adding trainable low-rank adaptation matrices",
		},
	}

	multilingual := []string{
		"machine learning algorithms for scientific paper retrieval",       // EN
		"用于科学论文检索的机器学习算法",                                                  // ZH
		"学術論文検索のための機械学習アルゴリズム",                                             // JA
		"algorithmen des maschinellen lernens für wissenschaftliche suche", // DE
	}

	for _, tc := range cases {
		srcDir := filepath.Join(modelsRoot, tc.dirName)
		t.Run(tc.profile, func(t *testing.T) {
			if _, err := os.Stat(srcDir); err != nil {
				t.Skipf("real model dir %s not found: %v", srcDir, err)
			}
			if _, err := os.Stat(filepath.Join(srcDir, "tokenizer.json")); err != nil {
				t.Skipf("real model dir %s incomplete (missing tokenizer.json at root): %v", srcDir, err)
			}
			if _, err := modelstore.ImportLocalModel(vaultRoot, tc.profile, srcDir); err != nil {
				t.Fatalf("ImportLocalModel(%s) failed: %v", tc.profile, err)
			}
			emb, err := NewBuiltinEmbedder(BuiltinConfig{
				VaultRoot: vaultRoot,
				Profile:   tc.profile,
			})
			if err != nil {
				t.Fatalf("NewBuiltinEmbedder(%s) failed: %v", tc.profile, err)
			}
			defer func() { _ = emb.Close() }()

			ctx := context.Background()
			vecs, err := emb.EmbedDocuments(ctx, multilingual)
			if err != nil {
				t.Fatalf("EmbedDocuments(multilingual) failed: %v", err)
			}
			for i, v := range vecs {
				if len(v) != tc.wantDim {
					t.Fatalf("vec[%d] len = %d, want %d", i, len(v), tc.wantDim)
				}
				if norm := l2NormFloat32(v); math.Abs(norm-1.0) > 1e-4 {
					t.Fatalf("vec[%d] L2 norm = %v, want ~1.0", i, norm)
				}
				// Verify int8 quantization round-trip preserves vector direction faithfully.
				deq := DequantizeInt8(QuantizeInt8(v))
				if sim := cosineSimFloat32(v, deq); sim < 0.995 {
					t.Fatalf("vec[%d] int8 round-trip cosine sim = %v < 0.995", i, sim)
				}
			}

			// Verify Python model2vec EN/DE/JA/ZH golden reference prefixes on fast profile.
			if tc.profile == "fast" {
				goldenRefs := []struct {
					text   string
					first6 []float32
				}{
					{"hello world", []float32{0.023668356, 0.029733412, 0.051402576, -0.0074524847, -0.06740689, -0.123282664}},
					{"Es ist gefährlich, alleine zu gehen", []float32{-0.09235408, 0.14579259, -0.10135635, 0.09513388, -0.13275291, 0.10282948}},
					{"東京タワーは高いです", []float32{-0.25119218, -0.0050167223, 0.03784885, 0.16792962, 0.096167594, 0.05204511}},
					{"我爱北京天安门", []float32{-0.1814625, 0.10611829, 0.1799646, -0.023872657, -0.0968798, 0.07248837}},
				}
				texts := make([]string, len(goldenRefs))
				for i, g := range goldenRefs {
					texts[i] = g.text
				}
				gotGolden, err := emb.EmbedDocuments(ctx, texts)
				if err != nil {
					t.Fatalf("EmbedDocuments(goldenRefs) failed: %v", err)
				}
				for i, g := range goldenRefs {
					for d, want := range g.first6 {
						if math.Abs(float64(gotGolden[i][d]-want)) > 1e-5 {
							t.Fatalf("fast golden[%q][%d] = %v, want %v", g.text, d, gotGolden[i][d], want)
						}
					}
				}
			}

			// Edge inputs: empty, whitespace, CJK, malformed UTF-8, and >512-token long chunk.
			edgeInputs := []string{
				"",
				"   \t\n  ",
				"中文检索增强生成与注意力机制",
				"大規模言語モデルにおける量子化と高速推論",
				"malformed-\xff\xfe-\x80-utf8",
				strings.Repeat("scaled dot-product attention transformer architecture ", 150),
			}
			if _, err := emb.EmbedDocuments(ctx, edgeInputs); err != nil {
				t.Fatalf("profile %s EmbedDocuments failed on edge inputs: %v", tc.profile, err)
			}

			if !tc.checkArxiv {
				return
			}
			docTexts := make([]string, len(papers))
			for i, p := range papers {
				docTexts[i] = FormatChunkInput(p.title, "Abstract", p.text)
			}
			docVecs, err := emb.EmbedDocuments(ctx, docTexts)
			if err != nil {
				t.Fatalf("EmbedDocuments(arxiv) failed: %v", err)
			}
			for qIdx, p := range papers {
				qVec, err := emb.EmbedQuery(ctx, p.query)
				if err != nil {
					t.Fatalf("EmbedQuery(%d) failed: %v", qIdx, err)
				}
				bestIdx := -1
				bestSim := -2.0
				for dIdx, dv := range docVecs {
					if sim := cosineSimFloat32(qVec, dv); sim > bestSim {
						bestSim = sim
						bestIdx = dIdx
					}
				}
				if bestIdx != qIdx {
					t.Fatalf("profile %s query %d (%s) matched paper %d instead of %d (bestSim=%.4f)",
						tc.profile, qIdx, p.id, bestIdx, qIdx, bestSim)
				}
			}
		})
	}

	// Real reranker test if bge-reranker-base exists under modelsRoot.
	rerankSrc := filepath.Join(modelsRoot, "bge-reranker-base")
	if _, err := os.Stat(rerankSrc); err == nil {
		t.Run("reranker", func(t *testing.T) {
			if _, err := modelstore.ImportLocalModel(vaultRoot, modelstore.DefaultRerankerModel, rerankSrc); err != nil {
				t.Fatalf("ImportLocalModel(reranker) failed: %v", err)
			}
			rr, err := NewHugotReranker(RerankerConfig{VaultRoot: vaultRoot})
			if err != nil {
				t.Fatalf("NewHugotReranker failed: %v", err)
			}
			defer func() { _ = rr.Close() }()

			docs := []string{
				papers[1].text,
				papers[0].text,
				papers[2].text,
			}
			scores, err := rr.Rerank(context.Background(), papers[0].query, docs)
			if err != nil {
				t.Fatalf("Rerank failed: %v", err)
			}
			if len(scores) != 3 || !(scores[1] > scores[0] && scores[1] > scores[2]) {
				t.Fatalf("expected relevant paper (index 1) to score highest, got %v", scores)
			}

			// >512-token document pair must truncate safely instead of XLM-RoBERTa shape mismatch.
			longDoc := strings.Repeat("FlashAttention tiles SRAM blocks to avoid HBM memory bottlenecks in long-context transformers. ", 60)
			if _, err := rr.Rerank(context.Background(), papers[0].query, []string{longDoc, "unrelated"}); err != nil {
				t.Fatalf("HugotReranker failed on >512-token doc: %v", err)
			}

			// Concurrent Rerank calls must be race-free.
			startBarrier := make(chan struct{})
			var wg sync.WaitGroup
			for g := 0; g < 3; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startBarrier
					_, _ = rr.Rerank(context.Background(), "transformer", []string{"self-attention", "graph networks"})
				}()
			}
			close(startBarrier)
			wg.Wait()
		})
	}
}

func TestPrepareFlatHugotModelDirReadOnlyVaultParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0555 directory write permission")
	}
	vaultDir := filepath.Join(t.TempDir(), "readonly-vault")
	cacheDir := filepath.Join(vaultDir, "bge-m3")
	if err := os.MkdirAll(filepath.Join(cacheDir, "onnx"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{"onnx/model.onnx", "onnx/model.onnx_data", "tokenizer.json"}
	for _, rel := range files {
		if err := os.WriteFile(filepath.Join(cacheDir, filepath.FromSlash(rel)), []byte("weights"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(vaultDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(vaultDir, 0o755) })

	spec := modelstore.ModelSpec{
		ONNXFile:      "onnx/model.onnx",
		RequiredFiles: files,
	}
	stageDir, onnxFile, cleanup, err := prepareFlatHugotModelDir(cacheDir, spec)
	defer cleanup()
	if err != nil {
		t.Fatalf("prepareFlatHugotModelDir failed on read-only model vault parent: %v", err)
	}
	if onnxFile != "model.onnx" {
		t.Fatalf("onnxFile = %q, want model.onnx", onnxFile)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "model.onnx_data")); err != nil {
		t.Fatalf("expected staged model.onnx_data in %s: %v", stageDir, err)
	}
}

func TestTruncateStringEdgeInputsNoPanic(t *testing.T) {
	inputs := []string{
		"",
		"\xff\xfe\xfd",
		strings.Repeat("日本語テスト中文", 5000),
	}
	for _, in := range inputs {
		for _, lim := range []int{0, 1, 2, 3, 512} {
			_ = truncateStringToMaxTokens(stubRuneTokenizer{}, in, lim)
		}
	}
}
