package parse

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const cloudTestToken = "tok-SECRET-123"

var cloudSamplePDF = filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")

// fakeMinerUCloud is a two-host fake of mineru.net: the API server and a
// separate storage server (presigned upload and CDN download), like the real one.
type fakeMinerUCloud struct {
	api, storage *httptest.Server
	layout       []byte

	mu          sync.Mutex
	apiAuth     []string // Authorization header of each API request
	storageAuth []string // Authorization header of each storage request
	storagePuts int
	polls       int
	uploaded    []byte
	createBody  map[string]any

	creates      int    // batch creations seen
	pollFail     int    // first polls that fail with HTTP 502
	runningPolls int    // polls that answer "running" before "done"
	state        string // final state: "done" (default) or "failed"
	errMsg       string
	createCode   string // non-empty: respond to create with this envelope code
	createHTTP   int    // non-zero: respond to create with this HTTP status
	zipBytes     func(layout []byte) []byte
}

func newFakeMinerUCloud(t *testing.T) *fakeMinerUCloud {
	t.Helper()
	f := &fakeMinerUCloud{state: "done"}
	var mid struct {
		Results map[string]struct {
			MiddleJSON json.RawMessage `json:"middle_json"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(sampleMinerUAPIResponse), &mid); err != nil {
		t.Fatal(err)
	}
	f.layout = mid.Results["sample_paper"].MiddleJSON
	f.zipBytes = func(layout []byte) []byte {
		return buildZip(t, map[string][]byte{
			"full.md":               []byte("# md"),
			"layout.json":           layout,
			"abc_model.json":        []byte(`[]`),
			"abc_content_list.json": []byte(`[]`),
		})
	}

	f.storage = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.storageAuth = append(f.storageAuth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/"):
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.storagePuts++
			f.uploaded = body
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/result.zip":
			_, _ = w.Write(f.zipBytes(f.layout))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.storage.Close)

	f.api = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		f.mu.Lock()
		f.apiAuth = append(f.apiAuth, auth)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if auth != "Bearer "+cloudTestToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"A0202","msg":"token error"}`))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/file-urls/batch":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.createBody = body
			f.creates++
			code, status := f.createCode, f.createHTTP
			f.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"msg":"slow down"}`))
				return
			}
			if code != "" {
				_, _ = fmt.Fprintf(w, `{"code":%s,"msg":"nope","trace_id":"t1"}`, code)
				return
			}
			_, _ = fmt.Fprintf(w, `{"code":0,"msg":"ok","trace_id":"t1","data":{"batch_id":"b-1","file_urls":["%s/upload/xyz?sig=SIGNED"]}}`, f.storage.URL)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/extract-results/batch/b-1":
			f.mu.Lock()
			f.polls++
			n := f.polls
			fail := n <= f.pollFail
			f.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`bad gateway`))
				return
			}
			state := "running"
			extra := `,"extract_progress":{"extracted_pages":1,"total_pages":2}`
			if n > f.runningPolls {
				state = f.state
				extra = ""
				if state == "done" {
					extra = fmt.Sprintf(`,"full_zip_url":"%s/result.zip"`, f.storage.URL)
				} else {
					extra = fmt.Sprintf(`,"err_msg":%q`, f.errMsg)
				}
			}
			_, _ = fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"batch_id":"b-1","extract_result":[{"file_name":"paper.pdf","state":%q%s}]}}`, state, extra)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.api.Close)
	return f
}

func buildZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *fakeMinerUCloud) parser(token string, jobOrigins *[]string) *MinerUParser {
	cfg := &MinerUCloudConfig{
		APIBase:     f.api.URL + MinerUCloudAPIPath,
		Token:       func(context.Context) (string, error) { return token, nil },
		PollInitial: time.Millisecond,
		PollMax:     5 * time.Millisecond,
		JobTimeout:  10 * time.Second,
		WithJobOrigin: func(ctx context.Context, u *url.URL) context.Context {
			if jobOrigins != nil {
				*jobOrigins = append(*jobOrigins, u.Scheme+"://"+u.Host)
			}
			return ctx
		},
	}
	return NewMinerUParser(MinerUConfig{HTTPClient: f.api.Client(), Cloud: cfg})
}

