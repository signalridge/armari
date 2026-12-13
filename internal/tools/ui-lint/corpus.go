package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
)

const (
	defaultArxivBaseURL = "https://arxiv.org/pdf"
	defaultUserAgent    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
	minDownloadDelay    = 3 * time.Second
)

// DefaultArxivIDs lists well-known public arXiv papers used to populate a realistic corpus.
var DefaultArxivIDs = []string{
	"1706.03762",
	"1810.04805",
	"2005.11401",
	"1512.03385",
	"2303.08774",
	"2310.06825",
	"2401.04088",
	"2402.17764",
	"2305.10601",
	"1608.06993",
	"2103.14030",
	"2111.06377",
	"1909.05088",
	"1409.3215",
	"1506.02640",
	"1603.08155",
	"1703.06870",
	"1801.04381",
	"1910.10683",
	"2010.11929",
	"2106.09685",
	"2203.02155",
	"2205.14135",
	"2304.02643",
	"2307.09288",
}

// CorpusDownloadOptions configures arXiv PDF downloading.
type CorpusDownloadOptions struct {
	BaseURL   string
	DstDir    string
	IDs       []string
	Count     int
	Delay     time.Duration
	UserAgent string
	Sleep     func(time.Duration) error
	Fetcher   func(ctx context.Context, urlStr, ua, outPath string) error
}

// DiscoverLocales scans locales/*.json and returns canonical UI locale tags
// in deterministic order (en, zh-Hans, zh-Hant, ja, de, ar, then sorted others).
func DiscoverLocales(localesDir string) ([]string, error) {
	entries, err := os.ReadDir(localesDir)
	if err != nil {
		return nil, fmt.Errorf("read locales dir %s: %w", localesDir, err)
	}
	order := map[string]int{
		"en":      0,
		"zh-Hans": 1,
		"zh-Hant": 2,
		"ja":      3,
		"de":      4,
		"ar":      5,
	}
	var out []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		tag := strings.TrimSuffix(name, ".json")
		if tag != "" {
			out = append(out, tag)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no *.json locale catalogs found in %s", localesDir)
	}
	sort.Slice(out, func(i, j int) bool {
		oi, oki := order[out[i]]
		oj, okj := order[out[j]]
		switch {
		case oki && okj:
			return oi < oj
		case oki:
			return true
		case okj:
			return false
		default:
			return out[i] < out[j]
		}
	})
	return out, nil
}

