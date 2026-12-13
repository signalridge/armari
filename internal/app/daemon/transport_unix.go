//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/flock"
)

type boundTransport struct {
	listener net.Listener
	socket   string
}

type ownedUnixListener struct {
	*net.UnixListener
	socket    string
	sockInfo  os.FileInfo
	closeOnce sync.Once
	closeErr  error
}

func (l *ownedUnixListener) Close() error {
	l.closeOnce.Do(func() {
		// Unlink the socket path at most once, while our listening fd is still
		// open (so the kernel pins our socket inode and cannot recycle it to a
		// successor yet) and only if the path still points to our socket node.
		if l.socket != "" && !isAbstractUnixSocket(l.socket) && l.sockInfo != nil {
			if cur, err := os.Lstat(l.socket); err == nil &&
				cur.Mode()&os.ModeSocket != 0 &&
				os.SameFile(l.sockInfo, cur) {
				_ = os.Remove(l.socket)
			}
		}
		l.closeErr = l.UnixListener.Close()
	})
	return l.closeErr
}

func (b *boundTransport) close() {
	if b.listener != nil {
		_ = b.listener.Close()
	}
}

func isAbstractUnixSocket(sock string) bool {
	return runtime.GOOS == "linux" && len(sock) > 0 && (sock[0] == '@' || sock[0] == 0)
}

func bindLocalTransport(runtimeDir, socketPath string) (*boundTransport, error) {
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create runtime dir: %w", err)
	}

	sock := socketPath
	if sock == "" {
		sock = defaultSocketPath(runtimeDir)
	}
	abstract := isAbstractUnixSocket(sock)
	if !abstract {
		if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
			return nil, fmt.Errorf("create socket dir: %w", err)
		}
		// Serialize stale-socket probing, unlinking, and re-binding across
		// concurrent daemon starts so one starter cannot unlink another's live
		// listening socket.
		bindLock := flock.New(sock + ".lock")
		lockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		locked, lerr := bindLock.TryLockContext(lockCtx, 10*time.Millisecond)
		cancel()
		if lerr != nil {
			return nil, fmt.Errorf("acquire socket bind lock %s.lock: %w", sock, lerr)
		}
		if !locked {
			return nil, fmt.Errorf("acquire socket bind lock %s.lock: %w", sock, ErrAlreadyRunning)
		}
		defer func() { _ = bindLock.Unlock() }()
	}

	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		ln, err := net.Listen("unix", sock)
		if err == nil {
			var sockInfo os.FileInfo
			if !abstract {
				_ = os.Chmod(sock, 0o600)
				sockInfo, _ = os.Lstat(sock)
			}
			if ul, ok := ln.(*net.UnixListener); ok {
				// Prevent stdlib UnixListener.Close from unlinking unconditionally on
				// close (or after a successor rebinds); ownedUnixListener owns unlink.
				ul.SetUnlinkOnClose(false)
				ln = &ownedUnixListener{
					UnixListener: ul,
					socket:       sock,
					sockInfo:     sockInfo,
				}
			}
			return &boundTransport{
				listener: ln,
				socket:   sock,
			}, nil
		}
		if !isAddrInUse(err) {
			return nil, fmt.Errorf("listen unix %s: %w", sock, err)
		}
		if abstract {
			conn, derr := net.DialTimeout("unix", sock, 250*time.Millisecond)
			if derr == nil {
				_ = conn.Close()
				return nil, ErrAlreadyRunning
			}
			return nil, fmt.Errorf("probe socket %s: %w", sock, derr)
		}

		// Verify the existing path is actually a socket before probing staleness;
		// never delete ordinary files, directories, or symlinks.
		fi, lerr := os.Lstat(sock)
		if lerr != nil {
			// A previous owner may unlink the socket between Listen (EADDRINUSE)
			// and Lstat; retry binding immediately rather than failing startup.
			if errors.Is(lerr, os.ErrNotExist) && attempt < maxAttempts-1 {
				continue
			}
			return nil, fmt.Errorf("stat socket %s: %w", sock, lerr)
		}
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("socket path %s exists and is not a socket", sock)
		}

		conn, derr := net.DialTimeout("unix", sock, 250*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			return nil, ErrAlreadyRunning
		}
		// Similarly, the previous owner may unlink the socket between Lstat and DialTimeout.
		if (errors.Is(derr, os.ErrNotExist) || errors.Is(derr, syscall.ENOENT)) && attempt < maxAttempts-1 {
			continue
		}
		if !errors.Is(derr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("probe socket %s: %w", sock, derr)
		}
		if attempt >= maxAttempts-1 {
			return nil, ErrAlreadyRunning
		}

		// Stale socket confirmed by ECONNREFUSED on an actual socket node.
		if rerr := os.Remove(sock); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return nil, fmt.Errorf("remove stale socket %s: %w", sock, rerr)
		}
	}
	return nil, ErrAlreadyRunning
}

func newLocalHTTPClient(info RuntimeInfo, timeout time.Duration) (*http.Client, string, error) {
	if info.Socket == "" {
		return nil, "", errors.New("daemon runtime info has empty socket path")
	}
	sock := info.Socket
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, "http://armari.local", nil
}
