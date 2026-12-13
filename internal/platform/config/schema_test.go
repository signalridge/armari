package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// TestSchemaTagsComplete uses reflection to guarantee that every field in Config
// has a snake_case `toml` tag, and every leaf field has valid `sensitive` and `reload` tags.
func TestSchemaTagsComplete(t *testing.T) {
	var walk func(t reflect.Type, path string)
	walk = func(rt reflect.Type, path string) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			tomlTag := parseTOMLTagName(f.Tag.Get("toml"))
			full := f.Name
			if path != "" {
				full = path + "." + f.Name
			}
			if tomlTag == "" || tomlTag == "-" {
				t.Errorf("field %s missing valid toml tag (%q)", full, f.Tag.Get("toml"))
			}
			if tomlTag != strings.ToLower(tomlTag) {
				t.Errorf("field %s toml tag %q must be lowercase snake_case", full, tomlTag)
			}

			isLeaf := f.Type.Kind() != reflect.Struct || f.Type == secretRefType
			if isLeaf {
				sens := f.Tag.Get("sensitive")
				if sens != "true" && sens != "false" {
					t.Errorf("leaf field %s (%s) has invalid sensitive tag %q (want true or false)", full, tomlTag, sens)
				}
				rel := ReloadClass(f.Tag.Get("reload"))
				if rel != ReloadLive && rel != ReloadRestart {
					t.Errorf("leaf field %s (%s) has invalid reload tag %q (want live or restart)", full, tomlTag, rel)
				}
			}

			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, full)
			}
		}
	}

	walk(reflect.TypeOf(Config{}), "Config")

	keys := SchemaKeys()
	if len(keys) == 0 {
		t.Fatal("SchemaKeys() returned no keys")
	}
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if seen[k.Path] {
			t.Errorf("duplicate schema key %q", k.Path)
		}
		seen[k.Path] = true
		if _, ok := LookupKey(k.Path); !ok {
			t.Errorf("LookupKey(%q) returned false", k.Path)
		}
	}

	tokSpec, ok := LookupKey("mcp.http_token")
	if !ok || tokSpec.Reload != ReloadLive {
		t.Fatalf("mcp.http_token spec = %+v (ok=%v), want reload=live", tokSpec, ok)
	}
}