func TestMinerUCloudParsesThroughBatchUploadPollAndZip(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.runningPolls = 2
	var origins []string
	p := f.parser(cloudTestToken, &origins)

	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatalf("Doc.Validate: %v", err)
	}
	if len(out.Result.Doc.Blocks) == 0 {
		t.Fatalf("unexpected result: %d blocks", len(out.Result.Doc.Blocks))
	}
	if out.Result.RawExt != "json" || !bytes.Contains(out.Result.Raw, []byte("pdf_info")) {
		t.Fatalf("raw output is not layout.json (ext %q)", out.Result.RawExt)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	pdf, _ := os.ReadFile(cloudSamplePDF)
	if !bytes.Equal(f.uploaded, pdf) || f.storagePuts != 1 {
		t.Fatalf("uploaded %d bytes in %d PUTs, want the %d byte PDF once", len(f.uploaded), f.storagePuts, len(pdf))
	}
	if f.polls != 3 {
		t.Fatalf("polls = %d, want 3 (running, running, done)", f.polls)
	}
	// The token goes to the API origin only: never to the presigned upload or the CDN.
	for _, a := range f.storageAuth {
		if a != "" {
			t.Fatalf("storage request carried Authorization %q", a)
		}
	}
	for _, a := range f.apiAuth {
		if a != "Bearer "+cloudTestToken {
			t.Fatalf("API request Authorization = %q", a)
		}
	}
	// The hosts the API named are authorized per job; the API origin itself is not.
	if len(origins) != 2 || origins[0] != f.storage.URL || origins[1] != f.storage.URL {
		t.Fatalf("job origins = %v, want the storage origin twice", origins)
	}
	// Default model, neutral file name (the real name stays local).
	if got := f.createBody["model_version"]; got != DefaultMinerUCloudModel {
		t.Fatalf("model_version = %v", got)
	}
	files := f.createBody["files"].([]any)
	if name := files[0].(map[string]any)["name"]; name != "paper.pdf" {
		t.Fatalf("file name sent = %v", name)
	}
}

func TestMinerUCloudConfigHashDependsOnModel(t *testing.T) {
	a := NewMinerUParser(MinerUConfig{Cloud: &MinerUCloudConfig{ModelVersion: "vlm"}})
	b := NewMinerUParser(MinerUConfig{Cloud: &MinerUCloudConfig{ModelVersion: "pipeline"}})
	local := NewMinerUParser(MinerUConfig{BaseURL: "http://127.0.0.1:8000"})
	if a.ConfigHash() == b.ConfigHash() || a.ConfigHash() == local.ConfigHash() {
		t.Fatalf("hashes must differ: %s %s %s", a.ConfigHash(), b.ConfigHash(), local.ConfigHash())
	}
}

func TestMinerUCloudUsesContentListWhenNoLayout(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.zipBytes = func([]byte) []byte {
		return buildZip(t, map[string][]byte{
			"full.md":               []byte("# md"),
			"abc_content_list.json": []byte(`[{"type":"text","text":"Hello cloud","page_idx":0,"bbox":[100,100,500,150]}]`),
		})
	}
	out, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if len(out.Result.Doc.Blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(out.Result.Doc.Blocks))
	}
}

// The cloud zip's layout.json is the old pdf_info middle.json on the v4 API as
// documented today; the day it turns into a docvortex.middle document (the 4.x
// middle_json.json) the same ParseMinerUJSON path has to cope.
func TestMinerUCloudAcceptsEitherMiddleSchemaInTheZip(t *testing.T) {
	for name, files := range map[string]func(t *testing.T) map[string][]byte{
		"layout.json is docvortex": func(t *testing.T) map[string][]byte {
			return map[string][]byte{"full.md": []byte("# md"), "layout.json": loadV4Fixture(t)}
		},
		"middle_json.json is docvortex": func(t *testing.T) map[string][]byte {
			return map[string][]byte{"markdown.md": []byte("# md"), "middle_json.json": loadV4Fixture(t), "images/a.jpg": []byte("x")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMinerUCloud(t)
			f.zipBytes = func([]byte) []byte { return buildZip(t, files(t)) }
			out, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF)
			if err != nil {
				t.Fatalf("ParseDetailed: %v", err)
			}
			if err := out.Result.Doc.Validate(); err != nil {
				t.Fatal(err)
			}
			if out.Result.Doc.ParserVersion != "4.4.2" || len(out.Result.Doc.Blocks) < 10 {
				t.Fatalf("version %q, %d blocks", out.Result.Doc.ParserVersion, len(out.Result.Doc.Blocks))
			}
			if !bytes.Contains(out.Result.Raw, []byte("docvortex.middle")) {
				t.Fatal("raw is not the docvortex middle json")
			}
		})
	}
}

