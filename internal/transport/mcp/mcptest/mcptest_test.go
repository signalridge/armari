package mcptest

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/platform/errs"
)

func TestExtractResultJSON(t *testing.T) {
	if b, ok := ExtractResultJSON(nil); ok || b != nil {
		t.Fatalf("ExtractResultJSON(nil) = (%q, %v)", b, ok)
	}

	raw := json.RawMessage(`{"ok":true}`)
	b, ok := ExtractResultJSON(&mcp.CallToolResult{
		StructuredContent: raw,
		Content:           []mcp.Content{&mcp.TextContent{Text: `{"ok":false}`}},
	})
	if !ok || string(b) != `{"ok":true}` {
		t.Fatalf("StructuredContent raw = (%q, %v)", b, ok)
	}

	b, ok = ExtractResultJSON(&mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `  {"fallback":1}  `}},
	})
	if !ok || string(b) != `{"fallback":1}` {
		t.Fatalf("TextContent fallback = (%q, %v)", b, ok)
	}
}

func TestExtractError(t *testing.T) {
	if e, ok := ExtractError(&mcp.CallToolResult{}, nil); ok || e != nil {
		t.Fatalf("ExtractError clean = (%+v, %v)", e, ok)
	}

	payload, _ := errs.New(errs.CodeNotFound, "missing paper").MarshalJSON()
	e, ok := ExtractError(nil, &jsonrpc.Error{Code: -32602, Message: "missing paper", Data: payload})
	if !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("jsonrpc.Error = (%+v, %v)", e, ok)
	}

	toolPayload, _ := errs.New(errs.CodePolicyDenied, "denied").MarshalJSON()
	e, ok = ExtractError(&mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(toolPayload)}},
	}, nil)
	if !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("tool IsError = (%+v, %v)", e, ok)
	}
}
