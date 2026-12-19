package parity_test

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
	"github.com/signalridge/armari/internal/transport/mcp/mcptest"
)

func (h *parityHarness) invokeMCP(ctx context.Context, entry *op.Operation, inputJSON string) transportOutcome {
	profile := h.profileFor(op.TransportMCPStdio)
	var session *mcp.ClientSession
	var cleanup func()

	if profile.IsRemote() {
		// Remote MCP uses the HTTP MCP handler over network middleware.
		hc := &http.Client{
			Transport: parityRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				r2 := r.Clone(r.Context())
				r2.Header.Set("Authorization", "Bearer parity-token")
				return http.DefaultTransport.RoundTrip(r2)
			}),
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "parity-mcp-http", Version: "1.0.0"}, nil)
		s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   h.http.URL + "/mcp",
			HTTPClient: hc,
		}, nil)
		if err != nil {
			h.t.Fatalf("mcp http Connect: %v", err)
		}
		session = s
		cleanup = func() { _ = s.Close() }
	} else {
		// Local stdio MCP forwards through the resident daemon over UDS (M-H-04).
		dClient, err := daemon.EnsureRunning(ctx, daemon.ClientOptions{
			RuntimeDir: h.rtDir,
			Version:    "1.0.0",
		})
		if err != nil {
			h.t.Fatalf("daemon.EnsureRunning for MCP: %v", err)
		}
		allEnabled := make(map[string]bool)
		for _, e := range h.reg.List() {
			if e.Spec.MCPTool != "" {
				allEnabled[e.Spec.MCPTool] = true
			}
		}
		rs, err := mcpserver.NewRegistryServer(h.reg, mcpserver.DaemonInvoker{Client: dClient}, mcpserver.RegistryConfig{
			Tools: allEnabled,
			DefaultCaller: func(_ context.Context) op.Caller {
				return h.profileFor(op.TransportMCPStdio)
			},
		})
		if err != nil {
			_ = dClient.Close()
			h.t.Fatalf("mcp.NewRegistryServer: %v", err)
		}
		srvT, cliT := mcp.NewInMemoryTransports()
		srvErrCh := make(chan error, 1)
		go func() {
			srvErrCh <- rs.MCP().Run(ctx, srvT)
		}()
		client := mcp.NewClient(&mcp.Implementation{Name: "parity-mcp-stdio", Version: "1.0.0"}, nil)
		s, err := client.Connect(ctx, cliT, nil)
		if err != nil {
			_ = dClient.Close()
			h.t.Fatalf("mcp.Connect: %v", err)
		}
		session = s
		cleanup = func() {
			_ = s.Close()
			<-srvErrCh
			_ = dClient.Close()
		}
	}
	defer cleanup()

	var argsMap map[string]any
	if err := json.Unmarshal([]byte(inputJSON), &argsMap); err != nil {
		argsMap = map[string]any{}
	}
	res, callErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      entry.Spec.MCPTool,
		Arguments: argsMap,
	})
	if e, hasErr := mcptest.ExtractError(res, callErr); hasErr {
		return transportOutcome{
			surface: "mcp",
			errCode: e.Code,
		}
	}
	var imgContent *mcp.ImageContent
	if res != nil {
		for _, c := range res.Content {
			if ic, ok := c.(*mcp.ImageContent); ok && len(ic.Data) > 0 {
				imgContent = ic
				break
			}
		}
	}
	rawJSON, ok := mcptest.ExtractResultJSON(res)
	if imgContent != nil {
		bodyJSON := "{}"
		if ok {
			bodyJSON = canonicalJSON(h.t, rawJSON)
		}
		return transportOutcome{
			surface:    "mcp",
			ok:         true,
			bodyJSON:   bodyJSON,
			binaryMIME: imgContent.MIMEType,
			binaryData: append([]byte(nil), imgContent.Data...),
		}
	}
	if !ok {
		return transportOutcome{surface: "mcp", ok: true, bodyJSON: "{}"}
	}
	return transportOutcome{
		surface:  "mcp",
		ok:       true,
		bodyJSON: canonicalJSON(h.t, rawJSON),
	}
}