// DownloadArxivCorpus downloads up to Count valid PDFs from BaseURL into DstDir,
// spacing requests by at least 3 seconds and verifying the %PDF- header.
func DownloadArxivCorpus(ctx context.Context, opts CorpusDownloadOptions) ([]string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultArxivBaseURL
	}
	ids := opts.IDs
	if len(ids) == 0 {
		ids = DefaultArxivIDs
	}
	count := opts.Count
	if count <= 0 {
		count = 20
	}
	delay := opts.Delay
	if delay < minDownloadDelay {
		delay = minDownloadDelay
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = defaultUserAgent
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = func(d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	fetchFn := opts.Fetcher
	if fetchFn == nil {
		fetchFn = curlFetchPDF
	}

	if err := os.MkdirAll(opts.DstDir, 0o755); err != nil {
		return nil, fmt.Errorf("create corpus dir %s: %w", opts.DstDir, err)
	}

	var paths []string
	var attempted bool
	for _, id := range ids {
		if len(paths) >= count {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		outPath := filepath.Join(opts.DstDir, sanitizeArxivFilename(id)+".pdf")
		if isValidPDFFile(outPath) {
			paths = append(paths, outPath)
			continue
		}

		if attempted {
			if err := sleepFn(delay); err != nil {
				return nil, err
			}
		}
		attempted = true

		tmpPath := outPath + ".tmp"
		_ = os.Remove(tmpPath)
		pdfURL := baseURL + "/" + id
		if err := fetchFn(ctx, pdfURL, ua, tmpPath); err != nil {
			_ = os.Remove(tmpPath)
			fmt.Fprintf(os.Stderr, "ui-lint: skip %s: %v\n", pdfURL, err)
			continue
		}
		if !isValidPDFFile(tmpPath) {
			_ = os.Remove(tmpPath)
			fmt.Fprintf(os.Stderr, "ui-lint: skip %s: response is not a valid PDF\n", pdfURL)
			continue
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("save %s: %w", outPath, err)
		}
		paths = append(paths, outPath)
	}

	if len(paths) == 0 {
		return nil, fmt.Errorf("failed to download any valid PDFs into %s", opts.DstDir)
	}
	return paths, nil
}

func sanitizeArxivFilename(id string) string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(id)
}

func curlFetchPDF(ctx context.Context, urlStr, ua, outPath string) error {
	cmd := exec.CommandContext(ctx, "curl", "-fsSL", "-A", ua, "--max-time", "45", "-o", outPath, urlStr)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("curl %s: %w (%s)", urlStr, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isValidPDFFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [5]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil || n < 5 {
		return false
	}
	return bytes.Equal(hdr[:], []byte("%PDF-"))
}

// ServerSession represents a running headless armari server populated with test data.
type ServerSession struct {
	RunRoot       string
	DataDir       string
	LibraryDir    string
	ConfigPath    string
	RemoteURL     string
	SessionCookie *http.Cookie
	FirstPaperID  string
	SecondPaperID string
	DaemonClient  *daemon.Client
	cmd           *exec.Cmd
	cancel        context.CancelFunc
	waitDone      chan error
}

// Close shuts down the armari serve process and removes the temporary run directory.
func (s *ServerSession) Close() {
	if s.DaemonClient != nil {
		_ = s.DaemonClient.Close()
		s.DaemonClient = nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(os.Interrupt)
		select {
		case <-s.waitDone:
		case <-time.After(5 * time.Second):
			killGroup(s.cmd)
			<-s.waitDone
		}
		// Sweep any stragglers the server left in its process group.
		killGroup(s.cmd)
	}
	if s.RunRoot != "" {
		_ = os.RemoveAll(s.RunRoot)
	}
}

// StartServerAndSeed initializes a temporary armari library, starts `armari serve`
// with remote Web UI enabled over loopback HTTPS, imports pdfPaths, seeds organization
// fixtures, and redeems an owner session cookie.
func StartServerAndSeed(ctx context.Context, armariBin string, pdfPaths []string) (*ServerSession, error) {
	runRoot, err := os.MkdirTemp("", "armari-ui-lint-run-*")
	if err != nil {
		return nil, fmt.Errorf("create run temp dir: %w", err)
	}
	dataDir := filepath.Join(runRoot, "data")
	libDir := filepath.Join(runRoot, "library")
	cfgPath := filepath.Join(dataDir, "config.toml")
	certPath := filepath.Join(runRoot, "cert.pem")
	keyPath := filepath.Join(runRoot, "key.pem")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		_ = os.RemoveAll(runRoot)
		return nil, err
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		_ = os.RemoveAll(runRoot)
		return nil, err
	}

	cleanupOnErr := func(retErr error) (*ServerSession, error) {
		_ = os.RemoveAll(runRoot)
		return nil, retErr
	}

	if err := generateSelfSignedCert(certPath, keyPath); err != nil {
		return cleanupOnErr(fmt.Errorf("generate TLS cert: %w", err))
	}
	remoteAddr, err := reserveLoopbackAddr()
	if err != nil {
		return cleanupOnErr(fmt.Errorf("reserve loopback port: %w", err))
	}
	_, port, _ := net.SplitHostPort(remoteAddr)
	remoteURL := "https://localhost:" + port

	env := append(os.Environ(),
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
		"ARMARI_CONFIG="+cfgPath,
		"ARMARI_SECRET_STORE=memory",
	)

	initCmd := exec.CommandContext(ctx, armariBin, "--data", dataDir, "--library-dir", libDir, "library", "init")
	initCmd.Env = env
	if out, err := initCmd.CombinedOutput(); err != nil {
		return cleanupOnErr(fmt.Errorf("armari library init: %w\n%s", err, out))
	}

	cfgContent := fmt.Sprintf(`config_version = 1

[ui]
language = "en"
theme = "light"

[privacy]
default_network_mode = "no_upstream"

[secrets]
backend = "memory"

[remote]
enabled = true
listen = %q
public_url = %q
tls_cert = %q
tls_key = %q
web_ui_enabled = true
`, remoteAddr, remoteURL, filepath.ToSlash(certPath), filepath.ToSlash(keyPath))
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		return cleanupOnErr(fmt.Errorf("write config.toml: %w", err))
	}

	srvCtx, cancel := context.WithCancel(ctx)
	cmd := startableCommand(srvCtx, armariBin, "--data", dataDir, "--library-dir", libDir, "--config", cfgPath, "serve")
	cmd.Env = env
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		cancel()
		return cleanupOnErr(fmt.Errorf("start armari serve: %w", err))
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	sess := &ServerSession{
		RunRoot:    runRoot,
		DataDir:    dataDir,
		LibraryDir: libDir,
		ConfigPath: cfgPath,
		RemoteURL:  remoteURL,
		cmd:        cmd,
		cancel:     cancel,
		waitDone:   waitDone,
	}

	dc, err := waitDaemonClient(ctx, dataDir, waitDone, &logBuf)
	if err != nil {
		sess.Close()
		return nil, err
	}
	sess.DaemonClient = dc

	owner := daemon.Caller{Transport: string(op.TransportCLI), Subject: "ui-lint"}

	// Set library network mode to no_upstream so remote /ui/ listener starts without enabling outbound scraping.
	if _, err := invokeDaemonJSON(ctx, dc, owner, "privacy.set", map[string]any{
		"requestId":          "ui-lint-privacy",
		"defaultNetworkMode": "no_upstream",
		"libraryNetworkMode": "no_upstream",
	}); err != nil {
		sess.Close()
		return nil, fmt.Errorf("privacy.set: %w", err)
	}

	hc := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "localhost"},
			DialContext: func(dCtx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dCtx, network, remoteAddr)
			},
		},
	}
	if err := waitHTTPSReady(ctx, hc, remoteURL+"/readyz"); err != nil {
		sess.Close()
		return nil, fmt.Errorf("wait remote readyz: %w (logs: %s)", err, logBuf.String())
	}

	// Import all real arXiv PDFs through import.file op.
	importResRaw, err := invokeDaemonJSON(ctx, dc, owner, "import.file", map[string]any{
		"requestId": "ui-lint-import",
		"paths":     pdfPaths,
	})
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("import.file: %w", err)
	}
	var importOut struct {
		Imported int `json:"imported"`
		Failed   int `json:"failed"`
	}
	_ = json.Unmarshal(importResRaw, &importOut)
	if importOut.Imported == 0 {
		sess.Close()
		return nil, fmt.Errorf("import.file imported 0 papers (raw: %s)", string(importResRaw))
	}

	// Wait for initial PDF text/parse jobs so titles, authors and parsed references (graph nodes) populate.
	if err := waitJobsSettled(ctx, dc, owner, 90*time.Second, "import"); err != nil {
		sess.Close()
		return nil, err
	}

	// List papers to find IDs and seed collections, tags, smart filters, and notes.
	listRaw, err := invokeDaemonJSON(ctx, dc, owner, "paper.list", map[string]any{
		"page": map[string]any{"limit": 50},
	})
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("paper.list: %w", err)
	}
	var listOut struct {
		Data []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal(listRaw, &listOut); err != nil || len(listOut.Data) == 0 {
		sess.Close()
		return nil, fmt.Errorf("paper.list returned no papers: %s (%v)", string(listRaw), err)
	}
	sess.FirstPaperID = listOut.Data[0].ID
	for _, p := range listOut.Data {
		if strings.Contains(p.Title, "1706.03762") || strings.Contains(p.Title, "Attention") {
			sess.FirstPaperID = p.ID
			break
		}
	}
	// The notes and annotations fixtures quote the Vision Transformer paper, so that paper is the
	// second one whenever it is in the corpus; any other paper is the fallback.
	for _, p := range listOut.Data {
		if p.ID != sess.FirstPaperID && (strings.Contains(p.Title, "2010.11929") || strings.Contains(p.Title, "An Image is Worth")) {
			sess.SecondPaperID = p.ID
			break
		}
	}
	if sess.SecondPaperID == "" {
		for _, p := range listOut.Data {
			if p.ID != sess.FirstPaperID {
				sess.SecondPaperID = p.ID
				break
			}
		}
	}

	fixturePapers := make([]fixturePaper, 0, len(listOut.Data))
	for _, p := range listOut.Data {
		fixturePapers = append(fixturePapers, fixturePaper{ID: p.ID, Title: p.Title})
	}
	var otherIDs []string
	for _, p := range listOut.Data {
		if p.ID != sess.FirstPaperID && p.ID != sess.SecondPaperID {
			otherIDs = append(otherIDs, p.ID)
		}
	}
	// Fixture failures abort the run: a silently missing fixture would leave its state
	// empty, and an empty state passes every audit rule vacuously.
	if err := seedLibraryFixtures(ctx, dc, owner, sess.FirstPaperID, sess.SecondPaperID); err != nil {
		sess.Close()
		return nil, fmt.Errorf("seed library fixtures: %w", err)
	}
	if err := seedReviewAndAnnotationFixtures(ctx, dc, owner, sess.SecondPaperID, otherIDs); err != nil {
		sess.Close()
		return nil, fmt.Errorf("seed review/annotation fixtures: %w", err)
	}
	// The offline fixture parses no bibliographies, so write a realistic citation
	// structure (real edges between library papers plus a few external references)
	// for the graph states, then let any follow-up work and the needs-review writes
	// above settle before the audit starts reading the UI.
	edges, err := seedCitationEdges(ctx, dataDir, fixturePapers)
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("seed citation edges: %w", err)
	}
	fmt.Fprintf(os.Stderr, "ui-lint: seeded %d citation edges\n", edges)
	if err := waitJobsSettled(ctx, dc, owner, 60*time.Second, "seed"); err != nil {
		sess.Close()
		return nil, err
	}
	if err := verifyNeedsReview(ctx, dc, owner); err != nil {
		sess.Close()
		return nil, err
	}

	// Establish owner session cookie via passkey.bootstrap -> POST /auth/bootstrap.
	bootRaw, err := invokeDaemonJSON(ctx, dc, owner, "passkey.bootstrap", map[string]any{
		"requestId": "ui-lint-bootstrap",
		"label":     "ui-lint",
	})
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("passkey.bootstrap: %w", err)
	}
	var bootOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(bootRaw, &bootOut); err != nil || bootOut.Token == "" {
		sess.Close()
		return nil, fmt.Errorf("decode passkey.bootstrap: %w (%s)", err, string(bootRaw))
	}

	reqBoot, err := http.NewRequestWithContext(ctx, http.MethodPost, remoteURL+"/auth/bootstrap", strings.NewReader(url.Values{"token": {bootOut.Token}}.Encode()))
	if err != nil {
		sess.Close()
		return nil, err
	}
	reqBoot.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBoot.Header.Set("Origin", remoteURL)
	reqBoot.Header.Set("Sec-Fetch-Site", "same-origin")
	respBoot, err := hc.Do(reqBoot)
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("POST /auth/bootstrap: %w", err)
	}
	_ = respBoot.Body.Close()
	if respBoot.StatusCode != http.StatusOK || len(respBoot.Cookies()) == 0 {
		sess.Close()
		return nil, fmt.Errorf("POST /auth/bootstrap status=%d cookies=%v", respBoot.StatusCode, respBoot.Cookies())
	}
	sess.SessionCookie = respBoot.Cookies()[0]
	return sess, nil
}

