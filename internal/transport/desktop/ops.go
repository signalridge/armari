package desktop

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// OpEvent broadcasts coalesced domain generation notifications from
// platform/event.Bus to desktop frontend windows (M-A-13, spec.md §12.2).
var OpEvent = mygo.NewEvent[event.Envelope]("op.event")

// Ops exposes the single unified operation registry entrypoint to the desktop
// frontend via mygo.Bind (M-A-11, spec.md §12.2).
type Ops struct{}

type opsRuntime struct {
	mu      sync.RWMutex
	reg     *op.Registry
	libID   string
	libIDFn func() string
	stopSub func()
	subDone chan struct{}
}

var desktopOpsRuntime opsRuntime

// SetOps installs reg and bus for desktop Ops.Invoke and OpEvent forwarding.
// Calling SetOps(nil, nil) clears the active runtime, library resolver, and
// stops event forwarding.
func SetOps(reg *op.Registry, bus *event.Bus) {
	setOpsWithEmitter(reg, bus, func(env event.Envelope) {
		if !mygo.App.IsReady() {
			return
		}
		_ = OpEvent.Broadcast(env)
	})
}

// SetLibraryID sets a static active device.db library binding ID for desktop
// Ops.Invoke calls, replacing any previously installed library resolver.
func SetLibraryID(libraryID string) {
	desktopOpsRuntime.mu.Lock()
	desktopOpsRuntime.libID = strings.TrimSpace(libraryID)
	desktopOpsRuntime.libIDFn = nil
	desktopOpsRuntime.mu.Unlock()
}

// SetLibraryResolver installs a dynamic callback returning the active device.db
// library binding ID for desktop Ops.Invoke calls (for example, DesktopRuntime.ActiveLibraryID).
// Passing nil clears the active library resolver and static library ID.
func SetLibraryResolver(fn func() string) {
	desktopOpsRuntime.mu.Lock()
	desktopOpsRuntime.libIDFn = fn
	desktopOpsRuntime.libID = ""
	desktopOpsRuntime.mu.Unlock()
}

// ActiveLibraryID returns the canonical device.db library binding ID resolved
// for desktop Ops.Invoke, or "" if no active library is configured.
func ActiveLibraryID() string {
	desktopOpsRuntime.mu.RLock()
	fn := desktopOpsRuntime.libIDFn
	id := desktopOpsRuntime.libID
	desktopOpsRuntime.mu.RUnlock()
	if fn != nil {
		if resolved := strings.TrimSpace(fn()); resolved != "" {
			return resolved
		}
	}
	return strings.TrimSpace(id)
}

func setOpsWithEmitter(reg *op.Registry, bus *event.Bus, emit func(event.Envelope)) {
	desktopOpsRuntime.mu.Lock()
	oldStop := desktopOpsRuntime.stopSub
	oldDone := desktopOpsRuntime.subDone
	desktopOpsRuntime.reg = reg
	if reg == nil && bus == nil {
		desktopOpsRuntime.libID = ""
		desktopOpsRuntime.libIDFn = nil
	}
	desktopOpsRuntime.stopSub = nil
	desktopOpsRuntime.subDone = nil
	desktopOpsRuntime.mu.Unlock()

	if oldStop != nil {
		oldStop()
	}
	if oldDone != nil {
		<-oldDone
	}

	if bus == nil || emit == nil {
		return
	}

	sub := bus.Subscribe(0)
	done := make(chan struct{})
	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			sub.Close()
		})
	}

	desktopOpsRuntime.mu.Lock()
	desktopOpsRuntime.stopSub = stopFn
	desktopOpsRuntime.subDone = done
	desktopOpsRuntime.mu.Unlock()

	go func() {
		defer close(done)
		for env := range sub.C() {
			emit(env)
		}
	}()
}

// DefaultCaller returns the local owner op.Caller used by desktop Ops.Invoke,
// resolving LibraryID from the active desktop runtime library binding.
func DefaultCaller() op.Caller {
	return op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    ActiveLibraryID(),
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

// Invoke executes the registered operation name with raw JSON input and returns
// the single-encoded JSON output string (M-A-10, M-A-11, spec.md §12.2).
func (Ops) Invoke(ctx context.Context, name, inputJSON string) (string, error) {
	return InvokeWithCaller(ctx, DefaultCaller(), name, inputJSON)
}

// InvokeWithCaller executes name through the installed desktop op.Registry on
// behalf of caller (for Go-side tests and parity checks; not bound to JS so
// frontend code can never forge Caller per M-A-07).
func InvokeWithCaller(ctx context.Context, caller op.Caller, name, inputJSON string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", wrapDesktopOpError(errs.FromError(ctx.Err()))
	}

	opName := strings.TrimSpace(name)
	if opName == "" {
		return "", wrapDesktopOpError(errs.New(errs.CodeInvalidArgument, "operation name is required"))
	}

	desktopOpsRuntime.mu.RLock()
	reg := desktopOpsRuntime.reg
	desktopOpsRuntime.mu.RUnlock()

	if reg == nil {
		return "", wrapDesktopOpError(errs.New(errs.CodeUnavailable, "desktop operation registry is not ready"))
	}

	raw := []byte(strings.TrimSpace(inputJSON))
	if len(raw) == 0 {
		raw = []byte("{}")
	}

	res, err := reg.Invoke(ctx, caller, opName, raw)
	if err != nil {
		return "", wrapDesktopOpError(err)
	}
	if len(res.JSON) == 0 {
		return "{}", nil
	}
	return string(res.JSON), nil
}

// desktopOpError preserves *errs.Error via Unwrap for Go callers while formatting
// Error() as canonical camelCase JSON so mygo's CallError delivers structured
// OpError fields to the TypeScript client.
type desktopOpError struct {
	err *errs.Error
}

func wrapDesktopOpError(err error) error {
	if err == nil {
		return nil
	}
	return &desktopOpError{err: errs.FromError(err)}
}

func (e *desktopOpError) Error() string {
	if e == nil || e.err == nil {
		return `{"code":"internal","message":"internal error","retryable":false}`
	}
	b, err := e.err.MarshalJSON()
	if err != nil {
		return e.err.Error()
	}
	return string(b)
}

func (e *desktopOpError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// Is allows errors.Is against *errs.Error targets.
func (e *desktopOpError) Is(target error) bool {
	if e == nil || e.err == nil {
		return false
	}
	return errors.Is(e.err, target)
}
