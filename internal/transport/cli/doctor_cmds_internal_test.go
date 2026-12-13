package cli

import (
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

func TestDoctorMCPToolDefaultsClassifyReadOnlyAsEnabled(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	got := mcpToolDefaultsFromRegistry(reg)
	want := mcpserver.MCPToolDefaults(reg)

	if len(got) != len(want) {
		t.Fatalf("mcpToolDefaultsFromRegistry len = %d, want %d", len(got), len(want))
	}
	for tool, wantVal := range want {
		gotVal, ok := got[tool]
		if !ok {
			t.Fatalf("missing tool %q in mcpToolDefaultsFromRegistry", tool)
		}
		if gotVal != wantVal {
			t.Fatalf("tool %q default = %v, want %v", tool, gotVal, wantVal)
		}
	}

	if !got["search_papers"] || !got["get_paper"] {
		t.Fatalf("expected read tools default true, got search_papers=%v get_paper=%v", got["search_papers"], got["get_paper"])
	}
	for _, nonRead := range []string{"import_file", "create_note", "apply_tags", "search_discover", "expand_graph"} {
		if val, ok := got[nonRead]; !ok || val {
			t.Fatalf("expected write/network tool %q default false, got present=%v val=%v", nonRead, ok, val)
		}
	}
}
