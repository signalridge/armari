// Package mcptest provides test-only helpers for inspecting MCP tool call
// results and structured Armari errors across integration test suites.
package mcptest

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/platform/errs"
)

// ExtractResultJSON extracts the JSON payload from an MCP CallToolResult,
// preferring StructuredContent and falling back to the first TextContent block.
func ExtractResultJSON(res *mcp.CallToolResult) ([]byte, bool) {
	if res == nil {
		return nil, false
	}
	if res.StructuredContent != nil {
		if raw, ok := res.StructuredContent.(json.RawMessage); ok && len(raw) > 0 {
			return raw, true
		}
		if b, err := json.Marshal(res.StructuredContent); err == nil && len(b) > 0 && string(b) != "null" {
			return b, true
		}
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if trimmed := strings.TrimSpace(tc.Text); trimmed != "" {
				return []byte(trimmed), true
			}
		}
	}
	return nil, false
}

// ExtractError decodes a structured *errs.Error from an MCP tool CallToolResult
// or JSON-RPC protocol error returned by an mcp.ClientSession.CallTool call.
func ExtractError(res *mcp.CallToolResult, callErr error) (*errs.Error, bool) {
	if callErr != nil {
		var wireErr *jsonrpc.Error
		if errors.As(callErr, &wireErr) && len(wireErr.Data) > 0 {
			var e errs.Error
			if json.Unmarshal(wireErr.Data, &e) == nil && e.Code != "" {
				return &e, true
			}
		}
		if e, ok := errs.As(callErr); ok {
			return e, true
		}
		return errs.FromError(callErr), true
	}
	if res != nil && res.IsError {
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				var e errs.Error
				if json.Unmarshal([]byte(tc.Text), &e) == nil && e.Code != "" {
					return &e, true
				}
				return errs.New(errs.CodeInternal, tc.Text), true
			}
		}
		return errs.New(errs.CodeInternal, "MCP tool returned error without content"), true
	}
	return nil, false
}
