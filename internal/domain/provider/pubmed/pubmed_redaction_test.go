package pubmed

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestClient_RedactsAPIKeyWhenPrivacyDeniesRequest(t *testing.T) {
	t.Parallel()
	const secretKey = "pm-secret-api-key-12345"

	c := NewClient(ClientConfig{
		APIKey:  secretKey,
		Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
	})
	_, err := c.FetchByPMIDs(context.Background(), privacy.KindScrapeIdentifier, "", false, []string{"35830378"})
	if err == nil {
		t.Fatal("expected offline privacy denial error")
	}
	if !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("err = %v, want errors.Is(err, privacy.ErrDenied)", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("privacy denial error leaked PubMed api_key: %v", err)
	}
}
