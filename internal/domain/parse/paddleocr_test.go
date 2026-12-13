package parse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPaddleOCRSelfHostedParsesAndSendsTheSharedOptions(t *testing.T) {
	fixture := loadPaddleFixture(t, "vl-selfhosted.json")
	var got map[string]any
	openapiHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/layout-parsing":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &got)
			_, _ = w.Write(fixture)
		case "/openapi.json":
			openapiHits++
			_, _ = w.Write([]byte(`{"paths":{"/layout-parsing":{},"/restructure-pages":{}},"components":{"schemas":{"InferRequest":{"properties":{"useLayoutDetection":{},"useChartRecognition":{}}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := NewPaddleOCRParser(PaddleOCRConfig{BaseURL: srv.URL, AllowNonLoopback: true, HTTPClient: srv.Client(), Version: "paddleocr-vl"})
	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatal(err)
	}
	if openapiHits != 0 {
		t.Fatalf("a parse fetched /openapi.json %d times; the probe's version is passed in", openapiHits)
	}
	if out.Result.Doc.ParserVersion != "paddleocr-vl" || len(out.Result.Doc.Blocks) == 0 || out.Result.RawExt != "json" {
		t.Fatalf("doc = %+v", out.Result.Doc.ParserVersion)
	}
	if enc, _ := got["file"].(string); enc == "" {
		t.Fatal("no file in the request")
	} else if raw, derr := base64.StdEncoding.DecodeString(enc); derr != nil {
		t.Fatalf("file is not base64: %v", derr)
	} else if want, _ := os.ReadFile(cloudSamplePDF); !bytes.Equal(raw, want) {
		t.Fatalf("streamed PDF differs from the file (%d vs %d bytes)", len(raw), len(want))
	}
	if got["fileType"] != float64(0) || got["useDocUnwarping"] != false || got["markdownIgnoreLabels"] == nil {
		t.Fatalf("request fields = %v", got)
	}
}

func TestPaddleOCRSelfHostedTruncationIsPermanent(t *testing.T) {
	// One page back for a two-page PDF: the 10-page default of PaddleX serving.
	one := `{"errorCode":0,"result":{"layoutParsingResults":[{"prunedResult":{"width":1224,"height":1584,"parsing_res_list":[{"block_label":"text","block_content":"x","block_bbox":[1,1,2,2]}]}}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(one)) }))
	defer srv.Close()
	p := NewPaddleOCRParser(PaddleOCRConfig{BaseURL: srv.URL, AllowNonLoopback: true, HTTPClient: srv.Client()})
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrParseRejected) || !strings.Contains(err.Error(), "max_num_input_imgs") {
		t.Fatalf("err = %v", err)
	}
}

func TestPaddleOCRSelfHostedStatusMapping(t *testing.T) {
	for code, permanent := range map[int]bool{422: true, 500: false, 503: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"logId":"x","errorCode":500,"errorMsg":"boom"}`))
		}))
		p := NewPaddleOCRParser(PaddleOCRConfig{BaseURL: srv.URL, AllowNonLoopback: true, HTTPClient: srv.Client()})
		_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
		srv.Close()
		if errors.Is(err, ErrParseRejected) != permanent {
			t.Errorf("HTTP %d: rejected=%v err=%v", code, errors.Is(err, ErrParseRejected), err)
		}
		if !permanent {
			var he *HTTPStatusError
			if !errors.As(err, &he) || he.StatusCode != code {
				t.Errorf("HTTP %d: want HTTPStatusError, got %v", code, err)
			}
		}
	}
}

func TestPaddleOCRHealthAndPipelineProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"logId":"x","errorCode":0,"errorMsg":"Healthy"}`))
		case "/openapi.json":
			_, _ = w.Write([]byte(`{"paths":{"/layout-parsing":{}},"components":{"schemas":{"InferRequest":{"properties":{"useTableRecognition":{},"useRegionDetection":{}}}}}}`))
		}
	}))
	defer srv.Close()
	p := NewPaddleOCRParser(PaddleOCRConfig{BaseURL: srv.URL, AllowNonLoopback: true, HTTPClient: srv.Client()})
	if err := p.CheckHealth(context.Background()); err != nil {
		t.Fatal(err)
	}
	ver, fields, err := p.versionAndFields(context.Background())
	if err != nil || ver != "pp-structurev3" {
		t.Fatalf("version = %q err=%v", ver, err)
	}
	caps := paddleCapabilities(ver, fields, PaddleOCROptions{ChartRecognition: true})
	if caps.Engine != "pp-structurev3" || caps.Source != "probe" || !slices.Contains(caps.Provides, "tables") || slices.Contains(caps.Provides, "charts") {
		t.Fatalf("caps = %+v", caps)
	}
}