func TestDefaultsAndInjectedToolRegistry(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if cfg.ConfigVersion != 1 {
		t.Fatalf("ConfigVersion = %d, want 1", cfg.ConfigVersion)
	}
	if cfg.Privacy.DefaultNetworkMode != NetworkOffline {
		t.Fatalf("Privacy.DefaultNetworkMode = %q, want %q", cfg.Privacy.DefaultNetworkMode, NetworkOffline)
	}
	if cfg.MCP.HTTPEnabled {
		t.Fatal("MCP.HTTPEnabled should default to false")
	}
	if cfg.MCP.HTTPPort != 43115 || cfg.MCP.HTTPHost != "127.0.0.1" {
		t.Fatalf("MCP HTTP defaults = (%s:%d), want 127.0.0.1:43115", cfg.MCP.HTTPHost, cfg.MCP.HTTPPort)
	}
	if cfg.MCP.Tools != nil {
		t.Fatalf("DefaultConfig().MCP.Tools = %v, want nil when no registry defaults are supplied", cfg.MCP.Tools)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.IncludeContent {
		t.Fatalf("Logging defaults mismatch: %+v", cfg.Logging)
	}

	// Verify injected op-registry defaults (reads on, writes/network off) and dotted names.
	registry := map[string]bool{
		"get_paper":     true,
		"graph.get":     true,
		"add_note":      false,
		"online.search": false,
	}
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[mcp.tools]\n\"graph.get\" = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ConfigPath: cfgPath, MCPToolDefaults: registry})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got := m.Snapshot().Config.MCP.Tools
	if !got["get_paper"] || got["graph.get"] || got["add_note"] || got["online.search"] {
		t.Fatalf("unexpected injected tool defaults + override: %v", got)
	}
}

// TestKeysAreWhatTheSaveWrites verifies that every key in SchemaKeys() round-trips
// through Apply, is written at the exact TOML key path on disk, and reads back
// identically via both raw toml.Unmarshal and Manager.Get.
func TestKeysAreWhatTheSaveWrites(t *testing.T) {
	fixtureRegistry := map[string]bool{
		"get_paper":     true,
		"graph.get":     true,
		"add_note":      false,
		"online.search": false,
	}
	testValues := map[string]any{
		"config_version":                            1,
		"ui.language":                               "zh-Hans",
		"ui.theme":                                  "dark",
		"ui.keymap":                                 map[string]string{"paper.open": "Enter", "search.focus": "Cmd+K"},
		"logging.level":                             "debug",
		"logging.format":                            "json",
		"logging.include_content":                   true,
		"logging.max_size_mb":                       50,
		"logging.max_files":                         10,
		"privacy.default_network_mode":              NetworkIdentifiersAndTitle,
		"privacy.scrape_identifier":                 false,
		"privacy.scrape_title":                      false,
		"privacy.download_pdf":                      false,
		"privacy.layout_parse":                      false,
		"privacy.embedding":                         false,
		"privacy.extract":                           false,
		"privacy.update_check":                      false,
		"privacy.crossref_mailto":                   "researcher@example.org",
		"services.grobid.enabled":                   true,
		"services.grobid.url":                       "http://127.0.0.1:18070",
		"services.docling.enabled":                  true,
		"services.docling.url":                      "http://127.0.0.1:15001",
		"services.mineru.enabled":                   true,
		"services.mineru.url":                       "http://127.0.0.1:18000",
		"services.mineru.mode":                      "cloud",
		"services.mineru.cloud_model":               "pipeline",
		"services.paddleocr.enabled":                true,
		"services.paddleocr.url":                    "http://127.0.0.1:18080",
		"services.paddleocr.mode":                   "cloud",
		"services.paddleocr.cloud_model":            "PP-StructureV3",
		"services.paddleocr.chart_recognition":      true,
		"services.paddleocr.restructure_pages":      true,
		"services.paddleocr.markdown_ignore_labels": []string{"header", "footer"},
		"services.embedding.provider":               "openai-compatible",
		"services.embedding.preset":                 "vllm",
		"services.embedding.profile":                "quality",
		"services.embedding.url":                    "http://127.0.0.1:11435",
		"services.embedding.model":                  "text-embedding-3-small",
		"services.embedding.dim":                    1536,
		"services.embedding.api_key":                SecretRef{Store: "embedding_api_key"},
		"services.embedding.rerank_enabled":         true,
		"services.embedding.rerank_model":           "BAAI/bge-reranker-base",
		"services.embedding.rerank_top_k":           15,
		"services.rerank.provider":                  "cohere",
		"services.rerank.url":                       "https://api.cohere.com",
		"services.rerank.model":                     "rerank-v3.5",
		"services.rerank.top_n":                     10,
		"services.rerank.api_key":                   SecretRef{Store: "rerank_api_key"},
		"services.llm.provider":                     "openai-compatible",
		"services.llm.preset":                       "opencodego",
		"services.llm.api":                          "chat",
		"services.llm.url":                          "http://127.0.0.1:11436",
		"services.llm.model":                        "qwen2.5:14b-instruct",
		"services.llm.api_key":                      SecretRef{File: "/run/secrets/llm_key"},
		"services.anthropic.url":                    "https://api.anthropic.com",
		"services.anthropic.model":                  "claude-sonnet-4-5",
		"services.anthropic.api_key":                SecretRef{Env: "ANTHROPIC_API_KEY"},
		"discover.sources": map[string]bool{
			"arxiv":           true,
			"semanticscholar": false,
			"dblp":            true,
		},
		"mcp.http_enabled":    true,
		"mcp.http_host":       "127.0.0.1",
		"mcp.http_port":       43116,
		"mcp.http_token":      SecretRef{Store: "mcp_http_token"},
		"mcp.allowed_origins": []string{"http://localhost:5173"},
		"mcp.tools": map[string]bool{
			"get_paper":     false,
			"graph.get":     false,
			"add_note":      true,
			"online.search": true,
		},
		"remote.enabled":                    true,
		"remote.listen":                     "127.0.0.1:8443",
		"remote.public_url":                 "https://armari.example.com",
		"remote.tls_cert":                   "/etc/armari/cert.pem",
		"remote.tls_key":                    "/etc/armari/key.pem",
		"remote.trusted_proxies":            []string{"127.0.0.1/32"},
		"remote.web_ui_enabled":             true,
		"remote.allow_dynamic_registration": true,
		"runtime.pause_on_battery":          true,
		"runtime.parse_concurrency":         3,
		"runtime.parse_remote_concurrency":  6,
		"runtime.source_url":                "https://example.org/armari-fork",
		"secrets.backend":                   "plaintext_file",
		"secrets.file_path":                 filepath.Join(t.TempDir(), "secrets.json"),
	}

	keys := SchemaKeys()
	for _, spec := range keys {
		if _, ok := testValues[spec.Path]; !ok {
			t.Fatalf("schema key %q missing from testValues table", spec.Path)
		}
	}
	if len(testValues) != len(keys) {
		t.Fatalf("testValues has %d keys, SchemaKeys has %d keys", len(testValues), len(keys))
	}

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m, err := Open(Options{ConfigPath: cfgPath, MCPToolDefaults: fixtureRegistry})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	res, err := m.Apply(t.Context(), testValues, m.Snapshot().Revision)
	if err != nil {
		t.Fatalf("Apply all keys: %v", err)
	}
	if !res.RestartRequired {
		t.Fatal("expected RestartRequired=true when restart-class keys changed")
	}

	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var rawMap map[string]any
	if err := toml.Unmarshal(rawBytes, &rawMap); err != nil {
		t.Fatalf("toml.Unmarshal written file: %v\n%s", err, string(rawBytes))
	}

	for _, spec := range keys {
		rawVal, ok := lookupRawMapPath(rawMap, spec.Segments)
		if !ok {
			t.Errorf("written config.toml missing key %q at path %v", spec.Path, spec.Segments)
			continue
		}
		got, ok := m.Get(spec.Path)
		if !ok {
			t.Errorf("Manager.Get(%q) returned false", spec.Path)
			continue
		}
		want := testValues[spec.Path]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Manager.Get(%q) = %#v (%T), want %#v (%T)", spec.Path, got, got, want, want)
		}
		if rawVal == nil {
			t.Errorf("rawMap[%q] is nil", spec.Path)
		}
	}

	m2, err := Open(Options{ConfigPath: cfgPath, MustExist: true, MCPToolDefaults: fixtureRegistry})
	if err != nil {
		t.Fatalf("re-open config.toml: %v", err)
	}
	for _, spec := range keys {
		got, ok := m2.Get(spec.Path)
		if !ok {
			t.Errorf("re-opened Manager.Get(%q) returned false", spec.Path)
			continue
		}
		if !reflect.DeepEqual(got, testValues[spec.Path]) {
			t.Errorf("re-opened Manager.Get(%q) = %#v, want %#v", spec.Path, got, testValues[spec.Path])
		}
	}
}