// fixtureCall invokes one op for a fixture and names the op and request in the error.
func fixtureCall(ctx context.Context, dc *daemon.Client, owner daemon.Caller, opName, requestID string, body map[string]any) ([]byte, error) {
	if requestID != "" {
		body["requestId"] = requestID
	}
	raw, err := invokeDaemonJSON(ctx, dc, owner, opName, body)
	if err != nil {
		return nil, fmt.Errorf("%s (%s): %w", opName, requestID, err)
	}
	return raw, nil
}

// fixtureCreateID runs a create op and returns the new entity ID, failing when none comes back.
func fixtureCreateID(ctx context.Context, dc *daemon.Client, owner daemon.Caller, opName, requestID string, body map[string]any) (string, error) {
	raw, err := fixtureCall(ctx, dc, owner, opName, requestID, body)
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" {
		return "", fmt.Errorf("%s (%s): no id in response %s (%v)", opName, requestID, string(raw), err)
	}
	return out.ID, nil
}

func seedLibraryFixtures(ctx context.Context, dc *daemon.Client, owner daemon.Caller, p1, p2 string) error {
	if p1 == "" || p2 == "" {
		return fmt.Errorf("need two papers, got %q and %q", p1, p2)
	}
	col1, err := fixtureCreateID(ctx, dc, owner, "collection.create", "ui-lint-col-1", map[string]any{
		"name": "Hybrid Retrieval & Indexing / 混合检索与索引",
	})
	if err != nil {
		return err
	}
	if _, err := fixtureCall(ctx, dc, owner, "collection.add", "ui-lint-col-add-1", map[string]any{
		"collectionId": col1,
		"scope":        map[string]any{"ids": []string{p1}},
	}); err != nil {
		return err
	}
	// The second folder holds the second paper alone: the notes and annotations
	// states select it from there (see seedReviewAndAnnotationFixtures).
	col2, err := fixtureCreateID(ctx, dc, owner, "collection.create", "ui-lint-col-2", map[string]any{
		"name": "Transformers & Long-Context Benchmarks",
	})
	if err != nil {
		return err
	}
	if _, err := fixtureCall(ctx, dc, owner, "collection.add", "ui-lint-col-add-2", map[string]any{
		"collectionId": col2,
		"scope":        map[string]any{"ids": []string{p2}},
	}); err != nil {
		return err
	}
	if _, err := fixtureCall(ctx, dc, owner, "tag.create", "ui-lint-tag-1", map[string]any{"name": "arxiv-corpus"}); err != nil {
		return err
	}
	if _, err := fixtureCall(ctx, dc, owner, "tag.apply", "ui-lint-tag-apply-1", map[string]any{
		"scope": map[string]any{"ids": []string{p1}},
		"add":   []string{"arxiv-corpus"},
	}); err != nil {
		return err
	}
	if _, err := fixtureCall(ctx, dc, owner, "note.create", "ui-lint-note-1", map[string]any{
		"selector": map[string]any{"id": p1},
		"bodyMd":   "# Architecture Notes\n\nSample multi-line note for UI layout verification.\nIncludes secondary details and formatting.",
	}); err != nil {
		return err
	}
	_, err = fixtureCall(ctx, dc, owner, "smart-filter.create", "ui-lint-sf-1", map[string]any{
		"name":  "Recent Preprints",
		"query": "year:>=2015",
	})
	return err
}