func TestPaddleOCRConfigHashCoversOptionsAndMode(t *testing.T) {
	a := NewPaddleOCRParser(PaddleOCRConfig{}).ConfigHash()
	b := NewPaddleOCRParser(PaddleOCRConfig{Options: PaddleOCROptions{ChartRecognition: true}}).ConfigHash()
	c := NewPaddleOCRParser(PaddleOCRConfig{HTTPClient: http.DefaultClient, Cloud: &PaddleOCRCloudConfig{}}).ConfigHash()
	if a == b || a == c || b == c {
		t.Fatalf("hashes collide: %s %s %s", a, b, c)
	}
}

// fakePaddleCloud is a two-host fake of AI Studio: the jobs API and the
// storage that serves the result JSONL.
type fakePaddleCloud struct {
	api, storage *httptest.Server
	mu           sync.Mutex
	auth         []string
	storageAuth  []string
	submits      int
	polls        int
	pollFail     int
	running      int
	state        string
	errMsg       string
	storageFail  int // the first storageFail result downloads answer 502
	storageHits  int
	submitHTTP   int
	submitBody   string
	submitRetry  string // Retry-After header on the submit failure
	pollHTTP     int    // status served by the first pollHTTPN polls
	pollBody     string
	pollHTTPN    int
	fields       map[string]string
}