func TestMinerUCloudPrefersLayoutJSONOverMiddleJSON(t *testing.T) {
	zp := filepath.Join(t.TempDir(), "r.zip")
	if err := os.WriteFile(zp, buildZip(t, map[string][]byte{
		"middle_json.json":    []byte(`{"which":"middle"}`),
		"layout.json":         []byte(`{"which":"layout"}`),
		"x_content_list.json": []byte(`[]`),
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := extractMinerUCloudLayout(zp, 1<<20)
	if err != nil || string(data) != `{"which":"layout"}` {
		t.Fatalf("data %q err %v", data, err)
	}
}

func TestMinerUCloudRechecksApprovalRightBeforeTheUpload(t *testing.T) {
	f := newFakeMinerUCloud(t)
	p := f.parser(cloudTestToken, nil)
	revoked := errors.New("approval revoked")
	var calls int
	p.cloud.cfg.RecheckApproval = func(context.Context) error {
		calls++
		// The batch is created by now: the user revoked approval in between.
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.creates != 1 {
			t.Errorf("recheck ran with %d batches created, want exactly 1", f.creates)
		}
		return revoked
	}
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, revoked) {
		t.Fatalf("err = %v, want the recheck error", err)
	}
	if errors.Is(err, ErrParseRejected) {
		t.Fatal("a revoked approval is a skip, not a permanent rejection of the document")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if calls != 1 || f.storagePuts != 0 {
		t.Fatalf("recheck calls %d, uploads %d: the PDF must not leave after a revoke", calls, f.storagePuts)
	}
}

func TestMinerUCloudRecheckPassingUploadsOnce(t *testing.T) {
	f := newFakeMinerUCloud(t)
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.RecheckApproval = func(context.Context) error { return nil }
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storagePuts != 1 {
		t.Fatalf("uploads = %d", f.storagePuts)
	}
}

func TestMinerUCloudFailedStateIsPermanent(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.state, f.errMsg = "failed", "bad pdf"
	_, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrParseRejected) || !strings.Contains(err.Error(), "bad pdf") {
		t.Fatalf("err = %v, want ErrParseRejected with the reason", err)
	}
}

func TestMinerUCloudRejectedToken(t *testing.T) {
	f := newFakeMinerUCloud(t)
	_, err := f.parser("wrong-token", nil).ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrMinerUCloudAuth) {
		t.Fatalf("err = %v, want ErrMinerUCloudAuth", err)
	}
	if strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("error leaks the token: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storagePuts != 0 {
		t.Fatal("nothing may be uploaded with a rejected token")
	}
}

func TestMinerUCloudAuthCodeInEnvelope(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.createCode = `"A0211"`
	_, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrMinerUCloudAuth) {
		t.Fatalf("err = %v, want ErrMinerUCloudAuth", err)
	}
}

func TestMinerUCloudMissingTokenSendsNothing(t *testing.T) {
	f := newFakeMinerUCloud(t)
	_, err := f.parser("", nil).ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrMinerUCloudAuth) {
		t.Fatalf("err = %v, want ErrMinerUCloudAuth", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.apiAuth)+len(f.storageAuth) != 0 {
		t.Fatal("no request may be sent without a token")
	}
}

func TestMinerUCloudQuotaIsTransientWithMessage(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.createCode = "-60018"
	_, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF)
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != http.StatusTooManyRequests || hs.RetryAfter <= 0 || !strings.Contains(hs.Error(), "quota") {
		t.Fatalf("err = %v, want a 429 HTTPStatusError with retry-after and a quota message", err)
	}
}

func TestMinerUCloudHTTP429KeepsRetryAfter(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	p := NewMinerUParser(MinerUConfig{HTTPClient: srv.Client(), Cloud: &MinerUCloudConfig{
		APIBase: srv.URL + MinerUCloudAPIPath,
		Token:   func(context.Context) (string, error) { return cloudTestToken, nil },
	}})
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != 429 || hs.RetryAfter != 90*time.Second {
		t.Fatalf("err = %v", err)
	}
}

