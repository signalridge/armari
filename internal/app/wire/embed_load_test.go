package wire_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

// buildDerivedSamplePDF creates a valid PDF based on testdata/pdf/sample_paper.pdf
// with a unique embedded comment/trailer token so every generated document has a
// distinct SHA-256 and parses cleanly through the real PDF pipeline.
func buildDerivedSamplePDF(t *testing.T, basePDF []byte, docNum int) []byte {
	t.Helper()
	marker := fmt.Sprintf("\n%% armari-load-doc-%04d\n", docNum)
	idx := bytes.LastIndex(basePDF, []byte("%%EOF"))
	if idx < 0 {
		out := append([]byte(nil), basePDF...)
		return append(out, []byte(marker)...)
	}
	var buf bytes.Buffer
	buf.Write(basePDF[:idx])
	buf.WriteString(marker)
	buf.Write(basePDF[idx:])
	return buf.Bytes()
}

func startFastEmbedServer(t *testing.T, delay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fileSizeIfExists(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func TestKill9MidRunRecovery(t *testing.T) {
	if os.Getenv("ARMARI_SCHED_KILL9_HELPER") == "1" {
		runKill9Helper(t)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	libDir := filepath.Join(dir, "lib")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const numDocs = 80
	const chunksPerDoc = 4

	// Start child's own slow embed server so jobs stay visibly in 'running' state when killed.
	// Note: child will print "INFLIGHT <done> <running>" once jobs are mid-flight.
	const parentUnusedDelay = 12 * time.Millisecond
	srv := startFastEmbedServer(t, parentUnusedDelay)

	// Pre-seed papers and chunks in parent before launching worker child.
	cSeed, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	applyTestConfig(t, ctx, cSeed, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := cSeed.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	var modelID string
	_ = cSeed.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&modelID)

	var totalChunks int
	for i := 0; i < numDocs; i++ {
		p := model.Paper{
			Status:      model.StatusOK,
			Type:        "article",
			Title:       fmt.Sprintf("Kill9 Recovery Paper %03d", i),
			CitationKey: fmt.Sprintf("k2026p%03d", i),
		}
		if err := cSeed.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		if err := cSeed.DB.WithTx(ctx, func(tx *sql.Tx) error {
			for j := 0; j < chunksPerDoc; j++ {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count)
					VALUES (?, 'text', '1 Intro', ?, ?, 8)
				`, p.ID, j, fmt.Sprintf("doc %d chunk %d crash recovery text", i, j)); err != nil {
					return err
				}
				totalChunks++
			}
			return cSeed.EnqueueEmbedTx(ctx, tx, wire.EmbedJobArgs{PaperID: p.ID, ModelID: modelID}, sched.PriorityBackground)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cSeed.Close(ctx); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	// Launch child subprocess that runs Sched until killed mid-run with SIGKILL (kill -9).
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestKill9MidRunRecovery$", "-test.v")
	cmd.Env = append(os.Environ(),
		"ARMARI_SCHED_KILL9_HELPER=1",
		"ARMARI_SCHED_DATA_DIR="+dataDir,
		"ARMARI_SCHED_LIB_DIR="+libDir,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	scanner := bufio.NewScanner(stdout)
	killedMidRun := false
	for scanner.Scan() {
		line := scanner.Text()
		if val, ok := strings.CutPrefix(line, "INFLIGHT "); ok {
			parts := strings.Fields(val)
			if len(parts) == 2 {
				doneCount, _ := strconv.Atoi(parts[0])
				runningCount, _ := strconv.Atoi(parts[1])
				if doneCount >= 10 && runningCount >= 1 && doneCount < numDocs-10 {
					if err := cmd.Process.Kill(); err != nil {
						t.Fatalf("Process.Kill: %v", err)
					}
					killedMidRun = true
					break
				}
			}
		}
	}
	_ = stdout.Close()
	waitErr := cmd.Wait()
	if !killedMidRun {
		t.Fatalf("child finished before mid-run kill-9 could fire (waitErr=%v)", waitErr)
	}
	if waitErr == nil {
		t.Fatalf("expected non-zero exit after Process.Kill")
	}

	// Re-open in a fresh Container: RescueOnStartup must recover all interrupted/running jobs.
	cRecovered, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatalf("Open recover: %v", err)
	}
	defer cRecovered.Close(context.Background())

	var beforeAvailable, beforeRunning, beforeCompleted int
	_ = cRecovered.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'available'`).Scan(&beforeAvailable)
	_ = cRecovered.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'running'`).Scan(&beforeRunning)
	_ = cRecovered.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'completed'`).Scan(&beforeCompleted)
	t.Logf("After kill-9 (before RescueOnStartup): completed=%d, running=%d, available=%d", beforeCompleted, beforeRunning, beforeAvailable)
	if beforeRunning == 0 {
		t.Fatalf("expected >= 1 running job at kill-9 moment so RescueOnStartup is exercised")
	}

	applyTestConfig(t, ctx, cRecovered, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := cRecovered.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	if err := cRecovered.StartSched(ctx); err != nil {
		t.Fatalf("StartSched recover: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		var completed int
		if err := cRecovered.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'completed'`).Scan(&completed); err != nil {
			t.Fatal(err)
		}
		if completed == numDocs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for recovered jobs: completed=%d/%d", completed, numDocs)
		}
		time.Sleep(30 * time.Millisecond)
	}

	var embCount, distinctChunks int
	if err := cRecovered.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT chunk_id) FROM embeddings`).Scan(&embCount, &distinctChunks); err != nil {
		t.Fatal(err)
	}
	if embCount != totalChunks || distinctChunks != totalChunks {
		t.Fatalf("post-recovery embeddings mismatch: count=%d distinct=%d want=%d", embCount, distinctChunks, totalChunks)
	}
	t.Logf("Post-recovery verified: %d/%d chunks embedded, 0 lost, 0 duplicated", embCount, totalChunks)
}

func runKill9Helper(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dataDir := os.Getenv("ARMARI_SCHED_DATA_DIR")
	libDir := os.Getenv("ARMARI_SCHED_LIB_DIR")

	var done atomic.Int32
	var inHTTP atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inHTTP.Add(1)
		defer inHTTP.Add(-1)
		if done.Load() >= 10 {
			// Hold in-flight while parent observes INFLIGHT and fires SIGKILL.
			fmt.Printf("INFLIGHT %d %d\n", done.Load(), inHTTP.Load())
			time.Sleep(5 * time.Second)
			return
		}
		time.Sleep(10 * time.Millisecond)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeOpenAIEmbedResp(req.Input))
	}))
	defer srv.Close()

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatalf("helper wire.Open: %v", err)
	}
	defer c.Close(context.Background())

	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("helper ReconfigureEmbedding: %v", err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("helper StartSched: %v", err)
	}

	for {
		var cnt int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'completed'`).Scan(&cnt)
		done.Store(int32(cnt))
		if cnt >= 80 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLoadSchedRealPDFs(t *testing.T) {
	if os.Getenv("ARMARI_LOADTEST") != "1" {
		t.Skip("set ARMARI_LOADTEST=1 to run multi-hundred PDF load test")
	}

	const numDocs = 250
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	basePDFPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	basePDF, err := os.ReadFile(basePDFPath)
	if err != nil {
		t.Fatalf("read sample_paper.pdf: %v", err)
	}

	srv := startFastEmbedServer(t, 2*time.Millisecond)
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	libDir := filepath.Join(dir, "lib")
	pdfDir := filepath.Join(dir, "pdfs")
	if err := os.MkdirAll(pdfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	pdfPaths := make([]string, numDocs)
	for i := 0; i < numDocs; i++ {
		p := filepath.Join(pdfDir, fmt.Sprintf("paper_%04d.pdf", i))
		if err := os.WriteFile(p, buildDerivedSamplePDF(t, basePDF, i), 0o600); err != nil {
			t.Fatal(err)
		}
		pdfPaths[i] = p
	}

	var eventBatches atomic.Int64
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnJobsProgress: func(wire.JobsProgressEvent) {
				eventBatches.Add(1)
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	startRSS, _ := readProcessRSS(t)
	start := time.Now()

	impBatch, err := importTestFilesViaOps(t, ctx, c, pdfPaths, model.LinkManaged)
	if err != nil {
		t.Fatalf("import.file: %v", err)
	}
	if impBatch.Imported != numDocs || impBatch.Failed != 0 {
		t.Fatalf("import.file: imported=%d failed=%d", impBatch.Imported, impBatch.Failed)
	}
	importElapsed := time.Since(start)

	// Wait for parse.builtin -> chunk -> embed (all on River sched) to complete for all 250 PDFs.
	deadline := time.Now().Add(90 * time.Second)
	for {
		var chunkDone, embedDone int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ? AND state = 'completed'`, model.JobChunk).Scan(&chunkDone)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ? AND state = 'completed'`, model.JobEmbed).Scan(&embedDone)
		if chunkDone == numDocs && embedDone == numDocs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d docs: chunkDone=%d embedDone=%d", numDocs, chunkDone, embedDone)
		}
		time.Sleep(50 * time.Millisecond)
	}

	totalElapsed := time.Since(start)
	endRSS, peakRSS := readProcessRSS(t)

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	var chunkRows, embRows int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunkRows)
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings`).Scan(&embRows)

	dbSize := fileSizeIfExists(filepath.Join(dataDir, "armari.db"))
	walSize := fileSizeIfExists(filepath.Join(dataDir, "armari.db-wal"))

	if chunkRows == 0 || embRows != chunkRows {
		t.Fatalf("expected every chunk embedded: chunks=%d embeddings=%d", chunkRows, embRows)
	}

	t.Logf("LOAD TEST (%d real PDFs via sample_paper.pdf):", numDocs)
	t.Logf("  import_time=%s, total_index_time=%s (%.2f docs/s, %.2f chunks/s)",
		importElapsed.Round(time.Millisecond),
		totalElapsed.Round(time.Millisecond),
		float64(numDocs)/totalElapsed.Seconds(),
		float64(chunkRows)/totalElapsed.Seconds(),
	)
	t.Logf("  chunks=%d, embeddings=%d, progress_batches=%d", chunkRows, embRows, eventBatches.Load())
	t.Logf("  rss_start=%.2f MiB, rss_end=%.2f MiB, rss_peak=%.2f MiB, heap_alloc=%.2f MiB",
		float64(startRSS)/(1<<20), float64(endRSS)/(1<<20), float64(peakRSS)/(1<<20), float64(mem.HeapAlloc)/(1<<20),
	)
	t.Logf("  db_size=%.2f MiB, wal_size=%.2f MiB, total_db=%.2f MiB",
		float64(dbSize)/(1<<20), float64(walSize)/(1<<20), float64(dbSize+walSize)/(1<<20),
	)
}

