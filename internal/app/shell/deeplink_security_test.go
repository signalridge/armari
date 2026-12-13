package shell

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// M2: Failed deep link handling must never log the paper quote or its percent-encoded form.
func TestM2OpenDeepLinkLogRedactsQuote(t *testing.T) {
	var buf bytes.Buffer
	origWriter := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origWriter)

	rawURL := "armari://open?attachment_id=missing-att-123&page=4&quote=Top+Secret+Paper+Quote+XYZ"
	openDeepLink(context.Background(), func(context.Context, string) error {
		return errors.New("attachment not found")
	}, rawURL)

	logged := buf.String()
	for _, forbidden := range []string{"Top Secret", "Top+Secret", "Paper+Quote", "Quote+XYZ", "quote="} {
		if strings.Contains(logged, forbidden) {
			t.Fatalf("deep link failure log leaked %q: %s", forbidden, logged)
		}
	}
	if !strings.Contains(logged, "missing-att-123") {
		t.Fatalf("deep link failure log should still identify target attachment ID: %s", logged)
	}
}

// M3: file:// URIs with a non-local hostname must be rejected by resolveExistingPath
// and ShouldLaunchDesktop.
func TestM3FileURIRemoteHostRejected(t *testing.T) {
	dir := t.TempDir()
	pdf := filepath.Join(dir, "sample.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Plain path, empty-authority file://, and file://localhost are valid.
	if got, ok := resolveExistingPath(pdf, ""); !ok || got != pdf {
		t.Fatalf("plain path failed: got=%q ok=%v", got, ok)
	}
	if got, ok := resolveExistingPath("file://"+filepath.ToSlash(pdf), ""); !ok || got != pdf {
		t.Fatalf("file:///path failed: got=%q ok=%v", got, ok)
	}
	if got, ok := resolveExistingPath("file://localhost"+filepath.ToSlash(pdf), ""); !ok || got != pdf {
		t.Fatalf("file://localhost/path failed: got=%q ok=%v", got, ok)
	}

	// Remote hostnames must be rejected even if the same path exists locally.
	for _, remoteURI := range []string{
		"file://fileserver.example" + filepath.ToSlash(pdf),
		"file://192.168.1.50" + filepath.ToSlash(pdf),
		"file://other-host/etc/passwd",
	} {
		if got, ok := resolveExistingPath(remoteURI, ""); ok {
			t.Fatalf("resolveExistingPath(%q) = (%q, true), want rejected (false)", remoteURI, got)
		}
		if ShouldLaunchDesktop([]string{remoteURI}) {
			t.Fatalf("ShouldLaunchDesktop(%q) = true, want false", remoteURI)
		}
	}
}
