package authn

import (
	"context"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

// AuditEvent carries strictly privacy-safe operational metadata for device.db audit_logs (M-R-24).
// It intentionally has no fields for query strings, paper titles, body text, object IDs,
// local filesystem paths, or plaintext tokens.
type AuditEvent struct {
	LibraryID   string
	Subject     string
	TokenID     string
	ClientID    string
	OpName      string
	OutcomeCode string
	Duration    time.Duration
	RequestID   string
}

// RecordAudit writes a privacy-safe access event to device.db.
func RecordAudit(ctx context.Context, store *device.Store, ev AuditEvent) {
	if store == nil {
		return
	}
	durMs := ev.Duration.Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	_ = store.RecordAudit(ctx, device.AuditEntry{
		LibraryID:   strings.TrimSpace(ev.LibraryID),
		Subject:     strings.TrimSpace(ev.Subject),
		TokenID:     strings.TrimSpace(ev.TokenID),
		ClientID:    strings.TrimSpace(ev.ClientID),
		OpName:      strings.TrimSpace(ev.OpName),
		OutcomeCode: strings.TrimSpace(ev.OutcomeCode),
		DurationMs:  durMs,
		RequestID:   strings.TrimSpace(ev.RequestID),
		AuthFailed:  false,
	})
}

// RecordAuthFailureAudit records an authentication failure along with sourceAddr
// (retained 7 days per M-R-24). Plaintext credentials are never recorded.
func RecordAuthFailureAudit(ctx context.Context, store *device.Store, sourceAddr, outcomeCode string) {
	if store == nil {
		return
	}
	code := strings.TrimSpace(outcomeCode)
	if code == "" {
		code = "unauthenticated"
	}
	_ = store.RecordAudit(ctx, device.AuditEntry{
		OpName:      "auth",
		OutcomeCode: code,
		DurationMs:  0,
		AuthFailed:  true,
		SourceAddr:  normalizeSourceAddr(sourceAddr),
	})
}
