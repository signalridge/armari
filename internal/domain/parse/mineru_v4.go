package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MinerU 4.x local support (checked against the opendatalab/MinerU
// mineru-4.4.2 tag). The old `mineru-api` with POST /file_parse is gone. A 4.x
// install has two services:
//
//   - `mineru-kit api-server`: the asynchronous Tasks API (POST /v1/tasks, upload,
//     poll, per-file result URL). It has no synchronous route.
//   - `mineru-kit file-parse-server --api-url <api-server>`: a thin wrapper with
//     POST /v1/file_parse (multipart: file, tier, request_id, wait_timeout, ...)
//     that waits for the task and answers 200 with a ZIP, or 202 with a status
//     body when wait_timeout runs out (then GET /v1/file_parse/{request_id} and
//     /result). The ZIP holds markdown.md, middle_json.json (docvortex.middle),
//     structured_content.json and images/.
//
// armari talks to the wrapper. Which API a configured URL speaks is read from
// its /openapi.json, so servers pinned to mineru<4 keep working unchanged.

type mineruAPIKind int

const (
	mineruAPILegacy  mineruAPIKind = iota + 1 // 2.x / 3.x: POST /file_parse
	mineruAPIV4Sync                           // 4.x file-parse-server: POST /v1/file_parse
	mineruAPIV4Tasks                          // 4.x api-server: /v1/tasks only
)

const (
	// v4WaitSeconds is the wait_timeout sent with a submission: shorter than the
	// HTTP client's own timeout, so a slow parse answers 202 and is followed
	// through its status URL instead of failing the request.
	v4WaitSeconds   = 90
	v4PollInterval  = 2 * time.Second
	v4MaxWait       = 30 * time.Minute
	v4MaxResultZip  = 1 << 30
	v4MaxEntryBytes = 256 << 20
)

// mineruTiers are the 4.x quality tiers; a Backend value naming one is sent as tier.
var mineruTiers = map[string]bool{"flash": true, "basic": true, "standard": true, "advanced": true}

// detectAPIKind reads /openapi.json of the configured server. A server whose
// openapi cannot be read as JSON is treated as an old one (FastAPI always
// serves it; the old code never needed it), a network error is returned.
func (m *MinerUParser) detectAPIKind(ctx context.Context) (mineruAPIKind, error) {
	m.kindMu.Lock()
	defer m.kindMu.Unlock()
	if m.kind != 0 {
		return m.kind, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/openapi.json", nil)
	if err != nil {
		return 0, fmt.Errorf("mineru: build openapi request: %w", err)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("mineru: /openapi.json failed: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	kind := mineruAPILegacy
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var doc struct {
			Paths map[string]json.RawMessage `json:"paths"`
		}
		if json.Unmarshal(body, &doc) == nil {
			_, hasSync := doc.Paths["/v1/file_parse"]
			_, hasLegacy := doc.Paths["/file_parse"]
			_, hasTasks := doc.Paths["/v1/tasks"]
			switch {
			case hasSync:
				kind = mineruAPIV4Sync
			case hasLegacy:
				kind = mineruAPILegacy
			case hasTasks:
				kind = mineruAPIV4Tasks
			}
		}
	}
	m.kind = kind
	return kind, nil
}

func (m *MinerUParser) v4Tier() string {
	if t := strings.ToLower(strings.TrimSpace(m.backend)); mineruTiers[t] {
		return t
	}
	return ""
}

// parseHTTPV4 submits pdfPath to a file-parse-server and returns the
// middle_json.json from the result ZIP. The PDF is submitted once: if the wait
// runs out, the same request_id is followed to its end.
func (m *MinerUParser) parseHTTPV4(ctx context.Context, pdfPath string) ([]byte, error) {
	f, err := os.Open(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("mineru: open pdf %q: %w", pdfPath, err)
	}
	defer f.Close()

	requestID := strings.ReplaceAll(uuid.NewString(), "-", "")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filepath.Base(pdfPath))
	if err != nil {
		return nil, fmt.Errorf("mineru: create multipart file: %w", err)
	}
	if _, err := io.Copy(fw, f); err != nil {
		return nil, fmt.Errorf("mineru: copy pdf: %w", err)
	}
	_ = mw.WriteField("request_id", requestID)
	_ = mw.WriteField("wait_timeout", fmt.Sprint(v4WaitSeconds))
	if tier := m.v4Tier(); tier != "" {
		_ = mw.WriteField("tier", tier)
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("mineru: close multipart body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/v1/file_parse", &body)
	if err != nil {
		return nil, fmt.Errorf("mineru: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mineru: /v1/file_parse failed: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		defer resp.Body.Close()
		return readV4ResultZip(resp.Body)
	case resp.StatusCode == http.StatusAccepted:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return m.followV4(ctx, requestID)
	default:
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		return nil, newHTTPStatusError("mineru", "/v1/file_parse", resp, b)
	}
}

type v4Status struct {
	Status string `json:"status"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// followV4 polls /v1/file_parse/{id} until the task ends, then downloads
// /v1/file_parse/{id}/result. The status_url in the answers is not used: it is
// built from the Host header the wrapper saw and can name a proxy or another
// machine; the configured base URL is the only address armari talks to.
func (m *MinerUParser) followV4(ctx context.Context, requestID string) ([]byte, error) {
	statusURL := m.baseURL + "/v1/file_parse/" + url.PathEscape(requestID)
	interval := m.v4PollInterval
	if interval <= 0 {
		interval = v4PollInterval
	}
	deadline := time.NewTimer(v4MaxWait)
	defer deadline.Stop()
	for {
		st, err := m.getV4Status(ctx, statusURL)
		if err != nil {
			return nil, err
		}
		switch st.Status {
		case "completed":
			return m.getV4Result(ctx, statusURL+"/result")
		case "failed", "canceled", "submission_unknown":
			msg := st.Status
			if st.Error != nil && strings.TrimSpace(st.Error.Message) != "" {
				msg += ": " + strings.TrimSpace(st.Error.Message)
			}
			return nil, fmt.Errorf("mineru: 4.x task did not finish (%s)", msg)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-deadline.C:
			t.Stop()
			return nil, fmt.Errorf("mineru: 4.x task still %q after %s", st.Status, v4MaxWait)
		case <-t.C:
		}
	}
}

func (m *MinerUParser) getV4Status(ctx context.Context, statusURL string) (v4Status, error) {
	var st v4Status
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return st, fmt.Errorf("mineru: build status request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return st, fmt.Errorf("mineru: status request failed: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return st, fmt.Errorf("mineru: read status: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return st, newHTTPStatusError("mineru", "status", resp, b)
	}
	if err := json.Unmarshal(b, &st); err != nil || st.Status == "" {
		return st, errors.New("mineru: unexpected status response from the 4.x server")
	}
	return st, nil
}

func (m *MinerUParser) getV4Result(ctx context.Context, resultURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resultURL, nil)
	if err != nil {
		return nil, fmt.Errorf("mineru: build result request: %w", err)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mineru: result request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBody))
		return nil, newHTTPStatusError("mineru", "result", resp, b)
	}
	return readV4ResultZip(resp.Body)
}

// readV4ResultZip spools the ZIP to a temp file (never to memory whole) and
// reads the middle json from it.
func readV4ResultZip(r io.Reader) ([]byte, error) {
	tmp, err := os.CreateTemp("", "armari-mineru-*.zip")
	if err != nil {
		return nil, fmt.Errorf("mineru: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(r, v4MaxResultZip+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("mineru: read result archive: %w", err)
	}
	if n > v4MaxResultZip {
		return nil, fmt.Errorf("mineru: result archive exceeds %d MB", v4MaxResultZip>>20)
	}
	return extractMinerUCloudLayout(tmp.Name(), v4MaxEntryBytes)
}

// cliIsKit reports whether the configured CLI is mineru-kit (4.x). The old
// `mineru -p -o -b` syntax does not exist there, and 4.x's `mineru` command
// is the document-library CLI, which is not a stateless converter.
func cliIsKit(cliPath string) bool {
	base := strings.ToLower(filepath.Base(cliPath))
	base = strings.TrimSuffix(base, ".exe")
	return base == "mineru-kit"
}

// parseCLIV4 runs `mineru-kit parse <pdf> -o <file> --format middle_json`.
func (m *MinerUParser) parseCLIV4(ctx context.Context, pdfPath string) ([]byte, error) {
	outDir, err := os.MkdirTemp("", "armari-mineru-*")
	if err != nil {
		return nil, fmt.Errorf("mineru: create temp output dir: %w", err)
	}
	defer os.RemoveAll(outDir)
	outFile := filepath.Join(outDir, "middle.json")
	args := []string{"parse", pdfPath, "-o", outFile, "--format", "middle_json"}
	if tier := m.v4Tier(); tier != "" {
		args = append(args, "--tier", tier)
	}
	cmd := exec.CommandContext(ctx, m.cliPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("mineru: cli failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		return nil, fmt.Errorf("mineru: cli produced no middle json: %w", err)
	}
	return data, nil
}
