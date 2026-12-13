package wire

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/sched"
)

// A server whose certificate the client cannot verify is a configuration
// problem the user must fix, not a transient failure to retry.
func TestSyncRunFailureUntrustedCertificateIsPermanent(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	_, err := (&http.Client{}).Get(srv.URL) // default roots do not trust the test CA
	if err == nil {
		t.Fatal("expected a certificate verification error")
	}
	out := classifySyncError(armsync.SanitizeError(err))
	if !isPermanentStage(out) {
		t.Fatalf("untrusted certificate = %v, want a permanent error", out)
	}
	if msg := out.Error(); !strings.Contains(msg, "TLS certificate cannot be verified") || !strings.Contains(msg, "x509") {
		t.Fatalf("message %q should name the cause", msg)
	}
	if isPermanentStage(classifySyncError(errConnReset{})) {
		t.Fatal("a connection reset must stay transient")
	}
}

type errConnReset struct{}

func (errConnReset) Error() string { return "read: connection reset by peer" }

func isPermanentStage(err error) bool {
	var se *sched.StageError
	return errors.As(err, &se) && se.Class == sched.ClassPermanent
}
