package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestE06_ApplyRejectsInvalidServicesBeforeWriting is a regression test for
// step-0 defect E-06 (docs/m0/2026-12-05-e2e-main.md): saving external services
// with invalid values (syntax or domain/model constraints via Options.Validator)
// must fail BEFORE touching config.toml, even when mixed with valid keys.
func TestE06_ApplyRejectsInvalidServicesBeforeWriting(t *testing.T) {
	errModelDim := errors.New("embed: dim 2048 exceeds native_dim 1024")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m, err := Open(Options{
		ConfigPath: cfgPath,
		Validator: func(c Config) error {
			if c.Services.Embedding.Provider == "openai-compatible" &&
				c.Services.Embedding.Model == "bge-m3" &&
				c.Services.Embedding.Dim > 1024 {
				return fmt.Errorf("%w: %s", ErrInvalidValue, errModelDim)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	seedRes, err := m.Apply(t.Context(), map[string]any{
		"ui.theme":            "light",
		"services.grobid.url": "http://127.0.0.1:8070",
	}, m.Snapshot().Revision)
	if err != nil {
		t.Fatalf("seed Apply: %v", err)
	}
	beforeBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		changes map[string]any
	}{
		{
			name: "grobid bad:address mixed with valid ui.theme",
			changes: map[string]any{
				"ui.theme":                "dark",
				"services.grobid.enabled": true,
				"services.grobid.url":     "bad:address",
			},
		},
		{
			name: "grobid bad:address even while disabled",
			changes: map[string]any{
				"services.grobid.url": "bad:address",
			},
		},
		{
			name: "grobid enabled with empty url",
			changes: map[string]any{
				"services.grobid.enabled": true,
				"services.grobid.url":     "",
			},
		},
		{
			name: "docling ftp scheme",
			changes: map[string]any{
				"services.docling.enabled": true,
				"services.docling.url":     "ftp://127.0.0.1:5001",
			},
		},
		{
			name: "mineru invalid port",
			changes: map[string]any{
				"services.mineru.enabled": true,
				"services.mineru.url":     "http://127.0.0.1:99999",
			},
		},
		{
			name: "embedding ollama with bad url",
			changes: map[string]any{
				"services.embedding.provider": "ollama",
				"services.embedding.url":      "not a url",
			},
		},
		{
			name: "embedding negative dim",
			changes: map[string]any{
				"services.embedding.dim": -10,
			},
		},
		{
			name: "embedding model dim constraint rejected by Validator hook before writing",
			changes: map[string]any{
				"ui.theme":                    "dark",
				"services.embedding.provider": "openai-compatible",
				"services.embedding.model":    "bge-m3",
				"services.embedding.dim":      2048,
			},
		},
		{
			name: "llm openai-compatible empty url",
			changes: map[string]any{
				"services.llm.provider": "openai-compatible",
				"services.llm.url":      "",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Apply(t.Context(), tc.changes, seedRes.Revision); !errors.Is(err, ErrInvalidValue) {
				t.Fatalf("Apply(%s) err = %v, want ErrInvalidValue", tc.name, err)
			}

			afterBytes, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterBytes) != string(beforeBytes) {
				t.Fatalf("config.toml was modified on rejected Apply:\ngot:\n%s\nwant:\n%s", string(afterBytes), string(beforeBytes))
			}
			snap := m.Snapshot()
			if snap.Revision != seedRes.Revision {
				t.Fatalf("revision changed on rejected Apply: got %q, want %q", snap.Revision, seedRes.Revision)
			}
			if snap.Config.UI.Theme != "light" || snap.Config.Services.GROBID.URL != "http://127.0.0.1:8070" || snap.Config.Services.GROBID.Enabled {
				t.Fatalf("in-memory snapshot mutated on rejected Apply: %+v", snap.Config)
			}
		})
	}
}