func newFakePaddleCloud(t *testing.T) *fakePaddleCloud {
	t.Helper()
	f := &fakePaddleCloud{state: "done"}
	jsonl := loadPaddleFixture(t, "vl-cloud.jsonl")
	// The cloud fixture is one page; the sample PDF has two, so serve both pages.
	two := loadPaddleFixture(t, "vl-selfhosted.json")
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	_ = json.Unmarshal(two, &env)
	jsonl = append(append([]byte{}, []byte(`{"result":`)...), append(env.Result, []byte("}\n")...)...)
	f.storage = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.storageAuth = append(f.storageAuth, r.Header.Get("Authorization"))
		f.storageHits++
		fail := f.storageHits <= f.storageFail
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write(jsonl)
	}))
	t.Cleanup(f.storage.Close)
	f.api = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/ocr/jobs":
			f.submits++
			if f.submitHTTP != 0 {
				if f.submitRetry != "" {
					w.Header().Set("Retry-After", f.submitRetry)
				}
				w.WriteHeader(f.submitHTTP)
				_, _ = w.Write([]byte(f.submitBody))
				return
			}
			_ = r.ParseMultipartForm(64 << 20)
			f.fields = map[string]string{"model": r.FormValue("model"), "optionalPayload": r.FormValue("optionalPayload")}
			_, _ = w.Write([]byte(`{"data":{"jobId":"job-1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/ocr/jobs/job-1":
			f.polls++
			if f.polls <= f.pollHTTPN {
				w.WriteHeader(f.pollHTTP)
				_, _ = w.Write([]byte(f.pollBody))
				return
			}
			if f.polls <= f.pollHTTPN+f.pollFail {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if f.polls <= f.pollHTTPN+f.pollFail+f.running {
				_, _ = w.Write([]byte(`{"data":{"jobId":"job-1","state":"running"}}`))
				return
			}
			if f.state == "failed" {
				_, _ = w.Write([]byte(`{"data":{"jobId":"job-1","state":"failed","errorMsg":"` + f.errMsg + `"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"jobId":"job-1","state":"done","resultUrl":{"jsonUrl":"` + f.storage.URL + `/result.jsonl"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakePaddleCloud) parser(token string, origins *[]string, recheck func(context.Context) error) *PaddleOCRParser {
	return NewPaddleOCRParser(PaddleOCRConfig{
		HTTPClient: f.api.Client(),
		Cloud: &PaddleOCRCloudConfig{
			APIBase: f.api.URL + "/api/v2/ocr/jobs",
			Token:   func(context.Context) (string, error) { return token, nil },
			WithJobOrigin: func(ctx context.Context, u *url.URL) context.Context {
				if origins != nil {
					*origins = append(*origins, u.Host)
				}
				return ctx
			},
			RecheckApproval: recheck,
			PollInitial:     time.Millisecond, PollMax: 2 * time.Millisecond,
		},
	})
}

func TestPaddleOCRCloudSubmitPollDownloadOnce(t *testing.T) {
	f := newFakePaddleCloud(t)
	f.pollFail, f.running = 1, 2
	// The storage host is a second TLS server: trust it through the shared client.
	var origins []string
	p := f.parser("tok-SECRET", &origins, nil)
	p.cloud.client = tlsBoth{f}
	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatal(err)
	}
	if f.submits != 1 {
		t.Fatalf("submits = %d, want exactly one upload", f.submits)
	}
	if f.polls != 4 {
		t.Fatalf("polls = %d", f.polls)
	}
	if f.auth[0] != "bearer tok-SECRET" {
		t.Fatalf("auth = %q", f.auth[0])
	}
	for _, a := range f.storageAuth {
		if a != "" {
			t.Fatalf("token leaked to storage: %q", a)
		}
	}
	if len(origins) != 1 || origins[0] != strings.TrimPrefix(f.storage.URL, "https://") {
		t.Fatalf("origins = %v", origins)
	}
	if out.Result.RawExt != "jsonl" || out.Result.Doc.ParserVersion != "cloud/"+DefaultPaddleOCRCloudModel || len(out.Result.Doc.Blocks) == 0 {
		t.Fatalf("out = %+v", out.Result.Doc.ParserVersion)
	}
	if f.fields["model"] != DefaultPaddleOCRCloudModel || !strings.Contains(f.fields["optionalPayload"], `"useDocUnwarping":false`) {
		t.Fatalf("fields = %v", f.fields)
	}
}

// tlsBoth sends API and storage requests through the client that trusts each host.
type tlsBoth struct{ f *fakePaddleCloud }

func (c tlsBoth) Do(r *http.Request) (*http.Response, error) {
	if r.URL.Host == strings.TrimPrefix(c.f.storage.URL, "https://") {
		return c.f.storage.Client().Do(r)
	}
	return c.f.api.Client().Do(r)
}

func TestPaddleOCRCloudRetriesTheDownloadWithoutUploadingAgain(t *testing.T) {
	f := newFakePaddleCloud(t)
	f.storageFail = 2
	p := f.parser("t", nil, nil)
	p.cloud.client = tlsBoth{f}
	p.cloud.cfg.DownloadRetryDelay = time.Millisecond
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	if f.submits != 1 || f.storageHits != 3 {
		t.Fatalf("submits=%d storage hits=%d, want one upload and three download attempts", f.submits, f.storageHits)
	}
	// Still failing after the attempts: final, and still no second upload.
	g := newFakePaddleCloud(t)
	g.storageFail = 99
	q := g.parser("t", nil, nil)
	q.cloud.client = tlsBoth{g}
	q.cloud.cfg.DownloadRetryDelay = time.Millisecond
	_, err := q.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, ErrParseRejected) || g.submits != 1 || g.storageHits != paddleDownloadAttempts {
		t.Fatalf("err=%v submits=%d hits=%d", err, g.submits, g.storageHits)
	}
}

func TestPaddleOCRCloudSameResultAsSelfHosted(t *testing.T) {
	f := newFakePaddleCloud(t)
	p := f.parser("t", nil, nil)
	p.cloud.client = tlsBoth{f}
	cloud, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatal(err)
	}
	local := parsePaddleFixture(t, "vl-selfhosted.json")
	if len(cloud.Result.Doc.Blocks) != len(local.Result.Doc.Blocks) {
		t.Fatalf("blocks %d vs %d", len(cloud.Result.Doc.Blocks), len(local.Result.Doc.Blocks))
	}
	for i := range local.Result.Doc.Blocks {
		a, b := cloud.Result.Doc.Blocks[i], local.Result.Doc.Blocks[i]
		if a.Type != b.Type || a.Text != b.Text || a.Markdown != b.Markdown {
			t.Fatalf("block %d differs: %+v vs %+v", i, a, b)
		}
	}
}

func TestPaddleOCRCloudRecheckStopsUpload(t *testing.T) {
	f := newFakePaddleCloud(t)
	boom := errors.New("approval revoked")
	p := f.parser("t", nil, func(context.Context) error { return boom })
	p.cloud.client = tlsBoth{f}
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if !errors.Is(err, boom) || f.submits != 0 {
		t.Fatalf("err=%v submits=%d", err, f.submits)
	}
}

func TestPaddleOCRCloudErrors(t *testing.T) {
	t.Run("missing token sends nothing", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		p := f.parser("", nil, nil)
		_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrPaddleOCRCloudAuth) || f.submits != 0 {
			t.Fatalf("err=%v submits=%d", err, f.submits)
		}
	})
	t.Run("401", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP = 401
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrPaddleOCRCloudAuth) {
			t.Fatal(err)
		}
	})
	t.Run("daily quota (403, 12001) is transient, not an auth error", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP, f.submitBody = 403, `{"errorCode":12001,"errorMsg":"daily page limit reached"}`
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		var he *HTTPStatusError
		if !errors.As(err, &he) || he.StatusCode != 429 || he.RetryAfter < 10*time.Minute || he.RetryAfter > 25*time.Hour ||
			errors.Is(err, ErrParseRejected) || errors.Is(err, ErrPaddleOCRCloudAuth) {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(he.Body, "daily") {
			t.Fatalf("message %q does not say the daily quota is used up", he.Body)
		}
	})
	t.Run("403 without a quota code stays an auth error", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP, f.submitBody = 403, `{"errorCode":10002,"errorMsg":"invalid token"}`
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrPaddleOCRCloudAuth) {
			t.Fatal(err)
		}
	})
	t.Run("rate limit (429, 12002) retries after a short pause", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP, f.submitBody = 429, `{"errorCode":12002,"errorMsg":"too frequent"}`
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		var he *HTTPStatusError
		if !errors.As(err, &he) || he.StatusCode != 429 || he.RetryAfter != time.Minute || errors.Is(err, ErrParseRejected) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("rate limit honours Retry-After", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP, f.submitBody, f.submitRetry = 429, `{"errorCode":12002}`, "7"
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		var he *HTTPStatusError
		if !errors.As(err, &he) || he.RetryAfter != 7*time.Second {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("quota or rate limit during polling keeps the same job", func(t *testing.T) {
		for _, c := range []struct {
			name, body string
			status     int
		}{
			{"12001", `{"errorCode":12001}`, 403},
			{"12002", `{"errorCode":12002}`, 429},
		} {
			f := newFakePaddleCloud(t)
			f.pollHTTP, f.pollBody, f.pollHTTPN = c.status, c.body, 2
			p := f.parser("t", nil, nil)
			p.cloud.client = tlsBoth{f}
			if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if f.submits != 1 || f.polls != 3 {
				t.Fatalf("%s: submits=%d polls=%d, want one upload and the same job polled to the end", c.name, f.submits, f.polls)
			}
		}
	})
	t.Run("size or page rejection is permanent", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.submitHTTP, f.submitBody = 400, `{"errorCode":10003,"errorMsg":"file too large"}`
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrParseRejected) || !strings.Contains(err.Error(), "file too large") {
			t.Fatal(err)
		}
	})
	t.Run("failed job is permanent", func(t *testing.T) {
		f := newFakePaddleCloud(t)
		f.state, f.errMsg = "failed", "bad pdf"
		_, err := f.parser("t", nil, nil).ParseDetailed(context.Background(), cloudSamplePDF)
		if !errors.Is(err, ErrParseRejected) || f.submits != 1 {
			t.Fatalf("err=%v submits=%d", err, f.submits)
		}
	})
	t.Run("http result url refused", func(t *testing.T) {
		c := newPaddleOCRCloud(PaddleOCRCloudConfig{APIBase: "https://x.example/api"}, http.DefaultClient, PaddleOCROptions{})
		if _, err := c.download(context.Background(), "http://evil.example/r.jsonl"); err == nil {
			t.Fatal("plain http result URL accepted")
		}
	})
	t.Run("unknown host without hook refused", func(t *testing.T) {
		var hits atomic.Int32
		c := newPaddleOCRCloud(PaddleOCRCloudConfig{APIBase: "https://x.example/api"}, doerFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return nil, errors.New("must not be called")
		}), PaddleOCROptions{})
		if _, err := c.download(context.Background(), "https://cdn.example/r.jsonl"); err == nil || hits.Load() != 0 {
			t.Fatalf("err=%v hits=%d", err, hits.Load())
		}
	})
}

func TestPaddleOCRCloudRefusesOversizedBeforeAnyRequest(t *testing.T) {
	var hits atomic.Int32
	c := newPaddleOCRCloud(PaddleOCRCloudConfig{
		Token: func(context.Context) (string, error) { return "t", nil },
	}, doerFunc(func(*http.Request) (*http.Response, error) { hits.Add(1); return nil, errors.New("no") }), PaddleOCROptions{})
	_, err := c.parse(context.Background(), cloudSamplePDF, PaddleOCRCloudMaxPages+1)
	if !errors.Is(err, ErrParseRejected) || hits.Load() != 0 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
}
