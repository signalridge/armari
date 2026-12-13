package webdav

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http/httptest"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// A never-trusted server certificate must surface as a typed
// *tls.CertificateVerificationError from the very first Sync, so the scheduler
// classifies it as permanent instead of retrying it as a transient failure.
func TestSyncUntrustedCertificateIsTypedOnEveryRun(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewTLSServer(synctest.NewFakeWebDAVServer("u", "a-long-app-password"))
	defer srv.Close()
	dev := newTestDevice(t, "tls-untrusted")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "a-long-app-password")
	if err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		_, err := dev.Engine.Sync(ctx, rem.ID)
		var certErr *tls.CertificateVerificationError
		if !errors.As(armsync.SanitizeError(err), &certErr) {
			t.Fatalf("run %d: got %v, want a *tls.CertificateVerificationError", run, err)
		}
	}
}
