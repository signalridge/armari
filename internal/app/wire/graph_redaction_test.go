package wire

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/device"
)

func TestGraphAuthorizer_StripsQuerySecretsFromApprovalErrorAndSkipReason(t *testing.T) {
	ctx := context.Background()
	devStore, err := device.Open(ctx, t.TempDir(), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	lib, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Test Lib",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: t.TempDir(),
		NetworkMode:   device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	c := &Container{
		LibraryID: lib.ID,
		Device:    devStore,
		Privacy:   privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
	}
	auth := &graphOutboundAuthorizer{c: c}

	const secretKey = "oa-skip-reason-secret-777"
	err = auth.Authorize(ctx, graph.AuthRequest{
		LibraryID: lib.ID,
		Provider:  graph.ProviderOpenAlex,
		TargetURL: "https://api.openalex.org/works/https%3A%2F%2Fdoi.org%2F10.1000%2Fx?api_key=" + secretKey + "&mailto=user%40example.com",
	})
	if err == nil {
		t.Fatal("expected ErrApprovalRequired when graph outbound is not approved")
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "api_key=") {
		t.Fatalf("Authorize error leaked api_key: %v", err)
	}
	skipErr := classifyGraphExpandErr(err)
	if strings.Contains(skipErr.Error(), secretKey) || strings.Contains(skipErr.Error(), "api_key=") {
		t.Fatalf("classifyGraphExpandErr (skip_reason) leaked api_key: %v", skipErr)
	}
}