func TestMinerUCloudRefusesOversizedAndTooManyPagesBeforeUpload(t *testing.T) {
	f := newFakeMinerUCloud(t)
	p := f.parser(cloudTestToken, nil)
	if _, err := p.cloud.parse(context.Background(), cloudSamplePDF, MinerUCloudMaxPages+1); !errors.Is(err, ErrParseRejected) {
		t.Fatalf("too many pages: err = %v", err)
	}
	big := filepath.Join(t.TempDir(), "big.pdf")
	fh, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(MinerUCloudMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if _, err := p.cloud.parse(context.Background(), big, 1); !errors.Is(err, ErrParseRejected) {
		t.Fatalf("too large: err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.apiAuth) != 0 {
		t.Fatal("a refused document must not reach the network")
	}
}

func TestMinerUCloudStopsWhenContextCanceledWhilePolling(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.runningPolls = 1 << 30
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := f.parser(cloudTestToken, nil).ParseDetailed(ctx, cloudSamplePDF)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestMinerUCloudJobTimeout(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.runningPolls = 1 << 30
	p := f.parser(cloudTestToken, nil)
	p.cloud.cfg.JobTimeout = time.Second // the upload must finish first, also on a loaded runner
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrParseRejected) || !strings.Contains(err.Error(), "no result after") {
		t.Fatalf("err = %v, want a final job timeout", err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want 1 and 1", f.creates, f.storagePuts)
	}
}

func TestMinerUCloudPollBlipsKeepTheSameBatch(t *testing.T) {
	f := newFakeMinerUCloud(t)
	f.pollFail = 4
	if _, err := f.parser(cloudTestToken, nil).ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatalf("transient poll failures must not end the job: %v", err)
	}
	if f.creates != 1 || f.storagePuts != 1 {
		t.Fatalf("creates=%d puts=%d, want 1 and 1 (no second upload)", f.creates, f.storagePuts)
	}
}

func TestMinerUCloudFailuresAfterDoneAreFinal(t *testing.T) {
	cases := map[string]func(f *fakeMinerUCloud, p *MinerUParser){
		"no layout in archive": func(f *fakeMinerUCloud, _ *MinerUParser) {
			f.zipBytes = func([]byte) []byte { return buildZip(t0, map[string][]byte{"full.md": []byte("x")}) }
		},
		"archive over the cap": func(_ *fakeMinerUCloud, p *MinerUParser) { p.cloud.cfg.MaxZipBytes = 64 },
		"unrecognized payload": func(f *fakeMinerUCloud, _ *MinerUParser) {
			f.zipBytes = func([]byte) []byte { return buildZip(t0, map[string][]byte{"layout.json": []byte(`{"nope":1}`)}) }
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t0 = t
			f := newFakeMinerUCloud(t)
			p := f.parser(cloudTestToken, nil)
			mutate(f, p)
			_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
			if !errors.Is(err, ErrParseRejected) {
				t.Fatalf("err = %v, want ErrParseRejected (never retried)", err)
			}
			var hs *HTTPStatusError
			if errors.As(err, &hs) {
				t.Fatalf("err carries an HTTP status that would trigger a deferral retry: %v", err)
			}
			if f.creates != 1 || f.storagePuts != 1 {
				t.Fatalf("creates=%d puts=%d, want 1 and 1", f.creates, f.storagePuts)
			}
		})
	}
}

// t0 lets the table above build zips with the running subtest's *testing.T.
var t0 *testing.T

func TestMinerUCloudRefusesUnauthorizedHostWithoutHook(t *testing.T) {
	f := newFakeMinerUCloud(t)
	p := NewMinerUParser(MinerUConfig{HTTPClient: f.api.Client(), Cloud: &MinerUCloudConfig{
		APIBase: f.api.URL + MinerUCloudAPIPath,
		Token:   func(context.Context) (string, error) { return cloudTestToken, nil },
	}})
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "no way to authorize host") {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storagePuts != 0 {
		t.Fatal("the PDF must not be uploaded to a host nothing authorized")
	}
}

func TestMinerUCloudRefusesPlainHTTPUploadURL(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"batch_id":"b","file_urls":["http://example.invalid/upload"]}}`))
	}))
	defer api.Close()
	p := NewMinerUParser(MinerUConfig{HTTPClient: api.Client(), Cloud: &MinerUCloudConfig{
		APIBase:       api.URL + MinerUCloudAPIPath,
		Token:         func(context.Context) (string, error) { return cloudTestToken, nil },
		WithJobOrigin: func(ctx context.Context, _ *url.URL) context.Context { return ctx },
	}})
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("err = %v", err)
	}
}

func zipWithUnsafeEntry(t *testing.T, name string, extra map[string][]byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	_, _ = w.Write([]byte(`{"pdf_info":[{"page_idx":0,"page_size":[1,1]}],"evil":true}`))
	for n, data := range extra {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		_, _ = w.Write(data)
	}
	_ = zw.Close()
	zp := filepath.Join(t.TempDir(), "r.zip")
	if err := os.WriteFile(zp, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return zp
}

var unsafeZipNames = []string{"../layout.json", "a/../../layout.json", "/etc/layout.json", `..\layout.json`, "a\x00/layout.json"}

// An entry that could escape a directory is never read and never selected, but
// it does not poison the rest of the archive: the paid-for result is still used.
func TestExtractMinerUCloudLayoutSkipsZipSlipEntriesAndKeepsTheRest(t *testing.T) {
	for _, name := range unsafeZipNames {
		zp := zipWithUnsafeEntry(t, name, map[string][]byte{"layout.json": []byte(`{"safe":true}`)})
		data, err := extractMinerUCloudLayout(zp, 1<<20)
		if err != nil {
			t.Fatalf("entry %q: %v, want the safe layout.json to be used", name, err)
		}
		if string(data) != `{"safe":true}` {
			t.Fatalf("entry %q: read %q, an unsafe entry was read", name, data)
		}
	}
}

func TestExtractMinerUCloudLayoutNeverSelectsAnUnsafeEntryAlone(t *testing.T) {
	for _, name := range unsafeZipNames {
		zp := zipWithUnsafeEntry(t, name, nil)
		_, err := extractMinerUCloudLayout(zp, 1<<20)
		if err == nil || !strings.Contains(err.Error(), "neither") {
			t.Fatalf("entry %q: err = %v, want no usable entry", name, err)
		}
	}
}

func TestExtractMinerUCloudLayoutRejectsOversizedEntry(t *testing.T) {
	zp := filepath.Join(t.TempDir(), "r.zip")
	if err := os.WriteFile(zp, buildZip(t, map[string][]byte{"layout.json": bytes.Repeat([]byte("a"), 2048)}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractMinerUCloudLayout(zp, 1024); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want size refusal", err)
	}
}

func TestExtractMinerUCloudLayoutRejectsLyingHeader(t *testing.T) {
	// A header that claims a small size while the data is large: the read bound must hold.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "layout.json", Method: zip.Store})
	_, _ = w.Write(bytes.Repeat([]byte("a"), 4096))
	_ = zw.Close()
	raw := buf.Bytes()
	// Patch the central directory's and local header's uncompressed size fields to 16.
	patchZipSizes(raw, 16)
	zp := filepath.Join(t.TempDir(), "r.zip")
	if err := os.WriteFile(zp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := extractMinerUCloudLayout(zp, 1024); err == nil && len(data) > 1024 {
		t.Fatalf("read %d bytes past the cap", len(data))
	}
}

func patchZipSizes(raw []byte, size uint32) {
	put := func(off int) {
		raw[off], raw[off+1], raw[off+2], raw[off+3] = byte(size), byte(size>>8), byte(size>>16), byte(size>>24)
	}
	for i := 0; i+4 <= len(raw); i++ {
		switch {
		case bytes.Equal(raw[i:i+4], []byte{0x50, 0x4b, 0x03, 0x04}): // local header: sizes at +18, +22
			put(i + 18)
			put(i + 22)
		case bytes.Equal(raw[i:i+4], []byte{0x50, 0x4b, 0x01, 0x02}): // central: sizes at +20, +24
			put(i + 20)
			put(i + 24)
		}
	}
}

func TestMinerUCloudNeedsHTTPSAPIBase(t *testing.T) {
	p := NewMinerUParser(MinerUConfig{HTTPClient: http.DefaultClient, Cloud: &MinerUCloudConfig{
		APIBase: "http://mineru.net/api/v4",
		Token:   func(context.Context) (string, error) { return cloudTestToken, nil },
	}})
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("err = %v", err)
	}
}

func TestMinerUCloudWithoutClientFailsClosed(t *testing.T) {
	p := NewMinerUParser(MinerUConfig{Cloud: &MinerUCloudConfig{
		Token: func(context.Context) (string, error) { return cloudTestToken, nil },
	}})
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err == nil || !strings.Contains(err.Error(), "no privacy-checked HTTP client") {
		t.Fatalf("err = %v", err)
	}
}

func TestMinerUCloudCheckHealthIsTokenOnlyNoRequest(t *testing.T) {
	called := false
	p := NewMinerUParser(MinerUConfig{HTTPClient: doerFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("must not be called")
	}), Cloud: &MinerUCloudConfig{Token: func(context.Context) (string, error) { return cloudTestToken, nil }}})
	if err := p.CheckHealth(context.Background()); err != nil || called {
		t.Fatalf("CheckHealth = %v, request sent = %v", err, called)
	}
	p = NewMinerUParser(MinerUConfig{Cloud: &MinerUCloudConfig{Token: func(context.Context) (string, error) { return "", nil }}})
	if err := p.CheckHealth(context.Background()); !errors.Is(err, ErrMinerUCloudAuth) {
		t.Fatalf("empty token: %v", err)
	}
}

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }
