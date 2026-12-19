package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	envLockHelperMode = "ARMARI_STORE_LOCK_HELPER"
	envLockHelperDir  = "ARMARI_STORE_LOCK_DIR"
	envLockHelperLib  = "ARMARI_STORE_LOCK_LIB"
	exitCodeLockBusy  = 42
)

func TestMain(m *testing.M) {
	mode := os.Getenv(envLockHelperMode)
	if mode == "" {
		os.Exit(m.Run())
	}
	os.Exit(runLockHelper(mode, os.Getenv(envLockHelperDir)))
}

func runLockHelper(mode, dataDir string) int {
	ctx := context.Background()
	switch mode {
	case "hold-shared":
		db, err := Open(ctx, dataDir, Options{})
		if err != nil {
			fmt.Fprintln(os.Stderr, "hold-shared Open:", err)
			return 1
		}
		defer db.Close()
		fmt.Println("READY")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0

	case "hold-exclusive":
		lk, err := AcquireExclusiveLock(dataDir)
		if err != nil {
			if errors.Is(err, ErrLockBusy) {
				return exitCodeLockBusy
			}
			fmt.Fprintln(os.Stderr, "hold-exclusive:", err)
			return 1
		}
		defer lk.Close()
		fmt.Println("READY")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0

	case "try-shared":
		db, err := Open(ctx, dataDir, Options{})
		if err != nil {
			if errors.Is(err, ErrLockBusy) {
				return exitCodeLockBusy
			}
			fmt.Fprintln(os.Stderr, "try-shared:", err)
			return 1
		}
		_ = db.Close()
		return 0

	case "try-exclusive":
		lk, err := AcquireExclusiveLock(dataDir)
		if err != nil {
			if errors.Is(err, ErrLockBusy) {
				return exitCodeLockBusy
			}
			fmt.Fprintln(os.Stderr, "try-exclusive:", err)
			return 1
		}
		_ = lk.Close()
		return 0

	case "try-init":
		db, err := Open(ctx, dataDir, Options{})
		if err != nil {
			if errors.Is(err, ErrLockBusy) {
				return exitCodeLockBusy
			}
			fmt.Fprintln(os.Stderr, "try-init:", err)
			return 1
		}
		_ = db.Close()
		return 0

	case "commit-paper":
		libDir := os.Getenv(envLockHelperLib)
		db, err := Open(ctx, dataDir, Options{})
		if err != nil {
			fmt.Fprintln(os.Stderr, "commit-paper Open:", err)
			return 1
		}
		defer db.Close()

		paperID := "0193a7c2-0000-7000-9000-000000000200"
		relPath := "papers/00/" + paperID + "/proc2.pdf"
		absFile := filepath.Join(libDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(absFile), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "commit-paper MkdirAll:", err)
			return 1
		}
		content := []byte("%PDF-1.4\nprocess-2-committed-pdf\n")
		if err := os.WriteFile(absFile, content, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "commit-paper WriteFile:", err)
			return 1
		}
		sum := sha256.Sum256(content)
		sha := hex.EncodeToString(sum[:])

		err = db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers(id, seq, title, added_at, updated_at)
				VALUES (?, 999, 'Process 2 Paper', 3000, 3000)
			`, paperID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES ('att-proc2', ?, 'main', 'managed', ?, 'application/pdf', ?, ?, 3000, 'ok', 3000)
			`, paperID, relPath, sha, len(content)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO notes(id, paper_id, body_md, created_at, updated_at)
				VALUES ('note-proc2', ?, 'Process 2 user note', 3000, 3000)
			`, paperID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO annotations(id, attachment_id, type, text, comment, color, page_index, rects, sort_index, created_at, updated_at)
				VALUES ('ann-proc2', 'att-proc2', 'highlight', 'key finding', 'Process 2 annotation comment', '#ffeb3b', 0, '[{"x":10,"y":20,"w":30,"h":10}]', '00001', 3000, 3000)
			`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO extraction_edits(paper_id, schema_id, path, op, value, schema_version, updated_at)
				VALUES (?, 'paper_card', 'title', 'set', '"Edited by Proc 2"', 1, 3000)
			`, paperID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO paper_docs(attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at)
				VALUES ('att-proc2', ?, ?, 'builtin', '2.0.0', 'cfg1', 'ok', '{}', X'00', 3000)
			`, paperID, sha); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "commit-paper WithTx:", err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		return 2
	}
}