// needsReviewSeedCount is how many papers beyond the first two are flagged needs_review.
const needsReviewSeedCount = 3

// seedReviewAndAnnotationFixtures gives the audited UI the data behind three states
// that otherwise render empty: the needs-review bucket, the notes tab (two notes) and
// the annotations tab (highlights with and without comments). Notes and annotations go
// on paper, the second paper, so the first paper (opened by the reader and graph
// states) keeps its plain tab strip. Any failure aborts the run.
func seedReviewAndAnnotationFixtures(ctx context.Context, dc *daemon.Client, owner daemon.Caller, paper string, others []string) error {
	// Take them from the tail of the list (the oldest imports) so the paper a state
	// auto-selects first stays a normal one.
	if len(others) > needsReviewSeedCount {
		others = others[len(others)-needsReviewSeedCount:]
	}
	if len(others) != needsReviewSeedCount {
		return fmt.Errorf("need %d papers for the needs-review bucket, have %d", needsReviewSeedCount, len(others))
	}
	for i, id := range others {
		if _, err := fixtureCall(ctx, dc, owner, "paper.update", fmt.Sprintf("ui-lint-needs-review-%d", i), map[string]any{
			"selector": map[string]any{"id": id},
			"status":   "needs_review",
			"extra":    map[string]any{"needs_review_reason": "ambiguous title match"},
		}); err != nil {
			return err
		}
	}
	if paper == "" {
		return fmt.Errorf("no second paper for the notes and annotations fixtures")
	}
	for i, body := range []string{
		"# Architecture Notes\n\nSample multi-line note for UI layout verification.\nIncludes secondary details and formatting.",
		"## Open questions\n\n- Does smaller patch size help at equal compute?\n- Check position-embedding ablation, appendix D.",
	} {
		if _, err := fixtureCall(ctx, dc, owner, "note.create", fmt.Sprintf("ui-lint-note-p2-%d", i+1), map[string]any{
			"selector": map[string]any{"id": paper},
			"bodyMd":   body,
		}); err != nil {
			return err
		}
	}
	raw, err := fixtureCall(ctx, dc, owner, "paper.get", "", map[string]any{"selector": map[string]any{"id": paper}})
	if err != nil {
		return err
	}
	var detail struct {
		Attachments []struct {
			ID string `json:"id"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil || len(detail.Attachments) == 0 {
		return fmt.Errorf("paper.get: second paper has no attachment to annotate (%v)", err)
	}
	att := detail.Attachments[0].ID
	fixtures := []struct {
		page    int
		text    string
		comment string
		color   string
		y       float64
	}{
		{1, "a pure transformer applied directly to sequences of image patches", "Core claim", "yellow", 120},
		{1, "can perform very well on image classification tasks", "", "green", 160},
		{2, "We split an image into fixed-size patches", "Compare patch size ablations, appendix D.", "blue", 200},
		// A long quote whose keyword sits far from the start, and a Chinese quote with PDF layout
		// spaces inside words: the palette rows must keep the match visible and highlighted.
		{3, "Inductive biases such as translation equivariance", "", "yellow", 240},
		{3, "视觉 Transformer 将图像切分为图像块并 直接建模，超过卷 积网络", "补充：曲 面求交相关", "green", 280},
	}
	for i, f := range fixtures {
		if _, err := fixtureCall(ctx, dc, owner, "annotation.create", fmt.Sprintf("ui-lint-annot-%d", i), map[string]any{
			"attachmentId": att,
			"type":         "highlight",
			"text":         f.text,
			"comment":      f.comment,
			"color":        f.color,
			"page":         f.page,
			"rects":        [][]float64{{72, f.y, 420, f.y + 14}},
		}); err != nil {
			return err
		}
	}
	return nil
}

// verifyNeedsReview fails the run when background work flipped a needs-review fixture back.
func verifyNeedsReview(ctx context.Context, dc *daemon.Client, owner daemon.Caller) error {
	raw, err := fixtureCall(ctx, dc, owner, "paper.counts", "", map[string]any{})
	if err != nil {
		return err
	}
	var counts struct {
		NeedsReview int `json:"needsReview"`
	}
	if err := json.Unmarshal(raw, &counts); err != nil {
		return fmt.Errorf("decode paper.counts: %w", err)
	}
	if counts.NeedsReview != needsReviewSeedCount {
		return fmt.Errorf("needs-review fixture unstable: want %d papers, paper.counts reports %d", needsReviewSeedCount, counts.NeedsReview)
	}
	return nil
}

func invokeDaemonJSON(ctx context.Context, dc *daemon.Client, caller daemon.Caller, opName string, body any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return dc.Invoke(ctx, caller, opName, payload)
}

func waitDaemonClient(ctx context.Context, dataDir string, waitDone <-chan error, logBuf *bytes.Buffer) (*daemon.Client, error) {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-waitDone:
			return nil, fmt.Errorf("armari serve exited early: %v (logs: %s)", err, logBuf.String())
		default:
		}
		dc, _, err := daemon.Discover(ctx, dataDir)
		if err == nil {
			return dc, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for daemon UDS in %s (logs: %s)", dataDir, logBuf.String())
}

func waitHTTPSReady(ctx context.Context, hc *http.Client, readyURL string) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s", readyURL)
}

// jobStallWindow is how long the queue may go without finishing anything, with nothing
// running, before the remaining queued jobs count as parked (offline retry backoff,
// scheduled periodic checks) rather than pending work.
const jobStallWindow = 6 * time.Second

// waitJobsSettled blocks until the job queue is idle: nothing queued or running. Jobs
// that stay queued while the finished count stops moving and nothing runs are parked
// work (the fixture runs in no_upstream mode); they are reported and treated as settled.
// A queue that is still busy at maxWait is an error. label names the wait in the log.
func waitJobsSettled(ctx context.Context, dc *daemon.Client, owner daemon.Caller, maxWait time.Duration, label string) error {
	start := time.Now()
	deadline := start.Add(maxWait)
	lastFinished := -1
	lastMove := start
	for {
		raw, err := invokeDaemonJSON(ctx, dc, owner, "job.list", map[string]any{"page": map[string]any{"limit": 1}})
		if err != nil {
			return fmt.Errorf("job.list while waiting for %s jobs: %w", label, err)
		}
		var out struct {
			Stats struct {
				Queued   int `json:"queued"`
				Running  int `json:"running"`
				Done     int `json:"done"`
				Failed   int `json:"failed"`
				Skipped  int `json:"skipped"`
				Canceled int `json:"canceled"`
			} `json:"stats"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return fmt.Errorf("decode job.list stats: %w", err)
		}
		st := out.Stats
		if st.Queued+st.Running == 0 {
			fmt.Fprintf(os.Stderr, "ui-lint: %s jobs settled in %s (%d done, %d failed, %d skipped)\n",
				label, time.Since(start).Round(100*time.Millisecond), st.Done, st.Failed, st.Skipped)
			return nil
		}
		finished := st.Done + st.Failed + st.Skipped + st.Canceled
		if finished != lastFinished || st.Running > 0 {
			lastFinished = finished
			lastMove = time.Now()
		}
		if st.Running == 0 {
			// A queued job that already ran (attempts > 0) is waiting out a retry backoff:
			// when every queued job is like that nothing more will happen soon.
			retrying, err := allQueuedRetrying(ctx, dc, owner)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			if retrying || time.Since(lastMove) > jobStallWindow {
				fmt.Fprintf(os.Stderr, "ui-lint: %s jobs parked after %s: %d queued, %d done, %d failed (retry backoff or periodic maintenance, parked=%t)\n",
					label, time.Since(start).Round(100*time.Millisecond), st.Queued, st.Done, st.Failed, retrying)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s jobs still busy after %s: %d queued, %d running", label, maxWait, st.Queued, st.Running)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
}

// periodicJobKinds are scheduler-owned maintenance jobs that sit in the queue between
// their periodic runs (and stay offline-gated in the fixture); they are never pending
// pipeline work.
var periodicJobKinds = map[string]bool{
	"retraction_check": true,
	"preprint_recheck": true,
	"trash_purge":      true,
}

// allQueuedRetrying reports whether every queued job is parked: already attempted (in
// retry backoff) or a periodic maintenance job, rather than waiting for its first run.
func allQueuedRetrying(ctx context.Context, dc *daemon.Client, owner daemon.Caller) (bool, error) {
	raw, err := invokeDaemonJSON(ctx, dc, owner, "job.list", map[string]any{
		"statuses": []string{"queued"},
		"page":     map[string]any{"limit": 100},
	})
	if err != nil {
		return false, fmt.Errorf("job.list queued: %w", err)
	}
	var out struct {
		Data       []queuedJob `json:"data"`
		NextCursor string      `json:"nextCursor"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return false, fmt.Errorf("decode queued jobs: %w", err)
	}
	return out.NextCursor == "" && queuedJobsParked(out.Data), nil
}

// queuedJob is the part of a job.list item the settle check reads.
type queuedJob struct {
	Kind     string `json:"kind"`
	Attempts int    `json:"attempts"`
}

// queuedJobsParked is true for a non-empty queue where every job is parked.
func queuedJobsParked(jobs []queuedJob) bool {
	if len(jobs) == 0 {
		return false
	}
	for _, j := range jobs {
		if j.Attempts == 0 && !periodicJobKinds[j.Kind] {
			return false
		}
	}
	return true
}

func reserveLoopbackAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr, nil
}

func generateSelfSignedCert(certPath, keyPath string) error {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return err
	}
	return os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
}
