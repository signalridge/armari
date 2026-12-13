package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
)

func TestRotatingLoggerSizeCapMaxFilesAndSecretRedaction(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	logPath := filepath.Join(dir, "daemon.log")

	cfg := config.LoggingSettings{
		Level:          "info",
		Format:         "json",
		IncludeContent: false,
		MaxSizeMB:      1,
		MaxFiles:       3,
	}

	lg, err := New(Options{
		Path:         logPath,
		Settings:     cfg,
		MaxSizeBytes: 512,
	})
	if err != nil {
		t.Fatalf("New logger: %v", err)
	}
	defer func() { _ = lg.Close() }()

	// 1. Write enough structured entries to trigger multiple rotations, mixing
	// content attributes and secrets at info and debug levels.
	for i := 0; i < 25; i++ {
		lg.Slog().Info("search request",
			slog.Int("iter", i),
			Content("query", "secret research query about transformers"),
			slog.String("title", "Confidential Preprint Title"),
			slog.String("path", "/Users/alice/Documents/secret-paper.pdf"),
			slog.String("authorization", "Bearer topsecret-jwt-token-12345"),
			slog.String("pat", "armp_live_0123456789abcdef"),
			slog.String("api_key", "sk-ant-api03-verysecretvalue"),
			slog.Group("headers",
				slog.String("Cookie", "armari_session=abcdef123456"),
				slog.String("x_custom", "harmless"),
			),
			slog.String("upstream", "https://alice:hunter2@example.com/repo.git?token=tok_abc123"),
		)
	}
	lg.Slog().Info("inline secret armp_inline_999999 and Bearer my_bearer_tok and Cookie: sess=xyz")

	// Debug messages should be filtered while level=info.
	lg.Slog().Debug("hidden debug message")

	// Live-enable debug + include_content.
	if err := lg.ApplySettings(config.LoggingSettings{
		Level:          "debug",
		Format:         "json",
		IncludeContent: true,
		MaxSizeMB:      1,
		MaxFiles:       3,
	}); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	lg.Slog().Debug("visible debug after live reload",
		Content("query", "revealed-query-term"),
		slog.String("title", "Revealed Paper Title"),
		slog.String("token", "armp_must_still_redact_when_include_content_true"),
		slog.String("auth_header", "Bearer must_still_redact_bearer"),
	)

	// Also verify stdlib *log.Logger bridge redacts secrets in arbitrary text.
	stdLog := lg.StdLogger(slog.LevelWarn)
	stdLog.Printf("http error with Authorization: Bearer std_secret_987 and armp_std_12345")

	if err := lg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify file permissions on Unix.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat log dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("log dir perm = %04o, want 0700", dirInfo.Mode().Perm())
		}
	}

	// Verify rotated file count <= MaxFiles and no single rotated file blows past cap.
	matches, err := filepath.Glob(filepath.Join(dir, "daemon.log*"))
	if err != nil {
		t.Fatalf("glob logs: %v", err)
	}
	if len(matches) < 2 || len(matches) > 3 {
		t.Fatalf("rotated file count = %d (%v), want in [2, 3]", len(matches), matches)
	}

	var allBytes strings.Builder
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil {
			t.Fatalf("stat %s: %v", m, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("log file %s perm = %04o, want 0600", m, info.Mode().Perm())
		}
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatalf("read %s: %v", m, err)
		}
		allBytes.Write(b)
	}
	combined := allBytes.String()

	// Secrets must NEVER appear in any log file regardless of include_content or level.
	forbiddenSecrets := []string{
		"topsecret-jwt-token-12345",
		"armp_live_0123456789abcdef",
		"sk-ant-api03-verysecretvalue",
		"abcdef123456",
		"hunter2",
		"tok_abc123",
		"armp_inline_999999",
		"my_bearer_tok",
		"sess=xyz",
		"armp_must_still_redact_when_include_content_true",
		"must_still_redact_bearer",
		"std_secret_987",
		"armp_std_12345",
	}
	for _, s := range forbiddenSecrets {
		if strings.Contains(combined, s) {
			t.Fatalf("secret %q leaked into logs:\n%s", s, combined)
		}
	}

	// Debug message logged before live reload must not appear; debug after live reload must appear.
	if strings.Contains(combined, "hidden debug message") {
		t.Fatalf("debug message logged while level=info should be suppressed")
	}
	if !strings.Contains(combined, "visible debug after live reload") {
		t.Fatalf("expected debug message after live reload")
	}

	// Content before live reload was masked; content after live reload is visible.
	// Note: early rotated files may have been pruned, so also test include_content=false
	// directly in a dedicated non-rotating buffer below. Here verify revealed content exists.
	if !strings.Contains(combined, "revealed-query-term") || !strings.Contains(combined, "Revealed Paper Title") {
		t.Fatalf("expected revealed content after IncludeContent=true:\n%s", combined)
	}
}

