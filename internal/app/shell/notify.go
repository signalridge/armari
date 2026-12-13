package shell

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/locales"
)

const (
	notifyGroupDone      = "armari.jobs.done"
	notifyGroupNeedsUser = "armari.jobs.needs_user"
)

type notificationSpec struct {
	ID     string
	Group  string
	Title  string
	Body   string
	Action string
}

// jobNotifier dispatches desktop notifications when background tasks finish or
// require user intervention, suppressing notifications whenever Armari has a
// focused foreground window (docs/native.md Notifications).
type jobNotifier struct {
	mu           sync.Mutex
	completed    int
	sawActive    bool
	isForeground func() bool
	supported    func() bool
	msgs         func() locales.Messages
	send         func(ctx context.Context, spec notificationSpec)
}

func newJobNotifier(ctx context.Context, emitAction func(string)) *jobNotifier {
	return &jobNotifier{
		isForeground: isAppForeground,
		supported:    func() bool { return mygo.App.IsReady() && mygo.NotificationsSupported() },
		msgs:         func() locales.Messages { return locales.In(i18n.Locale()) },
		send: func(sendCtx context.Context, spec notificationSpec) {
			deliverSystemNotification(sendCtx, spec, emitAction)
		},
	}
}

func (n *jobNotifier) messages() locales.Messages {
	if n.msgs != nil {
		return n.msgs()
	}
	return locales.In(i18n.Locale())
}

// HandleProgress inspects a pipeline progress event and asynchronously triggers
// a system notification if appropriate while the window is not in the foreground.
func (n *jobNotifier) HandleProgress(ctx context.Context, ev resident.JobsProgressEvent) {
	if n == nil {
		return
	}
	spec := n.decide(ev, n.isForeground())
	if spec == nil {
		return
	}
	if n.supported != nil && !n.supported() {
		return
	}
	go n.send(ctx, *spec)
}

func (n *jobNotifier) decide(ev resident.JobsProgressEvent, foreground bool) *notificationSpec {
	n.mu.Lock()
	defer n.mu.Unlock()

	if ev.Type == "started" || ev.Stats.Running > 0 || ev.Stats.Queued > 0 {
		n.sawActive = true
	}

	if ev.Job != nil && ev.Job.Status == model.JobFailed && ev.Job.ErrorClass == model.ErrNeedsUser {
		n.completed = 0
		if foreground {
			return nil
		}
		msgs := n.messages()
		detail := strings.TrimSpace(ev.Job.Error)
		if detail == "" {
			detail = msgs.NotifyNeedsUserDetail(ev.Job.Kind)
		}
		return &notificationSpec{
			ID:     "needs-user/" + ev.Job.ID,
			Group:  notifyGroupNeedsUser,
			Title:  msgs.NotifyNeedsUserTitle(),
			Body:   detail,
			Action: "jobs",
		}
	}

	if ev.Type == "completed" {
		n.completed++
		if ev.Stats.Queued == 0 && ev.Stats.Running == 0 && n.sawActive {
			count := n.completed
			n.completed = 0
			n.sawActive = false
			if foreground {
				return nil
			}
			msgs := n.messages()
			return &notificationSpec{
				ID:     "batch-complete",
				Group:  notifyGroupDone,
				Title:  msgs.NotifyBatchCompleteTitle(),
				Body:   msgs.NotifyBatchCompleteBody(count),
				Action: "library",
			}
		}
	}

	if foreground && ev.Stats.Queued == 0 && ev.Stats.Running == 0 {
		n.completed = 0
		n.sawActive = false
	}
	return nil
}

func isAppForeground() bool {
	if !mygo.App.IsReady() || !mygo.App.IsActive() {
		return false
	}
	for _, w := range mygo.Windows() {
		if w.IsVisible() && w.IsFocused() {
			return true
		}
	}
	return false
}

func deliverSystemNotification(ctx context.Context, spec notificationSpec, emitAction func(string)) {
	n := mygo.NewNotification(mygo.NotificationOptions{
		ID:    spec.ID,
		Group: spec.Group,
		Title: spec.Title,
		Body:  spec.Body,
	})
	n.OnClick(func() {
		handleNotificationClick(spec.ID, n, emitAction)
	})
	if err := n.ShowContext(ctx); err != nil &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, mygo.ErrNotificationsDenied) &&
		!errors.Is(err, errors.ErrUnsupported) {
		log.Printf("armari: show notification %q: %v", spec.ID, err)
	}
}

func handleNotificationClick(id string, n *mygo.Notification, emitAction func(string)) {
	focusOrOpenMainWindow()
	if strings.HasPrefix(id, "needs-user/") && emitAction != nil {
		emitAction("jobs")
	}
	if n != nil {
		n.Close()
	}
	mygo.ClearNotifications()
}
