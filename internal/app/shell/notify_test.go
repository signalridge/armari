package shell

import (
	"context"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/locales"
)

func TestJobNotifierSuppressesForegroundAndFiresBackground(t *testing.T) {
	var (
		mu   sync.Mutex
		sent []notificationSpec
	)
	n := &jobNotifier{
		supported: func() bool { return true },
		send: func(_ context.Context, spec notificationSpec) {
			mu.Lock()
			sent = append(sent, spec)
			mu.Unlock()
		},
	}

	// 1. Mid-batch completion (Queued > 0) must not notify yet.
	n.isForeground = func() bool { return false }
	if spec := n.decide(wire.JobsProgressEvent{
		Type:  "completed",
		Stats: model.JobStats{Queued: 1, Running: 0, Done: 1},
	}, false); spec != nil {
		t.Fatalf("expected nil mid-batch, got %+v", spec)
	}

	// 2. Final batch completion in foreground must be suppressed.
	if spec := n.decide(wire.JobsProgressEvent{
		Type:  "completed",
		Stats: model.JobStats{Queued: 0, Running: 0, Done: 2},
	}, true); spec != nil {
		t.Fatalf("expected foreground batch completion to be suppressed, got %+v", spec)
	}

	// 3. Batch completion in background emits one summary notification.
	n.decide(wire.JobsProgressEvent{Type: "started", Stats: model.JobStats{Running: 1}}, false)
	spec := n.decide(wire.JobsProgressEvent{
		Type:  "completed",
		Stats: model.JobStats{Queued: 0, Running: 0, Done: 1},
	}, false)
	if spec == nil || spec.ID != "batch-complete" || spec.Group != notifyGroupDone {
		t.Fatalf("unexpected background completion spec: %+v", spec)
	}

	// 4. ErrNeedsUser emits only when window is not in foreground.
	needsUserEv := wire.JobsProgressEvent{
		Type: "failed",
		Job: &model.Job{
			ID:         "job-42",
			Kind:       model.JobExtract,
			Status:     model.JobFailed,
			ErrorClass: model.ErrNeedsUser,
			Error:      "API key missing",
		},
	}
	if fgSpec := n.decide(needsUserEv, true); fgSpec != nil {
		t.Fatalf("expected foreground ErrNeedsUser suppressed, got %+v", fgSpec)
	}
	bgSpec := n.decide(needsUserEv, false)
	if bgSpec == nil || bgSpec.ID != "needs-user/job-42" || bgSpec.Body != "API key missing" {
		t.Fatalf("unexpected background ErrNeedsUser spec: %+v", bgSpec)
	}

	// 5. Notification copy follows active locale and ICU plurals.
	n.msgs = func() locales.Messages { return locales.In("zh-Hans") }
	n.decide(wire.JobsProgressEvent{Type: "started", Stats: model.JobStats{Running: 1}}, false)
	n.decide(wire.JobsProgressEvent{Type: "completed", Stats: model.JobStats{Queued: 1, Running: 1}}, false)
	zhSpec := n.decide(wire.JobsProgressEvent{Type: "completed", Stats: model.JobStats{Queued: 0, Running: 0}}, false)
	if zhSpec == nil || zhSpec.Title != "Armari 处理完成" || zhSpec.Body != "已完成 2 项后台文献处理任务。" {
		t.Fatalf("unexpected zh-Hans batch spec: %+v", zhSpec)
	}

	n.msgs = func() locales.Messages { return locales.In("en") }
	n.decide(wire.JobsProgressEvent{Type: "started", Stats: model.JobStats{Running: 1}}, false)
	n.decide(wire.JobsProgressEvent{Type: "completed", Stats: model.JobStats{Queued: 1, Running: 1}}, false)
	enSpec := n.decide(wire.JobsProgressEvent{Type: "completed", Stats: model.JobStats{Queued: 0, Running: 0}}, false)
	if enSpec == nil || enSpec.Title != "Armari Processing Complete" || enSpec.Body != "2 background literature processing tasks have finished." {
		t.Fatalf("unexpected en batch spec: %+v", enSpec)
	}
}
