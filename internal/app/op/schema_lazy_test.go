package op

import (
	"context"
	"sync"
	"testing"
)

// TestOperationSchemasAreDerivedLazilyAndShared checks that the schemas are
// not kept by Register, that concurrent first use yields one shared schema,
// and that SetOutputSchemaForTest(nil) makes the operation text-only.
func TestOperationSchemasAreDerivedLazilyAndShared(t *testing.T) {
	r := NewRegistry()
	if err := Register(r, Spec{
		Name:     "paper.get",
		Surfaces: allOnSurfaces(),
		MCPTool:  "get_paper",
		Effect:   EffectRead,
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	entry, _ := r.Get("paper.get")
	if entry.inSchema != nil || entry.outSchema != nil {
		t.Fatal("Register must not retain derived schemas")
	}

	var wg sync.WaitGroup
	ins := make([]any, 8)
	for i := range ins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ins[i] = entry.InputSchema()
		}()
	}
	wg.Wait()
	for i := range ins {
		if ins[i] == nil || ins[i] != ins[0] {
			t.Fatalf("InputSchema call %d returned a different or nil schema", i)
		}
	}
	if entry.OutputSchema() == nil {
		t.Fatal("expected a derived output schema")
	}
	entry.SetOutputSchemaForTest(nil)
	if entry.OutputSchema() != nil {
		t.Fatal("SetOutputSchemaForTest(nil) must leave the operation text-only")
	}
}
