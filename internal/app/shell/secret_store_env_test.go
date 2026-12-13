package shell

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/secret"
)

func TestOpenDesktopSecretStoreMemoryOverride(t *testing.T) {
	t.Setenv(secret.EnvSecretStore, "memory")
	s, err := openDesktopSecretStore(config.SecretsSettings{}, 0)
	if err != nil {
		t.Fatalf("openDesktopSecretStore: %v", err)
	}
	if s.BackendName() != "memory" {
		t.Fatalf("BackendName = %q, want memory", s.BackendName())
	}
	ctx := context.Background()
	if err := s.Set(ctx, secret.SlotLLMAPIKey, "secret-value"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v, err := s.Get(ctx, secret.SlotLLMAPIKey); err != nil || v != "secret-value" {
		t.Fatalf("Get: %q %v", v, err)
	}
}
