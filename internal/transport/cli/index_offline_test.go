package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/transport/cli"
)

func seedOfflineCLILibrary(t *testing.T) (dataDir, libDir string) {
	t.Helper()
	ctx := context.Background()
	dataDir = t.TempDir()
	libDir = filepath.Join(dataDir, "files")

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	sampleSrc := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	raw, err := os.ReadFile(sampleSrc)
	if err != nil {
		t.Fatalf("read sample pdf: %v", err)
	}
	sum := sha256.Sum256(raw)
	sha := hex.EncodeToString(sum[:])

	pdf1 := filepath.Join(libDir, "p1", "main.pdf")
	pdf2 := filepath.Join(libDir, "p2", "icassp.pdf")
	for _, dst := range []string{pdf1, pdf2} {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			t.Fatalf("write pdf: %v", err)
		}
	}

	now := int64(1700000000000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers(id, seq, status, type, title, year, venue, venue_short, doi, added_at, updated_at)
			VALUES
				('p1', 1, 'ok', 'conference', 'NeurIPS Paper', 2025, 'NeurIPS 2025', 'NeurIPS', '10.1000/n1', ?, ?),
				('p2', 2, 'ok', 'conference', 'ICASSP Paper', 2025, 'IEEE ICASSP 2025', 'ICASSP', '10.1000/i2', ?, ?)
		`, now, now, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES
				('a1', 'p1', 'main', 'managed', 'p1/main.pdf', 'application/pdf', ?, ?, ?, 0, 0, 'ok', ?),
				('a2', 'p2', 'main', 'managed', 'p2/icassp.pdf', 'application/pdf', ?, ?, ?, 0, 0, 'ok', ?)
		`, sha, len(raw), now, now, sha, len(raw), now, now)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded db: %v", err)
	}
	return dataDir, libDir
}

func TestCLIIndexRebuildOffline_AndDaemonRefusal(t *testing.T) {
	ctx := context.Background()
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	dataDir, libDir := seedOfflineCLILibrary(t)
	rtDir := t.TempDir()

	// 1. Offline-only flags without --offline are rejected cleanly.
	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--json", "index", "rebuild", "--exclude-venue", "ICASSP"})
	if code == 0 || !strings.Contains(errBuf.String(), "requires --offline") {
		t.Fatalf("expected offline flag guard error, code=%d stderr=%s", code, errBuf.String())
	}

	// 2. Offline parallel rebuild with --exclude-venue ICASSP --workers 2 --semantic=false.
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{
		"--data", dataDir,
		"--library-dir", libDir,
		"--runtime-dir", rtDir,
		"--json",
		"index", "rebuild",
		"--offline",
		"--exclude-venue", "ICASSP,TASLP",
		"--workers", "2",
		"--semantic=false",
	})
	if code != 0 {
		t.Fatalf("offline rebuild exit=%d stderr=%s", code, errBuf.String())
	}
	var rep resident.OfflineRebuildReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode offline rebuild JSON %q: %v", out.String(), err)
	}
	if rep.ParsedOK != 1 || rep.SkippedExcluded != 1 || rep.SemanticEnabled {
		t.Fatalf("unexpected CLI offline rebuild report: %+v", rep)
	}

	// 3. Offline rebuild with --drop-derived re-parses both papers when no venue excluded.
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{
		"--data", dataDir,
		"--library-dir", libDir,
		"--runtime-dir", rtDir,
		"--json",
		"index", "rebuild",
		"--offline",
		"--drop-derived",
		"--workers", "2",
	})
	if code != 0 {
		t.Fatalf("offline drop-derived exit=%d stderr=%s", code, errBuf.String())
	}
	var repDrop resident.OfflineRebuildReport
	if err := json.Unmarshal(out.Bytes(), &repDrop); err != nil {
		t.Fatalf("decode drop-derived JSON: %v", err)
	}
	if repDrop.ParsedOK != 2 || !repDrop.DroppedDerived {
		t.Fatalf("unexpected drop-derived report: %+v", repDrop)
	}

	// 4. Start a live daemon on rtDir -> offline rebuild MUST refuse with conflict error.
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: daemon.InvokerFunc(func(_ context.Context, _ daemon.Caller, _ string, _ []byte) ([]byte, error) {
			return []byte(`{}`), nil
		}),
	})
	if err != nil {
		t.Fatalf("daemon.NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("daemon Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
		Invoker: cli.InvokerFunc(func(context.Context, op.Caller, string, []byte) ([]byte, error) {
			t.Fatal("offline rebuild must never invoke online daemon")
			return nil, nil
		}),
	}, []string{
		"--data", dataDir,
		"--runtime-dir", rtDir,
		"--json",
		"index", "rebuild",
		"--offline",
	})
	if code == 0 || !strings.Contains(errBuf.String(), "resident daemon is currently running") {
		t.Fatalf("expected daemon-active refusal, code=%d stderr=%s", code, errBuf.String())
	}
}