func TestLoadSchedEmbedOnly(t *testing.T) {
	if os.Getenv("ARMARI_LOADTEST") != "1" {
		t.Skip("set ARMARI_LOADTEST=1 to run 300-doc sched-only load test")
	}

	const numDocs = 300
	const chunksPerDoc = 4
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srv := startFastEmbedServer(t, 0)
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	libDir := filepath.Join(dir, "lib")

	var eventBatches atomic.Int64
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnJobsProgress: func(wire.JobsProgressEvent) {
				eventBatches.Add(1)
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "text-embedding-3-small",
		"services.embedding.dim":      256,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	var modelID string
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM embedding_models WHERE active = 1`).Scan(&modelID)

	for i := 0; i < numDocs; i++ {
		p := model.Paper{
			Status:      model.StatusOK,
			Type:        "article",
			Title:       fmt.Sprintf("Sched Load Paper %04d", i),
			CitationKey: fmt.Sprintf("l2026s%04d", i),
		}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			for j := 0; j < chunksPerDoc; j++ {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO chunks(paper_id, kind, section_path, ordinal, text, token_count)
					VALUES (?, 'text', '1 Intro', ?, ?, 8)
				`, p.ID, j, fmt.Sprintf("load doc %d chunk %d embedding benchmark", i, j)); err != nil {
					return err
				}
			}
			return c.EnqueueEmbedTx(ctx, tx, wire.EmbedJobArgs{PaperID: p.ID, ModelID: modelID}, sched.PriorityBackground)
		}); err != nil {
			t.Fatal(err)
		}
	}

	startRSS, _ := readProcessRSS(t)
	start := time.Now()
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(60 * time.Second)
	for {
		var completed int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = 'embed' AND state = 'completed'`).Scan(&completed)
		if completed == numDocs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d embed jobs: completed=%d", numDocs, completed)
		}
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(start)
	endRSS, peakRSS := readProcessRSS(t)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	var embRows int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings`).Scan(&embRows)
	wantRows := numDocs * chunksPerDoc
	if embRows != wantRows {
		t.Fatalf("embeddings = %d, want %d", embRows, wantRows)
	}

	dbSize := fileSizeIfExists(filepath.Join(dataDir, "armari.db"))
	walSize := fileSizeIfExists(filepath.Join(dataDir, "armari.db-wal"))

	t.Logf("LOAD TEST (300 docs / 1200 chunks, sched+River only):")
	t.Logf("  elapsed=%s (%.2f docs/s, %.2f chunks/s)",
		elapsed.Round(time.Millisecond),
		float64(numDocs)/elapsed.Seconds(),
		float64(wantRows)/elapsed.Seconds(),
	)
	t.Logf("  progress_batches=%d (coalesced from %d jobs)", eventBatches.Load(), numDocs)
	t.Logf("  rss_start=%.2f MiB, rss_end=%.2f MiB, rss_peak=%.2f MiB, heap_alloc=%.2f MiB",
		float64(startRSS)/(1<<20), float64(endRSS)/(1<<20), float64(peakRSS)/(1<<20), float64(mem.HeapAlloc)/(1<<20),
	)
	t.Logf("  db_size=%.2f MiB, wal_size=%.2f MiB, total_db=%.2f MiB",
		float64(dbSize)/(1<<20), float64(walSize)/(1<<20), float64(dbSize+walSize)/(1<<20),
	)
}
