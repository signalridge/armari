package wire

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

func TestGraphLimiterCooldownAndClassify(t *testing.T) {
	ctx := context.Background()

	// 1. QuotaExceededError maps to sched.ClassNeedsUser (not DeferError).
	qStage := classifyGraphExpandErr(&graph.QuotaExceededError{
		Provider: graph.ProviderOpenAlex,
		Message:  "daily request limit reached",
	})
	var se *sched.StageError
	if !errors.As(qStage, &se) || se.Class != sched.ClassNeedsUser {
		t.Fatalf("classifyGraphExpandErr(QuotaExceededError) = %#v, want ClassNeedsUser", qStage)
	}

	// 1b. A daily budget with a known reset is deferred until the reset (spec.md
	// §8.2 "deferred"), capped so the job re-checks within the hour.
	dq := classifyGraphExpandErr(&graph.QuotaExceededError{
		Provider: graph.ProviderOpenAlex, Message: "budget", RetryAfter: 5 * time.Hour,
	})
	se = nil
	if !errors.As(dq, &se) || se.Class != sched.ClassDefer || se.Delay != time.Hour {
		t.Fatalf("classifyGraphExpandErr(daily budget with reset) = %#v, want ClassDefer(1h)", dq)
	}
	dq = classifyGraphExpandErr(&graph.QuotaExceededError{Provider: graph.ProviderOpenAlex, RetryAfter: 20 * time.Minute})
	se = nil
	if !errors.As(dq, &se) || se.Class != sched.ClassDefer || se.Delay != 20*time.Minute {
		t.Fatalf("short reset delay = %#v, want ClassDefer(20m)", dq)
	}

	// 2. Active cooldown in QuotaTracker preserves actual remaining duration (not hardcoded 30s).
	tracker, err := device.NewQuotaTracker(ctx, nil)
	if err != nil {
		t.Fatalf("NewQuotaTracker: %v", err)
	}
	if err := tracker.RecordRetryAfter(graph.ProviderOpenAlex, "", 45*time.Second); err != nil {
		t.Fatalf("RecordRetryAfter: %v", err)
	}
	limiter := &graphProviderLimiter{c: &Container{Quota: tracker}}
	rErr := limiter.ReserveQuota(ctx, graph.ProviderOpenAlex)
	var rlErr *graph.RateLimitError
	if !errors.As(rErr, &rlErr) {
		t.Fatalf("ReserveQuota under cooldown = %v, want *graph.RateLimitError", rErr)
	}
	if rlErr.RetryAfter < 40*time.Second || rlErr.RetryAfter > 46*time.Second {
		t.Fatalf("ReserveQuota RetryAfter = %s, want ~45s (actual remaining cooldown)", rlErr.RetryAfter)
	}

	dStage := classifyGraphExpandErr(rlErr)
	se = nil
	if !errors.As(dStage, &se) || se.Class != sched.ClassDefer || se.Delay < 40*time.Second {
		t.Fatalf("classifyGraphExpandErr(RateLimitError) = %#v, want ClassDefer with ~45s delay", dStage)
	}
}
