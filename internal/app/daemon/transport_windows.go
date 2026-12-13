//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/signalridge/armari/internal/platform/errs"
)

const pipeBufferBytes = 64 * 1024

var procWaitNamedPipeW = windows.NewLazySystemDLL("kernel32.dll").NewProc("WaitNamedPipeW")

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type boundTransport struct {
	listener net.Listener
	socket   string
}

func (b *boundTransport) close() {
	if b.listener != nil {
		_ = b.listener.Close()
	}
}

func bindLocalTransport(runtimeDir, socketPath string) (*boundTransport, error) {
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create runtime dir: %w", err)
	}

	pipeName := strings.TrimSpace(socketPath)
	if pipeName == "" {
		pipeName = defaultSocketPath(runtimeDir)
	}
	if !strings.HasPrefix(strings.ToLower(pipeName), `\\.\pipe\`) {
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid Windows named pipe path %q", pipeName))
	}

	sa, sd, err := buildPipeSecurityAttributes()
	if err != nil {
		return nil, fmt.Errorf("build named pipe security descriptor: %w", err)
	}

	firstPipe, err := createNamedPipeInstance(pipeName, sa, true)
	runtime.KeepAlive(sd)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("create named pipe %s: %w", pipeName, err)
	}

	closeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(firstPipe)
		return nil, fmt.Errorf("create pipe close event: %w", err)
	}

	ln := &winPipeListener{
		path:     pipeName,
		nextPipe: firstPipe,
		closeEv:  closeEv,
	}
	return &boundTransport{
		listener: ln,
		socket:   pipeName,
	}, nil
}

func newLocalHTTPClient(info RuntimeInfo, timeout time.Duration) (*http.Client, string, error) {
	if strings.TrimSpace(info.Socket) == "" {
		return nil, "", errors.New("daemon runtime info has empty pipe path")
	}
	pipeName := info.Socket
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialNamedPipe(ctx, pipeName)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, "http://armari.local", nil
}

func buildPipeSecurityAttributes() (*windows.SecurityAttributes, *windows.SECURITY_DESCRIPTOR, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	if tu == nil || tu.User.Sid == nil {
		return nil, nil, errors.New("current user SID is empty")
	}
	// Protected DACL granting full access solely to the current user SID.
	sddl := fmt.Sprintf("D:P(A;;GA;;;%s)", tu.User.Sid.String())
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, nil, err
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
		InheritHandle:      0,
	}
	return sa, sd, nil
}

func createNamedPipeInstance(pipeName string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return 0, err
	}
	openMode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		openMode |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	pipeMode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS)
	h, err := windows.CreateNamedPipe(
		namePtr,
		openMode,
		pipeMode,
		windows.PIPE_UNLIMITED_INSTANCES,
		pipeBufferBytes,
		pipeBufferBytes,
		0,
		sa,
	)
	if err != nil {
		return 0, err
	}
	return h, nil
}

type winPipeListener struct {
	path      string
	closeEv   windows.Handle
	mu        sync.Mutex
	nextPipe  windows.Handle
	closed    atomic.Bool
	closeOnce sync.Once
	acceptWg  sync.WaitGroup
}

func (l *winPipeListener) Addr() net.Addr {
	return pipeAddr(l.path)
}

func (l *winPipeListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed.Store(true)
		np := l.nextPipe
		l.nextPipe = 0
		l.mu.Unlock()

		if np != 0 {
			_ = windows.CloseHandle(np)
		}
		if l.closeEv != 0 {
			_ = windows.SetEvent(l.closeEv)
		}
		l.acceptWg.Wait()
		if l.closeEv != 0 {
			_ = windows.CloseHandle(l.closeEv)
			l.closeEv = 0
		}
	})
	return nil
}

func (l *winPipeListener) createNextInstance() (windows.Handle, error) {
	sa, sd, err := buildPipeSecurityAttributes()
	if err != nil {
		return 0, err
	}
	h, err := createNamedPipeInstance(l.path, sa, false)
	runtime.KeepAlive(sd)
	if err != nil {
		return 0, fmt.Errorf("create named pipe instance %s: %w", l.path, err)
	}
	return h, nil
}

func (l *winPipeListener) ensureQueuedNext() error {
	l.mu.Lock()
	hasNext := l.nextPipe != 0
	closed := l.closed.Load()
	l.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	if hasNext {
		return nil
	}
	next, err := l.createNextInstance()
	if err != nil {
		if l.closed.Load() {
			return net.ErrClosed
		}
		return err
	}
	l.mu.Lock()
	if l.closed.Load() {
		l.mu.Unlock()
		_ = windows.CloseHandle(next)
		return net.ErrClosed
	}
	if l.nextPipe == 0 {
		l.nextPipe = next
		next = 0
	}
	l.mu.Unlock()
	if next != 0 {
		_ = windows.CloseHandle(next)
	}
	return nil
}

func (l *winPipeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.closed.Load() {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	l.acceptWg.Add(1)
	h := l.nextPipe
	l.nextPipe = 0
	l.mu.Unlock()
	defer l.acceptWg.Done()

	for {
		if l.closed.Load() {
			if h != 0 {
				_ = windows.CloseHandle(h)
			}
			return nil, net.ErrClosed
		}
		if h == 0 {
			var err error
			h, err = l.createNextInstance()
			if err != nil {
				if l.closed.Load() {
					return nil, net.ErrClosed
				}
				return nil, err
			}
		}

		ev, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			_ = windows.CloseHandle(h)
			return nil, err
		}
		ov := &windows.Overlapped{HEvent: ev}
		cerr := windows.ConnectNamedPipe(h, ov)
		if cerr == nil || errors.Is(cerr, windows.ERROR_PIPE_CONNECTED) {
			_ = windows.CloseHandle(ev)
			// Create the next listening instance before handing out h so the kernel
			// pipe handle count never drops to zero if the client closes early.
			if qerr := l.ensureQueuedNext(); qerr != nil {
				_ = windows.CloseHandle(h)
				return nil, qerr
			}
			return newWinPipeConn(h, pipeAddr(l.path))
		}
		if !errors.Is(cerr, windows.ERROR_IO_PENDING) {
			_ = windows.CloseHandle(ev)
			if errors.Is(cerr, windows.ERROR_NO_DATA) {
				next, nerr := l.createNextInstance()
				_ = windows.CloseHandle(h)
				h = 0
				if nerr != nil {
					if l.closed.Load() {
						return nil, net.ErrClosed
					}
					return nil, nerr
				}
				h = next
				continue
			}
			_ = windows.CloseHandle(h)
			h = 0
			if l.closed.Load() {
				return nil, net.ErrClosed
			}
			return nil, fmt.Errorf("connect named pipe %s: %w", l.path, cerr)
		}

		w, werr := windows.WaitForMultipleObjects([]windows.Handle{ev, l.closeEv}, false, windows.INFINITE)
		if w == windows.WAIT_OBJECT_0 {
			var n uint32
			gerr := windows.GetOverlappedResult(h, ov, &n, true)
			_ = windows.CloseHandle(ev)
			if gerr == nil {
				if qerr := l.ensureQueuedNext(); qerr != nil {
					_ = windows.CloseHandle(h)
					return nil, qerr
				}
				return newWinPipeConn(h, pipeAddr(l.path))
			}
			if errors.Is(gerr, windows.ERROR_NO_DATA) {
				next, nerr := l.createNextInstance()
				_ = windows.CloseHandle(h)
				h = 0
				if nerr != nil {
					if l.closed.Load() {
						return nil, net.ErrClosed
					}
					return nil, nerr
				}
				h = next
				continue
			}
			_ = windows.CloseHandle(h)
			h = 0
			if l.closed.Load() {
				return nil, net.ErrClosed
			}
			return nil, fmt.Errorf("accept named pipe %s: %w", l.path, gerr)
		}

		_ = windows.CancelIoEx(h, ov)
		var n uint32
		_ = windows.GetOverlappedResult(h, ov, &n, true)
		_ = windows.CloseHandle(ev)
		_ = windows.CloseHandle(h)
		if werr != nil && !l.closed.Load() {
			return nil, fmt.Errorf("wait named pipe %s: %w", l.path, werr)
		}
		return nil, net.ErrClosed
	}
}

func dialNamedPipe(ctx context.Context, pipeName string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	namePtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return nil, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := windows.CreateFile(
			namePtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION,
			0,
		)
		if err == nil {
			return newWinPipeConn(h, pipeAddr(pipeName))
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, err
		}

		waitMs := uint32(100)
		if dl, ok := ctx.Deadline(); ok {
			rem := time.Until(dl)
			if rem <= 0 {
				return nil, context.DeadlineExceeded
			}
			if ms := rem.Milliseconds(); ms < int64(waitMs) {
				waitMs = uint32(max(1, ms))
			}
		}
		_ = waitNamedPipe(namePtr, waitMs)
	}
}

func waitNamedPipe(namePtr *uint16, timeoutMs uint32) error {
	r1, _, err := procWaitNamedPipeW.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(timeoutMs))
	if r1 == 0 {
		return err
	}
	return nil
}

type winPipeConn struct {
	addr          pipeAddr
	handle        windows.Handle
	closeEv       windows.Handle
	readWakeEv    windows.Handle
	writeWakeEv   windows.Handle
	readDeadline  atomic.Int64
	writeDeadline atomic.Int64

	readMu    sync.Mutex
	writeMu   sync.Mutex
	closeMu   sync.Mutex
	closed    atomic.Bool
	closeOnce sync.Once
	ioWg      sync.WaitGroup
}

func newWinPipeConn(h windows.Handle, addr pipeAddr) (*winPipeConn, error) {
	closeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	readWakeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(closeEv)
		_ = windows.CloseHandle(h)
		return nil, err
	}
	writeWakeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(readWakeEv)
		_ = windows.CloseHandle(closeEv)
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &winPipeConn{
		addr:        addr,
		handle:      h,
		closeEv:     closeEv,
		readWakeEv:  readWakeEv,
		writeWakeEv: writeWakeEv,
	}, nil
}

func (c *winPipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *winPipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *winPipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	_ = c.SetWriteDeadline(t)
	return nil
}

func (c *winPipeConn) SetReadDeadline(t time.Time) error {
	var ns int64
	if !t.IsZero() {
		ns = t.UnixNano()
	}
	c.readDeadline.Store(ns)
	if c.enterIO() {
		defer c.ioWg.Done()
		if c.readWakeEv != 0 {
			_ = windows.SetEvent(c.readWakeEv)
		}
	}
	return nil
}

func (c *winPipeConn) SetWriteDeadline(t time.Time) error {
	var ns int64
	if !t.IsZero() {
		ns = t.UnixNano()
	}
	c.writeDeadline.Store(ns)
	if c.enterIO() {
		defer c.ioWg.Done()
		if c.writeWakeEv != 0 {
			_ = windows.SetEvent(c.writeWakeEv)
		}
	}
	return nil
}

func (c *winPipeConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeMu.Lock()
		c.closed.Store(true)
		c.closeMu.Unlock()

		if c.closeEv != 0 {
			_ = windows.SetEvent(c.closeEv)
		}
		if c.handle != 0 {
			_ = windows.CancelIoEx(c.handle, nil)
		}
		c.ioWg.Wait()

		if c.handle != 0 {
			_ = windows.CloseHandle(c.handle)
			c.handle = 0
		}
		if c.closeEv != 0 {
			_ = windows.CloseHandle(c.closeEv)
			c.closeEv = 0
		}
		if c.readWakeEv != 0 {
			_ = windows.CloseHandle(c.readWakeEv)
			c.readWakeEv = 0
		}
		if c.writeWakeEv != 0 {
			_ = windows.CloseHandle(c.writeWakeEv)
			c.writeWakeEv = 0
		}
	})
	return nil
}

func (c *winPipeConn) Read(p []byte) (int, error) {
	return c.doOverlappedIO(true, p, &c.readMu, &c.readDeadline)
}

func (c *winPipeConn) Write(p []byte) (int, error) {
	return c.doOverlappedIO(false, p, &c.writeMu, &c.writeDeadline)
}

func (c *winPipeConn) enterIO() bool {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed.Load() {
		return false
	}
	c.ioWg.Add(1)
	return true
}

func (c *winPipeConn) doOverlappedIO(
	isRead bool,
	p []byte,
	mu *sync.Mutex,
	deadline *atomic.Int64,
) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	mu.Lock()
	defer mu.Unlock()

	if !c.enterIO() {
		return 0, net.ErrClosed
	}
	defer c.ioWg.Done()

	wakeEv := c.writeWakeEv
	if isRead {
		wakeEv = c.readWakeEv
	}
	_ = windows.ResetEvent(wakeEv)
	if dl := deadline.Load(); dl > 0 && time.Now().UnixNano() >= dl {
		return 0, os.ErrDeadlineExceeded
	}

	ioEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(ioEv) }()

	ov := &windows.Overlapped{HEvent: ioEv}
	var done uint32
	if isRead {
		err = windows.ReadFile(c.handle, p, &done, ov)
	} else {
		err = windows.WriteFile(c.handle, p, &done, ov)
	}
	if err == nil {
		return int(done), nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, c.mapPipeIOError(isRead, err)
	}

	for {
		waitMs := uint32(windows.INFINITE)
		if dl := deadline.Load(); dl > 0 {
			rem := time.Until(time.Unix(0, dl))
			if rem <= 0 {
				_ = windows.CancelIoEx(c.handle, ov)
				gerr := windows.GetOverlappedResult(c.handle, ov, &done, true)
				if gerr == nil && done > 0 {
					return int(done), nil
				}
				return 0, os.ErrDeadlineExceeded
			}
			waitMs = uint32(min(max(rem.Milliseconds(), 1), 0x7fffffff))
		}

		w, werr := windows.WaitForMultipleObjects([]windows.Handle{ioEv, c.closeEv, wakeEv}, false, waitMs)
		switch w {
		case windows.WAIT_OBJECT_0:
			gerr := windows.GetOverlappedResult(c.handle, ov, &done, true)
			if gerr == nil {
				return int(done), nil
			}
			return 0, c.mapPipeIOError(isRead, gerr)
		case windows.WAIT_OBJECT_0 + 1:
			_ = windows.CancelIoEx(c.handle, ov)
			_ = windows.GetOverlappedResult(c.handle, ov, &done, true)
			return 0, net.ErrClosed
		case windows.WAIT_OBJECT_0 + 2, uint32(windows.WAIT_TIMEOUT):
			_ = windows.ResetEvent(wakeEv)
			if dl := deadline.Load(); dl > 0 && time.Now().UnixNano() >= dl {
				_ = windows.CancelIoEx(c.handle, ov)
				gerr := windows.GetOverlappedResult(c.handle, ov, &done, true)
				if gerr == nil && done > 0 {
					return int(done), nil
				}
				return 0, os.ErrDeadlineExceeded
			}
		default:
			_ = windows.CancelIoEx(c.handle, ov)
			_ = windows.GetOverlappedResult(c.handle, ov, &done, true)
			if c.closed.Load() {
				return 0, net.ErrClosed
			}
			if werr != nil {
				return 0, werr
			}
			return 0, fmt.Errorf("unexpected pipe wait result %d", w)
		}
	}
}

func (c *winPipeConn) mapPipeIOError(isRead bool, err error) error {
	if isRead && (errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED)) {
		return io.EOF
	}
	if c.closed.Load() || errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
		return net.ErrClosed
	}
	return err
}
