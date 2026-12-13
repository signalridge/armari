package wire

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/secret"
)

// SecretServiceName is the shared service identifier used in the OS credential store.
const SecretServiceName = "com.signalridge.armari"

func (c *Container) resolveServiceSecret(ctx context.Context, ref config.SecretRef, defaultSlot string) (string, error) {
	return c.resolveServiceSecretWithFallback(ctx, ref, defaultSlot, "")
}

func (c *Container) resolveServiceSecretWithFallback(ctx context.Context, ref config.SecretRef, defaultSlot, fallbackSlot string) (string, error) {
	if c == nil || c.Secrets == nil {
		return "", secret.ErrNotFound
	}
	if !ref.IsZero() {
		return config.ResolveSecret(ctx, config.NewSecretStoreResolver(c.Secrets), ref)
	}
	val, err := c.Secrets.Get(ctx, defaultSlot)
	if err == nil && strings.TrimSpace(val) != "" {
		return val, nil
	}
	if fallbackSlot != "" && fallbackSlot != defaultSlot && (errors.Is(err, secret.ErrNotFound) || strings.TrimSpace(val) == "") {
		if fbVal, fbErr := c.Secrets.Get(ctx, fallbackSlot); fbErr == nil && strings.TrimSpace(fbVal) != "" {
			return fbVal, nil
		}
	}
	return val, err
}

func (c *Container) llmSecretProvider(ref config.SecretRef, defaultSlot, fallbackSlot string, required bool) llm.SecretProvider {
	return llm.SecretFunc(func(ctx context.Context, _ string) (string, error) {
		val, err := c.resolveServiceSecretWithFallback(ctx, ref, defaultSlot, fallbackSlot)
		if err != nil {
			if errors.Is(err, secret.ErrNotFound) {
				if !required {
					return "", nil
				}
				return "", fmt.Errorf("%w: %s", llm.ErrMissingAPIKey, defaultSlot)
			}
			return "", err
		}
		if strings.TrimSpace(val) == "" {
			if !required {
				return "", nil
			}
			return "", fmt.Errorf("%w: %s", llm.ErrMissingAPIKey, defaultSlot)
		}
		return val, nil
	})
}

type containerSyncSecrets struct {
	store *secret.Store
}

func (s containerSyncSecrets) Get(key string) (string, error) {
	if s.store == nil {
		return "", secret.ErrUnavailable
	}
	return s.store.Get(context.Background(), key)
}

func (s containerSyncSecrets) Set(key, value string) error {
	if s.store == nil {
		return secret.ErrUnavailable
	}
	return s.store.Set(context.Background(), key, value)
}

func (s containerSyncSecrets) Delete(key string) error {
	if s.store == nil {
		return secret.ErrUnavailable
	}
	return s.store.Delete(context.Background(), key)
}

func (c *Container) syncSecretStore() containerSyncSecrets {
	return containerSyncSecrets{store: c.Secrets}
}

func (c *Container) hasSecretSlot(ctx context.Context, slot string) bool {
	if c == nil || c.Secrets == nil {
		return false
	}
	st, err := c.Secrets.Status(ctx, slot)
	if err != nil {
		return false
	}
	return st.Status == secret.StatusConfigured
}
