package parity_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/cli"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

func TestPaperRender_MCPHTTPCLIBinaryParityAndSecurity(t *testing.T) {
	h := newParityHarness(t, nil)
	ctx := context.Background()

	// Seed a real PDF managed attachment + a linked real PDF attachment on a fresh paper.
	seedCaller := localOwnerProfile()
	seedCaller.Transport = op.TransportDesktop

	var renderPaper ops.PaperGetOut
	{
		raw, _ := op.Marshal(ops.PaperCreateIn{Title: "Binary Parity Render Target"})
		res, err := h.reg.Invoke(ctx, seedCaller, "paper.create", raw)
		if err != nil {
			t.Fatalf("paper.create: %v", err)
		}
		_ = json.Unmarshal(res.JSON, &renderPaper)
	}
	var managedPDF, linkedPDF ops.AttachmentDetailView
	{
		raw, _ := op.Marshal(ops.AttachmentImportIn{
			Selector: op.Selector{ID: renderPaper.ID},
			Path:     filepath.Join(h.importDir, "real_sample.pdf"),
			Role:     "main",
			LinkMode: "managed",
		})
		res, err := h.reg.Invoke(ctx, seedCaller, "attachment.import", raw)
		if err != nil {
			t.Fatalf("import managed real_sample.pdf: %v", err)
		}
		_ = json.Unmarshal(res.JSON, &managedPDF)
	}
	{
		raw, _ := op.Marshal(ops.AttachmentImportIn{
			Selector: op.Selector{ID: renderPaper.ID},
			Path:     filepath.Join(h.importDir, "real_sample.pdf"),
			Role:     "supplement",
			LinkMode: "linked",
		})
		res, err := h.reg.Invoke(ctx, seedCaller, "attachment.import", raw)
		if err != nil {
			t.Fatalf("import linked real_sample.pdf: %v", err)
		}
		_ = json.Unmarshal(res.JSON, &linkedPDF)
	}

	inputObj := ops.PaperRenderIn{
		Paper:        op.Selector{ID: renderPaper.ID},
		AttachmentID: managedPDF.ID,
		Page:         1,
		MaxEdge:      600,
		Crop:         &ops.RenderCropIn{X1: 36, Y1: 36, X2: 336, Y2: 186},
	}
	inputBytes, _ := op.Marshal(inputObj)
	inputJSON := string(inputBytes)

	// 1. Desktop surface is disabled (CodePolicyDenied).
	h.setProfile(localOwnerProfile())
	deskOut := h.invokeDesktop(ctx, "paper.render", inputJSON)
	if deskOut.ok || deskOut.errCode != errs.CodePolicyDenied {
		t.Fatalf("Desktop paper.render expected policyDenied, got ok=%v err=%s", deskOut.ok, deskOut.errCode)
	}

	// 2. HTTP default returns image/png + X-Armari-Meta-Json; Accept: application/json returns JSON+dataBase64.
	reqPNG, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.http.URL+"/api/v1/ops/paper.render", strings.NewReader(inputJSON))
	reqPNG.Header.Set("Authorization", "Bearer parity-token")
	reqPNG.Header.Set("Content-Type", "application/json")
	respPNG, err := http.DefaultClient.Do(reqPNG)
	if err != nil {
		t.Fatalf("HTTP PNG request: %v", err)
	}
	var httpPNGBuf bytes.Buffer
	_, _ = httpPNGBuf.ReadFrom(respPNG.Body)
	_ = respPNG.Body.Close()
	if respPNG.StatusCode != http.StatusOK || respPNG.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("HTTP PNG status=%d ct=%q", respPNG.StatusCode, respPNG.Header.Get("Content-Type"))
	}
	httpPNGBytes := httpPNGBuf.Bytes()
	metaRaw, err := base64.StdEncoding.DecodeString(respPNG.Header.Get("X-Armari-Meta-Json"))
	if err != nil {
		t.Fatalf("decode X-Armari-Meta-Json: %v", err)
	}
	var httpMeta ops.PaperRenderOut
	if err := json.Unmarshal(metaRaw, &httpMeta); err != nil {
		t.Fatalf("unmarshal HTTP meta: %v", err)
	}
	decodedHTTPImg, err := png.Decode(bytes.NewReader(httpPNGBytes))
	if err != nil {
		t.Fatalf("decode HTTP PNG: %v", err)
	}
	if decodedHTTPImg.Bounds().Dx() != httpMeta.Width || decodedHTTPImg.Bounds().Dy() != httpMeta.Height {
		t.Fatalf("HTTP PNG bounds %dx%d != meta %dx%d", decodedHTTPImg.Bounds().Dx(), decodedHTTPImg.Bounds().Dy(), httpMeta.Width, httpMeta.Height)
	}

	reqJSON, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.http.URL+"/api/v1/ops/paper.render", strings.NewReader(inputJSON))
	reqJSON.Header.Set("Authorization", "Bearer parity-token")
	reqJSON.Header.Set("Content-Type", "application/json")
	reqJSON.Header.Set("Accept", "application/json, */*;q=0.1")
	respJSON, err := http.DefaultClient.Do(reqJSON)
	if err != nil {
		t.Fatalf("HTTP JSON request: %v", err)
	}
	var httpJSONBody struct {
		ops.PaperRenderOut
		DataBase64 string `json:"dataBase64"`
	}
	if err := json.NewDecoder(respJSON.Body).Decode(&httpJSONBody); err != nil {
		_ = respJSON.Body.Close()
		t.Fatalf("decode HTTP JSON+base64: %v", err)
	}
	_ = respJSON.Body.Close()
	if respJSON.StatusCode != http.StatusOK || !strings.HasPrefix(respJSON.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("HTTP JSON (with */*;q=0.1) status=%d ct=%q", respJSON.StatusCode, respJSON.Header.Get("Content-Type"))
	}
	decodedB64, err := base64.StdEncoding.DecodeString(httpJSONBody.DataBase64)
	if err != nil || !bytes.Equal(decodedB64, httpPNGBytes) {
		t.Fatalf("HTTP JSON dataBase64 does not match raw PNG bytes (err=%v, len=%d vs %d)", err, len(decodedB64), len(httpPNGBytes))
	}

	// Higher-q image/png still wins over lower-q application/json.
	reqPreferPNG, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.http.URL+"/api/v1/ops/paper.render", strings.NewReader(inputJSON))
	reqPreferPNG.Header.Set("Authorization", "Bearer parity-token")
	reqPreferPNG.Header.Set("Content-Type", "application/json")
	reqPreferPNG.Header.Set("Accept", "application/json;q=0.5, image/png;q=0.9")
	respPreferPNG, err := http.DefaultClient.Do(reqPreferPNG)
	if err != nil {
		t.Fatalf("HTTP prefer-PNG request: %v", err)
	}
	_, _ = io.Copy(io.Discard, respPreferPNG.Body)
	_ = respPreferPNG.Body.Close()
	if respPreferPNG.StatusCode != http.StatusOK || respPreferPNG.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("HTTP prefer-PNG expected image/png, got status=%d ct=%q", respPreferPNG.StatusCode, respPreferPNG.Header.Get("Content-Type"))
	}

	// 3. CLI --out (with surrounding whitespace) writes identical PNG bytes to trimmed path
	//    and emits matching metadata JSON on stdout; human mode without --out omits base64 dump.
	outPNGPath := filepath.Join(t.TempDir(), "page1-crop.png")
	var cliStdout, cliStderr bytes.Buffer
	exitCode := cli.Run(ctx, cli.Options{
		Registry: h.reg,
		Stdout:   &cliStdout,
		Stderr:   &cliStderr,
		Version:  "1.0.0",
	}, []string{"--runtime-dir", h.rtDir, "paper", "render", "--input", inputJSON, "--out", " " + outPNGPath + " ", "--json"})
	if exitCode != 0 {
		t.Fatalf("CLI paper render --out exit=%d stderr=%s", exitCode, cliStderr.String())
	}
	cliPNGBytes, err := os.ReadFile(outPNGPath)
	if err != nil {
		t.Fatalf("read CLI --out PNG: %v", err)
	}
	if !bytes.Equal(cliPNGBytes, httpPNGBytes) {
		t.Fatalf("CLI --out PNG bytes differ from HTTP PNG bytes (%d vs %d)", len(cliPNGBytes), len(httpPNGBytes))
	}
	if canonicalJSON(t, cliStdout.Bytes()) != canonicalJSON(t, metaRaw) {
		t.Fatalf("CLI metadata JSON mismatch:\nCLI:  %s\nHTTP: %s", cliStdout.String(), string(metaRaw))
	}

	var cliHumanOut, cliHumanErr bytes.Buffer
	exitHuman := cli.Run(ctx, cli.Options{
		Registry: h.reg,
		Stdout:   &cliHumanOut,
		Stderr:   &cliHumanErr,
		Version:  "1.0.0",
	}, []string{"--runtime-dir", h.rtDir, "paper", "render", "--input", inputJSON})
	if exitHuman != 0 {
		t.Fatalf("CLI paper render human mode exit=%d stderr=%s", exitHuman, cliHumanErr.String())
	}
	if strings.Contains(cliHumanOut.String(), "dataBase64:") || strings.Contains(cliHumanOut.String(), "iVBORw0KGgo") {
		t.Fatalf("CLI human mode without --out must not dump raw PNG base64: %s", cliHumanOut.String())
	}
	if !strings.Contains(cliHumanOut.String(), "bytes:") || !strings.Contains(cliHumanOut.String(), "--out") {
		t.Fatalf("CLI human mode expected bytes summary and --out hint, got: %s", cliHumanOut.String())
	}

	// 4. MCP stdio (via daemon UDS) advertises NO OutputSchema for render_paper_page,
	//    returns ImageContent + compact metadata TextContent matching HTTP & CLI, and skips budget retries.
	dClient, err := daemon.EnsureRunning(ctx, daemon.ClientOptions{
		RuntimeDir: h.rtDir,
		Version:    "1.0.0",
	})
	if err != nil {
		t.Fatalf("daemon.EnsureRunning: %v", err)
	}
	defer dClient.Close()

	var invokeCalls atomic.Int32
	countingInvoker := mcpserver.OpInvokerFunc(func(callCtx context.Context, caller op.Caller, name string, raw []byte) (op.InvokeResult, error) {
		invokeCalls.Add(1)
		return mcpserver.DaemonInvoker{Client: dClient}.Invoke(callCtx, caller, name, raw)
	})
	rs, err := mcpserver.NewRegistryServer(h.reg, countingInvoker, mcpserver.RegistryConfig{
		Tools: map[string]bool{"render_paper_page": true},
		DefaultCaller: func(_ context.Context) op.Caller {
			return h.profileFor(op.TransportMCPStdio)
		},
	})
	if err != nil {
		t.Fatalf("NewRegistryServer: %v", err)
	}
	srvT, cliT := mcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() { srvErrCh <- rs.MCP().Run(ctx, srvT) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "render-parity-mcp", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatalf("mcp Connect: %v", err)
	}
	defer func() {
		_ = sess.Close()
		<-srvErrCh
	}()

	toolsList, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundRenderTool := false
	for _, tl := range toolsList.Tools {
		if tl.Name == "render_paper_page" {
			foundRenderTool = true
			if tl.OutputSchema != nil {
				t.Fatalf("render_paper_page must omit OutputSchema for ImageContent binary bypass, got %+v", tl.OutputSchema)
			}
		}
	}
	if !foundRenderTool {
		t.Fatalf("render_paper_page missing from MCP tools/list")
	}

	var argsMap map[string]any
	_ = json.Unmarshal(inputBytes, &argsMap)
	mcpRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "render_paper_page",
		Arguments: argsMap,
	})
	if err != nil || mcpRes.IsError {
		t.Fatalf("MCP render_paper_page failed: err=%v res=%+v", err, mcpRes)
	}
	if invokeCalls.Load() != 1 {
		t.Fatalf("MCP render_paper_page invoked op %d times, want 1 (must skip budget retry loop)", invokeCalls.Load())
	}
	var mcpImg *mcp.ImageContent
	var mcpTxt *mcp.TextContent
	for _, c := range mcpRes.Content {
		switch tv := c.(type) {
		case *mcp.ImageContent:
			mcpImg = tv
		case *mcp.TextContent:
			mcpTxt = tv
		}
	}
	if mcpImg == nil || mcpTxt == nil {
		t.Fatalf("MCP render_paper_page expected both ImageContent and TextContent, got %+v", mcpRes.Content)
	}
	if mcpImg.MIMEType != "image/png" || !bytes.Equal(mcpImg.Data, httpPNGBytes) {
		t.Fatalf("MCP ImageContent PNG differs from HTTP/CLI PNG (mime=%q, len=%d vs %d)", mcpImg.MIMEType, len(mcpImg.Data), len(httpPNGBytes))
	}
	if canonicalJSON(t, []byte(mcpTxt.Text)) != canonicalJSON(t, metaRaw) {
		t.Fatalf("MCP TextContent metadata mismatch:\nMCP:  %s\nHTTP: %s", mcpTxt.Text, string(metaRaw))
	}

	// 5. Remote caller requesting a linked attachment gets HTTP 409 Conflict across HTTP and remote MCP.
	remoteContent := remoteReadProfile()
	remoteContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	h.setProfile(remoteContent)
	linkedInput, _ := op.Marshal(ops.PaperRenderIn{
		Paper:        op.Selector{ID: renderPaper.ID},
		AttachmentID: linkedPDF.ID,
		Page:         1,
		MaxEdge:      1568,
	})
	httpLinked := h.invokeHTTP(ctx, "paper.render", string(linkedInput))
	if httpLinked.ok || httpLinked.httpCode != http.StatusConflict || httpLinked.errCode != errs.CodeConflict {
		t.Fatalf("remote HTTP linked paper.render expected 409 conflict, got %+v", httpLinked)
	}
	renderEntry, _ := h.reg.Get("paper.render")
	mcpLinked := h.invokeMCP(ctx, renderEntry, string(linkedInput))
	if mcpLinked.ok || mcpLinked.errCode != errs.CodeConflict {
		t.Fatalf("remote MCP linked paper.render expected conflict, got %+v", mcpLinked)
	}
}