func TestCLILibrarySyncOrganized(t *testing.T) {
	ctx := context.Background()
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	dataDir, libDir := seedOfflineCLILibrary(t)
	rtDir := t.TempDir()
	orgDir := t.TempDir()

	sampleSrc := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	raw, err := os.ReadFile(sampleSrc)
	if err != nil {
		t.Fatalf("read sample pdf: %v", err)
	}
	orgPDF := filepath.Join(orgDir, "n1.pdf")
	if err := os.WriteFile(orgPDF, raw, 0o644); err != nil {
		t.Fatalf("write org pdf: %v", err)
	}
	csvPath := filepath.Join(orgDir, "organized.csv")
	if err := os.WriteFile(csvPath, []byte("doi,file_path\n10.1000/n1,n1.pdf\n"), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{
		"--data", dataDir,
		"--library-dir", libDir,
		"--runtime-dir", rtDir,
		"--json",
		"library", "sync-organized",
		"--csv", csvPath,
		"--link-mode", "linked",
	})
	if code != 0 {
		t.Fatalf("library sync-organized exit=%d stderr=%s", code, errBuf.String())
	}
	var rep resident.OrganizedSyncReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode sync-organized JSON %q: %v", out.String(), err)
	}
	if rep.Matched != 1 || rep.Updated != 1 || rep.Unchanged != 0 {
		t.Fatalf("unexpected first sync-organized report: %+v", rep)
	}

	// Second run is idempotent (unchanged=1, updated=0).
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{
		"--data", dataDir,
		"--library-dir", libDir,
		"--runtime-dir", rtDir,
		"--json",
		"library", "sync-organized",
		"--csv", csvPath,
		"--link-mode", "linked",
	})
	if code != 0 {
		t.Fatalf("second sync-organized exit=%d stderr=%s", code, errBuf.String())
	}
	var rep2 resident.OrganizedSyncReport
	if err := json.Unmarshal(out.Bytes(), &rep2); err != nil {
		t.Fatalf("decode second sync-organized JSON: %v", err)
	}
	if rep2.Unchanged != 1 || rep2.Updated != 0 {
		t.Fatalf("expected idempotent second sync-organized run, got %+v", rep2)
	}
}

func TestCLIOfflineTargetRejectsAmbiguousMultiLibraryWithoutFlag(t *testing.T) {
	ctx := context.Background()
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	dataDir := t.TempDir()
	rtDir := t.TempDir()
	libA := filepath.Join(dataDir, "libraries", "lib-a")
	libB := filepath.Join(dataDir, "libraries", "lib-b")
	for _, dir := range []string{libA, libB} {
		db, err := store.Open(ctx, dir, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}

	dev, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Library A",
		DBPath:        filepath.Join(libA, "armari.db"),
		AttachmentDir: filepath.Join(libA, "files"),
	}); err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	if _, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "Library B",
		DBPath:        filepath.Join(libB, "armari.db"),
		AttachmentDir: filepath.Join(libB, "files"),
	}); err != nil {
		_ = dev.Close()
		t.Fatal(err)
	}
	_ = dev.Close()

	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &out,
		Stderr:   &errBuf,
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--json", "index", "rebuild", "--offline"})
	if code == 0 || !strings.Contains(errBuf.String(), "--library") {
		t.Fatalf("P2-5: expected ambiguous multi-library error requiring --library, got code=%d stderr=%s", code, errBuf.String())
	}
}