func TestContentMaskingAndSecretRedactionInMemory(t *testing.T) {
	var buf bytes.Buffer
	lg, err := New(Options{
		Writer: &buf,
		Settings: config.LoggingSettings{
			Level:          "info",
			Format:         "json",
			IncludeContent: false,
			MaxSizeMB:      1,
			MaxFiles:       2,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = lg.Close() }()

	lg.Slog().Info("query executed",
		Content("user_prompt", "private manuscript paragraph"),
		slog.String("query", "sensitive user search"),
		slog.String("title", "Unpublished Draft"),
		slog.String("body", "Full PDF body text"),
		slog.String("file_path", "/home/user/secret.pdf"),
		slog.String("paper_id", "0193a000-0000-7000-8000-000000000001"),
		slog.Int("hits", 4),
		slog.String("token", "armp_secret_abc"),
	)

	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); err != nil {
		t.Fatalf("unmarshal json log: %v\nraw=%s", err, buf.String())
	}

	for _, maskedKey := range []string{"user_prompt", "query", "title", "body", "file_path", "token"} {
		if got := rec[maskedKey]; got != RedactedPlaceholder {
			t.Fatalf("rec[%q] = %v, want %q", maskedKey, got, RedactedPlaceholder)
		}
	}
	if got := rec["paper_id"]; got != "0193a000-0000-7000-8000-000000000001" {
		t.Fatalf("non-content metadata paper_id = %v, want preserved ID", got)
	}
	if got := rec["hits"]; got != float64(4) {
		t.Fatalf("non-content metadata hits = %v, want 4", got)
	}
}

func TestRotatingWriterMaxFilesOneAndConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "single.log")

	w, err := NewRotatingWriter(RotateOptions{
		Filename:     path,
		MaxSizeBytes: 128,
		MaxFiles:     1,
	})
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _ = w.Write([]byte("line-payload-0123456789abcdef\n"))
			}
		}(g)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	matches, err := filepath.Glob(filepath.Join(dir, "single.log*"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 1 || matches[0] != path {
		t.Fatalf("MaxFiles=1 produced %v, want [%s]", matches, path)
	}
}

func TestRedactAllArmariTokensURLsCookiesAndAnyValues(t *testing.T) {
	// 1. Every exported Armari token prefix must be redacted even when include_content=true.
	for _, prefix := range device.OpaqueTokenPrefixes {
		t.Run("prefix_"+prefix, func(t *testing.T) {
			secretTok := prefix + "SECRET_VALUE_987654321"
			var buf bytes.Buffer
			lg, err := New(Options{
				Writer: &buf,
				Settings: config.LoggingSettings{
					Level:          "debug",
					Format:         "json",
					IncludeContent: true,
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			lg.Slog().Info("token test "+secretTok,
				slog.String("detail", "value="+secretTok),
				ContentAny("payload", map[string]any{"nested": secretTok}),
			)
			out := buf.String()
			if strings.Contains(out, "SECRET_VALUE_987654321") {
				t.Fatalf("token with prefix %q leaked: %s", prefix, out)
			}
		})
	}

	// 2. Pattern table for OAuth query params, multi-cookie headers, URLs, and API keys.
	patternCases := []struct {
		name   string
		input  string
		secret string
	}{
		{
			name:   "oauth_code_param",
			input:  "redirect https://client.example/cb?code=OAUTH_CODE_SECRET_111&state=CSRF_STATE_222",
			secret: "OAUTH_CODE_SECRET_111",
		},
		{
			name:   "oauth_state_param",
			input:  "redirect https://client.example/cb?code=OAUTH_CODE_SECRET_111&state=CSRF_STATE_222",
			secret: "CSRF_STATE_222",
		},
		{
			name:   "oauth_code_verifier",
			input:  "POST /oauth/token?code_verifier=PKCE_VERIFIER_333&client_secret=CLIENT_SEC_444&id_token=ID_TOK_555",
			secret: "PKCE_VERIFIER_333",
		},
		{
			name:   "oauth_client_secret",
			input:  "POST /oauth/token?code_verifier=PKCE_VERIFIER_333&client_secret=CLIENT_SEC_444&id_token=ID_TOK_555",
			secret: "CLIENT_SEC_444",
		},
		{
			name:   "oauth_id_token",
			input:  "POST /oauth/token?code_verifier=PKCE_VERIFIER_333&client_secret=CLIENT_SEC_444&id_token=ID_TOK_555",
			secret: "ID_TOK_555",
		},
		{
			name:   "multi_cookie_semicolon_tail",
			input:  "Cookie: theme=dark; armari_session=COOKIE_SECRET_666; csrf=COOKIE_CSRF_777",
			secret: "COOKIE_SECRET_666",
		},
		{
			name:   "multi_cookie_third_pair",
			input:  "Cookie: theme=dark; armari_session=COOKIE_SECRET_666; csrf=COOKIE_CSRF_777",
			secret: "COOKIE_CSRF_777",
		},
		{
			name:   "set_cookie_full_value",
			input:  "Set-Cookie: armari_session=SETCOOKIE_SECRET_888; Path=/; HttpOnly; SameSite=Strict",
			secret: "SETCOOKIE_SECRET_888",
		},
		{
			name:   "url_user_pass",
			input:  "clone https://alice:PASS_999@example.com/repo.git",
			secret: "PASS_999",
		},
		{
			name:   "url_single_token_hf",
			input:  "push https://hf_SINGLETOKEN_111122223333@huggingface.co/org/repo",
			secret: "hf_SINGLETOKEN_111122223333",
		},
		{
			name:   "url_single_token_github",
			input:  "fetch https://gho_SINGLETOKEN_444455556666@github.com/org/repo",
			secret: "gho_SINGLETOKEN_444455556666",
		},
		{
			name:   "socks5_proxy_auth",
			input:  "proxy socks5://proxyuser:SOCKS_PASS_777@127.0.0.1:1080",
			secret: "SOCKS_PASS_777",
		},
		{
			name:   "socks5h_single_token",
			input:  "proxy socks5h://SOCKS_TOK_888@127.0.0.1:1080",
			secret: "SOCKS_TOK_888",
		},
	}

	for _, tc := range patternCases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactString(tc.input)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("RedactString(%q) leaked %q -> %q", tc.input, tc.secret, got)
			}
		})
	}

	// 3. slog.Any / ContentAny must recursively redact maps, slices, and structs.
	type nestedPayload struct {
		Authorization string
		Query         string
		Note          string
	}
	var buf bytes.Buffer
	lg, err := New(Options{
		Writer: &buf,
		Settings: config.LoggingSettings{
			Level:          "debug",
			Format:         "json",
			IncludeContent: false,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hdr := http.Header{}
	hdr.Add("Cookie", "a=1; session=HDR_COOKIE_SECRET")
	hdr.Add("Authorization", "Bearer HDR_BEARER_SECRET")
	lg.Slog().Info("complex any",
		slog.Any("headers", hdr),
		slog.Any("items", []string{"Bearer SLICE_SECRET_1", "https://hf_SLICE_SECRET_2@huggingface.co/x"}),
		slog.Any("meta", map[string]any{
			"query":  "SENTINEL_MAP_QUERY",
			"path":   "/Users/alice/SENTINEL_MAP_PATH.pdf",
			"secret": "MAP_SECRET_3",
		}),
		slog.Any("struct_val", nestedPayload{
			Authorization: "Bearer STRUCT_BEARER_SECRET",
			Query:         "SENTINEL_STRUCT_QUERY",
			Note:          "SENTINEL_STRUCT_NOTE",
		}),
	)
	out := buf.String()
	for _, leak := range []string{
		"HDR_COOKIE_SECRET",
		"HDR_BEARER_SECRET",
		"SLICE_SECRET_1",
		"SLICE_SECRET_2",
		"SENTINEL_MAP_QUERY",
		"SENTINEL_MAP_PATH.pdf",
		"MAP_SECRET_3",
		"STRUCT_BEARER_SECRET",
		"SENTINEL_STRUCT_QUERY",
		"SENTINEL_STRUCT_NOTE",
	} {
		if strings.Contains(out, leak) {
			t.Fatalf("slog.Any leaked %q:\n%s", leak, out)
		}
	}
}

func TestIncludeContentFalseMasksErrorQueryStringsPathsAndDomainKeys(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "river.log")
	lg, err := New(Options{
		Path: logPath,
		Settings: config.LoggingSettings{
			Level:          "debug",
			Format:         "json",
			IncludeContent: false,
			MaxSizeMB:      1,
			MaxFiles:       2,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	riverLikeErr := errors.New(`transient: Get "https://api.semanticscholar.org/graph/v1/paper/search?query=SENTINEL_UNPUBLISHED_QUERY&fields=title": read /Users/alice/Confidential/SENTINEL_PRIVATE_PAPER.pdf: i/o timeout`)
	winPathErr := errors.New(`open C:\Users\alice\Private\SENTINEL_WIN_PAPER.pdf: access denied`)
	customUnixErr := errors.New(`open /custom/vault/SENTINEL_CUSTOM_PAPER.pdf: permission denied`)
	urlPDFErr := errors.New(`Get "https://arxiv.org/pdf/2401.12345.pdf?q=SENTINEL_PDF_QUERY": context deadline exceeded`)
	lg.Slog().Info("jobexecutor.JobExecutor: Job errored; retrying",
		slog.String("error", riverLikeErr.Error()),
		slog.Any("win_err", winPathErr),
		slog.Any("custom_err", customUnixErr),
		slog.Any("url_pdf_err", urlPDFErr),
		slog.String("notes", "SENTINEL_NOTES"),
		slog.String("annotations", "SENTINEL_ANNOTATIONS"),
		slog.String("snippet", "SENTINEL_SNIPPET"),
		slog.String("fulltext", "SENTINEL_FULLTEXT"),
		slog.String("first_page_text", "SENTINEL_FIRST_PAGE"),
		slog.String("filename", "SENTINEL_FILENAME.pdf"),
		slog.Any("paths", []string{"/Users/alice/SENTINEL_PATHS_SLICE.pdf"}),
		slog.String("err_code", "transient"),
	)
	if err := lg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(raw)
	sentinels := []string{
		"SENTINEL_UNPUBLISHED_QUERY",
		"SENTINEL_PRIVATE_PAPER.pdf",
		"SENTINEL_WIN_PAPER.pdf",
		"SENTINEL_CUSTOM_PAPER.pdf",
		"SENTINEL_PDF_QUERY",
		"SENTINEL_NOTES",
		"SENTINEL_ANNOTATIONS",
		"SENTINEL_SNIPPET",
		"SENTINEL_FULLTEXT",
		"SENTINEL_FIRST_PAGE",
		"SENTINEL_FILENAME.pdf",
		"SENTINEL_PATHS_SLICE.pdf",
	}
	for _, s := range sentinels {
		if strings.Contains(content, s) {
			t.Fatalf("include_content=false leaked sentinel %q into log file:\n%s", s, content)
		}
	}
	// URL scheme/host must remain intact while query string is masked.
	if !strings.Contains(content, "https://arxiv.org/pdf/2401.12345.pdf?[REDACTED]") {
		t.Fatalf("expected URL PDF path preserved with masked query string:\n%s", content)
	}
	// Non-secret err_code must remain intact (must not confuse "err_code" with OAuth "code").
	if !strings.Contains(content, `"err_code":"transient"`) {
		t.Fatalf("non-secret err_code was wrongly masked:\n%s", content)
	}
}

func TestRotatingWriterSharingViolationRetriesAndNeverWedges(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "daemon.log")

	w, err := NewRotatingWriter(RotateOptions{
		Filename:     path,
		MaxSizeBytes: 32,
		MaxFiles:     3,
	})
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}

	errSharing := errors.New("simulated sharing violation")
	var attempts int
	var blockRotation = true
	w.isSharingErr = func(err error) bool { return errors.Is(err, errSharing) }
	w.rotateFn = func(filename string, maxFiles int) error {
		attempts++
		if blockRotation {
			return errSharing
		}
		return rotateFiles(filename, maxFiles)
	}

	// First write fits within 32B and tightens pre-existing dir to 0700.
	if _, err := w.Write([]byte("0123456789abcdef\n")); err != nil {
		t.Fatalf("initial Write: %v", err)
	}
	if runtime.GOOS != "windows" {
		di, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if di.Mode().Perm() != 0o700 {
			t.Fatalf("pre-existing log dir perm = %04o, want 0700", di.Mode().Perm())
		}
	}

	// Second write exceeds 32B -> triggers rotateFn (3 retries), falls back cleanly
	// without failing or wedging.
	if _, err := w.Write([]byte("second-line-exceeds-cap-12345\n")); err != nil {
		t.Fatalf("Write during sharing violation failed: %v", err)
	}
	if attempts != rotateRetryAttempts {
		t.Fatalf("rotate attempts = %d, want %d", attempts, rotateRetryAttempts)
	}

	// Immediate third write should honor cooldown and continue appending without retrying yet.
	if _, err := w.Write([]byte("third-line-during-cooldown\n")); err != nil {
		t.Fatalf("Write during cooldown failed: %v", err)
	}
	if attempts != rotateRetryAttempts {
		t.Fatalf("expected cooldown to skip immediate retry, attempts = %d", attempts)
	}

	// Once sharing lock clears and another rotation is forced, rotation succeeds cleanly.
	blockRotation = false
	if err := w.Rotate(); err != nil {
		t.Fatalf("Rotate after sharing clears: %v", err)
	}
	if _, err := w.Write([]byte("after-recovery\n")); err != nil {
		t.Fatalf("Write after recovery: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cur, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(cur), "after-recovery") {
		t.Fatalf("expected active log to contain post-recovery write: %q err=%v", string(cur), err)
	}
	bak, err := os.ReadFile(path + ".1")
	if err != nil || !strings.Contains(string(bak), "third-line-during-cooldown") {
		t.Fatalf("expected rotated backup .1 to preserve fallback writes: %q err=%v", string(bak), err)
	}
}

type panickingStringer struct{}

func (panickingStringer) String() string {
	panic("boom in String()")
}

func TestSanitizeAnyValueTypedNilAndPanicSafety(t *testing.T) {
	type payloadWithTypedNils struct {
		URL     *url.URL
		PathErr *os.PathError
		NetErr  *net.OpError
		Buf     *bytes.Buffer
		ErrIf   error
		StrIf   fmt.Stringer
		Safe    string
	}

	var nilURL *url.URL
	var nilPathErr *os.PathError
	var nilNetErr *net.OpError
	var nilBuf *bytes.Buffer

	cases := []struct {
		name string
		val  any
	}{
		{name: "untyped_nil", val: nil},
		{name: "typed_nil_url_stringer", val: nilURL},
		{name: "typed_nil_path_error", val: nilPathErr},
		{name: "typed_nil_net_op_error", val: nilNetErr},
		{name: "typed_nil_bytes_buffer", val: nilBuf},
		{name: "typed_nil_in_slice", val: []any{nilURL, nilPathErr, "Bearer SECRET_SLICE_TOK"}},
		{name: "typed_nil_in_map", val: map[string]any{"url": nilURL, "err": nilPathErr, "token": "armp_SECRET_MAP_TOK"}},
		{
			name: "typed_nil_fields_in_struct",
			val: payloadWithTypedNils{
				URL:     nilURL,
				PathErr: nilPathErr,
				NetErr:  nilNetErr,
				Buf:     nilBuf,
				ErrIf:   nilPathErr,
				StrIf:   nilURL,
				Safe:    "Bearer SECRET_STRUCT_TOK",
			},
		},
		{name: "panicking_stringer_recovered", val: panickingStringer{}},
	}

	var buf bytes.Buffer
	lg, err := New(Options{
		Writer: &buf,
		Settings: config.LoggingSettings{
			Level:          "debug",
			Format:         "json",
			IncludeContent: false,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			lg.Slog().Info("typed-nil probe",
				slog.Any("val", tc.val),
				ContentAny("content_val", tc.val),
			)
			out := buf.String()
			for _, secret := range []string{"SECRET_SLICE_TOK", "SECRET_MAP_TOK", "SECRET_STRUCT_TOK"} {
				if strings.Contains(out, secret) {
					t.Fatalf("leaked %q in output:\n%s", secret, out)
				}
			}
			if !json.Valid(bytes.TrimSpace(buf.Bytes())) {
				t.Fatalf("expected valid JSON log line, got:\n%s", out)
			}
		})
	}
}