func TestPoolPragmasAndReadWriteSeparation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	const numReadConns = 4
	db, err := Open(ctx, dataDir, Options{MaxReadConns: numReadConns})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Hold multiple distinct connections from the reader pool simultaneously so
	// database/sql cannot reuse a single physical connection.
	conns := make([]*sql.Conn, numReadConns)
	for i := range conns {
		c, err := db.Reader().Conn(ctx)
		if err != nil {
			t.Fatalf("Reader().Conn(%d): %v", i, err)
		}
		conns[i] = c
	}
	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()

	checkConnPragmas := func(name string, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) {
		t.Helper()
		var journalMode string
		if err := q.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("%s PRAGMA journal_mode: %v", name, err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			t.Fatalf("%s journal_mode = %q, want wal", name, journalMode)
		}

		var fk int
		if err := q.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatalf("%s PRAGMA foreign_keys: %v", name, err)
		}
		if fk != 1 {
			t.Fatalf("%s foreign_keys = %d, want 1", name, fk)
		}

		var busyTimeout int
		if err := q.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("%s PRAGMA busy_timeout: %v", name, err)
		}
		if busyTimeout != 5000 {
			t.Fatalf("%s busy_timeout = %d, want 5000", name, busyTimeout)
		}
	}

	for i, c := range conns {
		checkConnPragmas(fmt.Sprintf("reader[%d]", i), c)
	}
	checkConnPragmas("writer", db.Writer())

	// Reader pool must reject writes (query_only=ON).
	if _, err := conns[0].ExecContext(ctx, "INSERT INTO settings(key, value) VALUES ('k', 'v')"); err == nil {
		t.Fatal("expected write on reader connection to fail, got nil")
	}

	// Writer connection enforces foreign keys.
	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO notes(id, paper_id, body_md, created_at, updated_at)
		VALUES ('n1', 'nonexistent-paper', 'hello', 1, 1)
	`)
	if err == nil {
		t.Fatal("expected foreign key violation on writer, got nil")
	}
}

func TestProcessLockMutualExclusionCrossProcess(t *testing.T) {
	ctx := context.Background()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	runChild := func(mode, dataDir string) int {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(),
			envLockHelperMode+"="+mode,
			envLockHelperDir+"="+dataDir,
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		t.Fatalf("exec %s failed unexpectedly: %v (%s)", mode, err, out)
		return -1
	}

	startChild := func(mode, dataDir string) (io.WriteCloser, *exec.Cmd) {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(),
			envLockHelperMode+"="+mode,
			envLockHelperDir+"="+dataDir,
		)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start %s: %v", mode, err)
		}

		ready := make(chan error, 1)
		go func() {
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				ready <- fmt.Errorf("read READY: %w (stderr=%s)", err, stderr.String())
				return
			}
			if strings.TrimSpace(line) != "READY" {
				ready <- fmt.Errorf("unexpected stdout %q (stderr=%s)", line, stderr.String())
				return
			}
			ready <- nil
		}()

		select {
		case err := <-ready:
			if err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				t.Fatalf("child %s not ready: %v", mode, err)
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("timed out waiting for child %s", mode)
		}
		return stdin, cmd
	}

	// Case 1: Parent holds shared lock via Open; child shared succeeds, child exclusive & migrate fail with ErrLockBusy.
	dataDir1 := t.TempDir()
	db, err := Open(ctx, dataDir1, Options{})
	if err != nil {
		t.Fatalf("parent Open: %v", err)
	}
	if code := runChild("try-shared", dataDir1); code != 0 {
		db.Close()
		t.Fatalf("child try-shared while parent holds shared lock: exit=%d, want 0", code)
	}
	if code := runChild("try-exclusive", dataDir1); code != exitCodeLockBusy {
		db.Close()
		t.Fatalf("child try-exclusive while parent holds shared lock: exit=%d, want %d", code, exitCodeLockBusy)
	}
	// Shared lock held on an uninitialized dir blocks child Open from upgrading to exclusive lock for init.
	uninitDir := t.TempDir()
	sharedLk, err := AcquireSharedLock(uninitDir)
	if err != nil {
		db.Close()
		t.Fatalf("AcquireSharedLock uninitDir: %v", err)
	}
	if code := runChild("try-init", uninitDir); code != exitCodeLockBusy {
		_ = sharedLk.Close()
		db.Close()
		t.Fatalf("child try-init while parent holds shared lock: exit=%d, want %d", code, exitCodeLockBusy)
	}
	_ = sharedLk.Close()
	if err := db.Close(); err != nil {
		t.Fatalf("parent Close: %v", err)
	}

	// After parent closes, child exclusive succeeds.
	if code := runChild("try-exclusive", dataDir1); code != 0 {
		t.Fatalf("child try-exclusive after parent Close: exit=%d, want 0", code)
	}

	// Case 2: Child holds exclusive lock; parent Open (shared) and AcquireExclusiveLock fail with ErrLockBusy.
	dataDir2 := t.TempDir()
	stdin, cmd := startChild("hold-exclusive", dataDir2)

	if _, err := Open(ctx, dataDir2, Options{}); !errors.Is(err, ErrLockBusy) {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("parent Open while child holds exclusive lock: err=%v, want ErrLockBusy", err)
	}
	if _, err := AcquireExclusiveLock(dataDir2); !errors.Is(err, ErrLockBusy) {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("parent AcquireExclusiveLock while child holds exclusive lock: err=%v, want ErrLockBusy", err)
	}

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child hold-exclusive Wait: %v", err)
	}

	// Once child releases exclusive lock, parent Open succeeds.
	db2, err := Open(ctx, dataDir2, Options{})
	if err != nil {
		t.Fatalf("parent Open after exclusive lock released: %v", err)
	}
	_ = db2.Close()
}

func TestWatchChangesDetectsOtherConnectionWrites(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dataDir := t.TempDir()
	db, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	changes := db.WatchChanges(ctx, 15*time.Millisecond)

	// Open an independent *sql.DB representing another writer connection/process.
	otherDB, err := sql.Open("sqlite", buildDSN(db.DBPath(), dsnModeReadWrite))
	if err != nil {
		t.Fatalf("sql.Open otherDB: %v", err)
	}
	defer otherDB.Close()

	if _, err := otherDB.ExecContext(ctx, `
		INSERT INTO papers(id, seq, title, added_at, updated_at)
		VALUES ('p-watch-1', 1, 'Watch 1', 1000, 1000)
	`); err != nil {
		t.Fatalf("otherDB insert 1: %v", err)
	}

	select {
	case _, ok := <-changes:
		if !ok {
			t.Fatal("changes channel closed unexpectedly on first write")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WatchChanges after first external write")
	}

	if _, err := otherDB.ExecContext(ctx, `
		INSERT INTO papers(id, seq, title, added_at, updated_at)
		VALUES ('p-watch-2', 2, 'Watch 2', 2000, 2000)
	`); err != nil {
		t.Fatalf("otherDB insert 2: %v", err)
	}

	select {
	case _, ok := <-changes:
		if !ok {
			t.Fatal("changes channel closed unexpectedly on second write")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WatchChanges after second external write")
	}

	// Canceling context closes the returned channel.
	cancel()
	select {
	case _, ok := <-changes:
		if ok {
			// Drain one buffered notification if a tick raced with cancel.
			select {
			case _, ok2 := <-changes:
				if ok2 {
					t.Fatal("expected changes channel to close after cancel")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for changes channel close after cancel")
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for changes channel close")
	}
}

func TestOpenExclusiveLockMutualExclusion(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	// 1. Open with Exclusive: true on an uninitialized dir: initializes DB AND keeps exclusive lock held.
	exclDB, err := Open(ctx, dataDir, Options{Exclusive: true})
	if err != nil {
		t.Fatalf("Open(Exclusive=true) init: %v", err)
	}
	// Concurrent shared Open MUST fail with ErrLockBusy while exclusive DB is open.
	if _, err := Open(ctx, dataDir, Options{}); !errors.Is(err, ErrLockBusy) {
		_ = exclDB.Close()
		t.Fatalf("shared Open while exclusive DB open: err=%v, want ErrLockBusy", err)
	}
	if err := exclDB.Close(); err != nil {
		t.Fatalf("close exclusive DB: %v", err)
	}

	// 2. While a normal shared Open holds armari.lock, Open(Exclusive=true) MUST fail with ErrLockBusy.
	sharedDB, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("shared Open: %v", err)
	}
	if _, err := Open(ctx, dataDir, Options{Exclusive: true}); !errors.Is(err, ErrLockBusy) {
		_ = sharedDB.Close()
		t.Fatalf("Open(Exclusive=true) while shared DB open: err=%v, want ErrLockBusy", err)
	}
	if err := sharedDB.Close(); err != nil {
		t.Fatalf("close shared DB: %v", err)
	}

	// 3. Once shared DB closes, Open(Exclusive=true) succeeds and blocks subsequent opens until Close.
	exclDB2, err := Open(ctx, dataDir, Options{Exclusive: true})
	if err != nil {
		t.Fatalf("Open(Exclusive=true) after shared close: %v", err)
	}
	if _, err := Open(ctx, dataDir, Options{Exclusive: true}); !errors.Is(err, ErrLockBusy) {
		_ = exclDB2.Close()
		t.Fatalf("second Open(Exclusive=true): err=%v, want ErrLockBusy", err)
	}
	if err := exclDB2.Close(); err != nil {
		t.Fatalf("close exclDB2: %v", err)
	}
}