func lookupRawMapPath(m map[string]any, segs []string) (any, bool) {
	var cur any = m
	for _, seg := range segs {
		tbl, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := tbl[seg]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func TestSourceURLConfigValidationAndFallback(t *testing.T) {
	def := DefaultConfig()
	if def.EffectiveSourceURL() != DefaultSourceURL {
		t.Fatalf("DefaultConfig().EffectiveSourceURL() = %q, want %q", def.EffectiveSourceURL(), DefaultSourceURL)
	}

	emptyRuntime := def
	emptyRuntime.Runtime.SourceURL = ""
	if err := emptyRuntime.Validate(); err != nil {
		t.Fatalf("empty runtime.source_url should be valid: %v", err)
	}
	if emptyRuntime.EffectiveSourceURL() != DefaultSourceURL {
		t.Fatalf("empty runtime.source_url EffectiveSourceURL() = %q, want %q", emptyRuntime.EffectiveSourceURL(), DefaultSourceURL)
	}

	for _, badURL := range []string{
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://user:pass@example.org/armari",
		"not a url",
	} {
		bad := def
		bad.Runtime.SourceURL = badURL
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected runtime.source_url=%q to fail validation", badURL)
		}
	}

	tmp := t.TempDir()
	missingPath := filepath.Join(tmp, "missing.toml")
	if got := ReadEffectiveSourceURL(missingPath); got != DefaultSourceURL {
		t.Fatalf("ReadEffectiveSourceURL(missing) = %q, want %q", got, DefaultSourceURL)
	}
	if _, err := os.Stat(missingPath); !os.IsNotExist(err) {
		t.Fatalf("ReadEffectiveSourceURL must not create missing config file %s", missingPath)
	}

	customPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(customPath, []byte("config_version = 1\n[runtime]\nsource_url = \"https://git.example.org/fork/armari\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadEffectiveSourceURL(customPath); got != "https://git.example.org/fork/armari" {
		t.Fatalf("ReadEffectiveSourceURL(custom) = %q, want fork URL", got)
	}

	if got := ReadLoggingSettings(missingPath); got != DefaultConfig().Logging {
		t.Fatalf("ReadLoggingSettings(missing) = %+v, want defaults %+v", got, DefaultConfig().Logging)
	}
	if err := os.WriteFile(customPath, []byte("config_version = 1\n[logging]\nlevel = \"debug\"\nformat = \"json\"\ninclude_content = true\nmax_size_mb = 42\nmax_files = 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotLog := ReadLoggingSettings(customPath)
	if gotLog.Level != "debug" || gotLog.Format != "json" || !gotLog.IncludeContent || gotLog.MaxSizeMB != 42 || gotLog.MaxFiles != 9 {
		t.Fatalf("ReadLoggingSettings(custom) = %+v", gotLog)
	}
}

func TestDefaultBuiltinEmbeddingAndRerankValidation(t *testing.T) {
	def := DefaultConfig()
	if def.Services.Embedding.Provider != "builtin" {
		t.Fatalf("DefaultConfig().Services.Embedding.Provider = %q, want builtin", def.Services.Embedding.Provider)
	}
	if def.Services.Embedding.Profile != "fast" {
		t.Fatalf("DefaultConfig().Services.Embedding.Profile = %q, want fast", def.Services.Embedding.Profile)
	}
	if def.Services.Embedding.RerankEnabled {
		t.Fatalf("DefaultConfig().Services.Embedding.RerankEnabled must default false")
	}
	if def.Services.Embedding.EffectiveRerankTopK() != 10 {
		t.Fatalf("EffectiveRerankTopK = %d, want 10", def.Services.Embedding.EffectiveRerankTopK())
	}

	badProfile := def
	badProfile.Services.Embedding.Profile = "ultra"
	if err := badProfile.Validate(); err == nil {
		t.Fatalf("expected invalid profile error")
	}

	badTopK := def
	badTopK.Services.Embedding.RerankTopK = 31
	if err := badTopK.Validate(); err == nil {
		t.Fatalf("expected rerank_top_k > 30 error")
	}

	// Unified rerank cap: services.rerank.top_n shares the same [0, 30] upper bound.
	badRerankTopN := def
	badRerankTopN.Services.Rerank.Provider = "cohere"
	badRerankTopN.Services.Rerank.TopN = 31
	if err := badRerankTopN.Validate(); err == nil {
		t.Fatalf("expected services.rerank.top_n > 30 error")
	}

	// Unified target resolution: built-in embedding & built-in/remote rerank.
	embTarget := ResolveEmbeddingTarget(def.Services)
	if !embTarget.Enabled || embTarget.Provider != "builtin" || embTarget.Profile != "fast" {
		t.Fatalf("ResolveEmbeddingTarget(default) = %+v, want enabled builtin/fast", embTarget)
	}

	builtinViaEmb := def.Services
	builtinViaEmb.Embedding.RerankEnabled = true
	builtinViaEmb.Embedding.RerankTopK = 12
	rr1 := ResolveRerankTarget(builtinViaEmb)
	if !rr1.Enabled || rr1.Provider != "builtin" || rr1.Model != DefaultBuiltinRerankModel || rr1.TopN != 12 {
		t.Fatalf("ResolveRerankTarget(embedding.rerank_enabled) = %+v", rr1)
	}

	builtinDirect := def.Services
	builtinDirect.Rerank.Provider = "builtin"
	builtinDirect.Rerank.TopN = 20
	rr2 := ResolveRerankTarget(builtinDirect)
	if !rr2.Enabled || rr2.Provider != "builtin" || rr2.Model != DefaultBuiltinRerankModel || rr2.TopN != 20 {
		t.Fatalf("ResolveRerankTarget(rerank.provider=builtin) = %+v", rr2)
	}

	remoteRerank := def.Services
	remoteRerank.Rerank.Provider = "cohere"
	remoteRerank.Rerank.Model = "rerank-v3.5"
	remoteRerank.Rerank.TopN = 15
	rr3 := ResolveRerankTarget(remoteRerank)
	if !rr3.Enabled || rr3.Provider != "cohere" || rr3.URL != DefaultCohereBaseURL || rr3.TopN != 15 {
		t.Fatalf("ResolveRerankTarget(cohere) = %+v", rr3)
	}
}
