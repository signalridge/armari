//go:build ollama

package embed

import (
	"context"
	"math"
	"testing"
	"time"
)

// TestOllamaIntegration runs against a local Ollama daemon at 127.0.0.1:11434
// when invoked with -tags ollama.
func TestOllamaIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	emb, err := NewRemote(RemoteConfig{
		Provider: "ollama",
		Model:    ModelConfig{Name: DefaultModelName},
	})
	if err != nil {
		t.Fatalf("NewOllama: %v", err)
	}

	docs, err := emb.EmbedDocuments(ctx, []string{
		"Reciprocal rank fusion combines lexical BM25 and dense vector rankings.",
		"Sourdough bread fermentation depends on wild yeast and lactic acid bacteria.",
	})
	if err != nil {
		t.Fatalf("EmbedDocuments: %v", err)
	}
	query, err := emb.EmbedQuery(ctx, "hybrid search fusion ranking")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}

	simRelevant := dotFloat32(query, docs[0])
	simUnrelated := dotFloat32(query, docs[1])
	if simRelevant <= simUnrelated {
		t.Fatalf("expected relevant doc similarity (%v) > unrelated (%v)", simRelevant, simUnrelated)
	}
	if math.Abs(float64(dotFloat32(query, query))-1.0) > 1e-4 {
		t.Fatalf("query vector is not unit normalized")
	}
}

func dotFloat32(a, b []float32) float32 {
	var sum float32
	for i := range a {
		sum += a[i] * b[i]
	}
	return sum
}
