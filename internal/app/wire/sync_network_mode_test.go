package wire

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/secret"
)

// In no_upstream mode an http(s) sync remote is blocked. The denial used to say
// only "network mode is offline"; it must name the actual mode and the fix.
func TestCheckSyncAllowedNamesNoUpstreamMode(t *testing.T) {
	t.Setenv(config.EnvLibraryDir, "")
	ctx := context.Background()
	root := t.TempDir()
	devStore, err := device.Open(ctx, filepath.Join(root, "device"), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })
	lib, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "mode-lib",
		DBPath:        filepath.Join(root, "data", "armari.db"),
		AttachmentDir: filepath.Join(root, "lib"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       filepath.Join(root, "data"),
		LibraryDir:    filepath.Join(root, "lib"),
		LibraryID:     lib.ID,
		Device:        devStore,
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	err = c.checkSyncAllowed(ctx, "https://dav.example.com/armari")
	if !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("checkSyncAllowed = %v, want a privacy denial", err)
	}
	msg := err.Error()
	for _, want := range []string{"no_upstream", "identifiers_only", "purpose=sync"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not mention %q", msg, want)
		}
	}

	// The sync operations check before the job runs. With no approved sync
	// remote the generic policy answers "request category is disabled"; the op
	// checker must name the mode first.
	u, perr := url.Parse("https://dav.example.com/armari")
	if perr != nil {
		t.Fatal(perr)
	}
	opErr := syncOpPrivacy{c: c, next: c.Privacy}.Check(privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, u)
	if opErr == nil || !strings.Contains(opErr.Error(), "no_upstream") {
		t.Fatalf("op privacy check = %v, want an error naming no_upstream", opErr)
	}
	if bare := c.Privacy.Check(privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, u); bare == nil || strings.Contains(bare.Error(), "no_upstream") {
		t.Fatalf("generic policy check = %v, expected the unhelpful generic denial this test guards against", bare)
	}
	// Metadata enrichment and PDF download go through the same policy: in no_upstream the denial
	// names that mode instead of calling it offline (spec 8.7, first row).
	for _, kind := range []privacy.RequestKind{privacy.KindScrapeIdentifier, privacy.KindFetchPDF} {
		target, _ := url.Parse("https://api.crossref.org/works/10.1000/x")
		denial := c.Privacy.Check(privacy.RequestMeta{Kind: kind, Source: "crossref"}, target)
		if !errors.Is(denial, privacy.ErrNoUpstream) || !strings.Contains(denial.Error(), "network mode is no_upstream") {
			t.Fatalf("%s denial in no_upstream = %v, want one that names no_upstream", kind, denial)
		}
	}
}
