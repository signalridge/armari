package scrape

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/pdftext"
)

func testTimeoutContext(t *testing.T, fallback time.Duration) context.Context {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		d := time.Until(deadline)
		if d > 500*time.Millisecond {
			d -= 250 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), d)
		t.Cleanup(cancel)
		return ctx
	}
	ctx, cancel := context.WithTimeout(context.Background(), fallback)
	t.Cleanup(cancel)
	return ctx
}

func readProcessRSSKB(t *testing.T) int64 {
	t.Helper()
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Fatalf("ps rss: %v", err)
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatalf("parse rss %q: %v", strings.TrimSpace(string(out)), err)
	}
	return kb
}

func readProcessFootprintKB(t *testing.T) int64 {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return readProcessRSSKB(t)
	}
	out, err := exec.Command("footprint", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return -1
	}
	re := regexp.MustCompile(`Footprint:\s+([0-9.]+)\s+(B|KB|MB|GB)`)
	m := re.FindStringSubmatch(string(out))
	if len(m) != 3 {
		return -1
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	switch m[2] {
	case "B":
		return int64(val / 1024)
	case "KB":
		return int64(val)
	case "MB":
		return int64(val * 1024)
	case "GB":
		return int64(val * 1024 * 1024)
	}
	return -1
}

// E2E #4: After PDFium becomes idle and releases its WASM runtime, heap/OS
// memory must drop promptly back near baseline instead of holding ~300 MB,
// while still allowing re-acquisition afterwards (I5).
func TestFixPipeline_E2E4_IdlePDFiumReleasesMemoryAndReacquires(t *testing.T) {
	ctx := testTimeoutContext(t, 30*time.Second)

	released := make(chan struct{}, 1)
	ext := NewIdlePDFium(50 * time.Millisecond)
	ext.onIdleReleased = func() {
		select {
		case released <- struct{}{}:
		default:
		}
	}
	defer func() { _ = ext.Close() }()

	var msBase, msPeak, msIdle runtime.MemStats
	runtime.ReadMemStats(&msBase)
	baseRSSKB := readProcessRSSKB(t)
	baseFootKB := readProcessFootprintKB(t)

	res, err := Identify(ctx, ext, samplePDFPath(t), IdentifyOptions{})
	if err != nil {
		t.Fatalf("Identify 1: %v", err)
	}
	if !res.HasTextLayer {
		t.Fatalf("expected text layer")
	}
	runtime.ReadMemStats(&msPeak)
	peakRSSKB := readProcessRSSKB(t)
	peakFootKB := readProcessFootprintKB(t)

	select {
	case <-released:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for IdlePDFium idle release")
	}
	if ext.Active() {
		t.Fatalf("expected IdlePDFium to be inactive after idle release")
	}

	runtime.ReadMemStats(&msIdle)
	idleRSSKB := readProcessRSSKB(t)
	idleFootKB := readProcessFootprintKB(t)

	t.Logf("HeapInuse: baseline=%.1f MB -> peak=%.1f MB -> afterIdle=%.1f MB (HeapAlloc=%.1f MB, HeapReleased=%.1f MB)",
		float64(msBase.HeapInuse)/(1<<20),
		float64(msPeak.HeapInuse)/(1<<20),
		float64(msIdle.HeapInuse)/(1<<20),
		float64(msIdle.HeapAlloc)/(1<<20),
		float64(msIdle.HeapReleased)/(1<<20),
	)
	t.Logf("OS memory: footprint baseline=%.1f MB -> peak=%.1f MB -> afterIdle=%.1f MB (ps rss: baseline=%.1f MB -> peak=%.1f MB -> afterIdle=%.1f MB)",
		float64(baseFootKB)/1024.0,
		float64(peakFootKB)/1024.0,
		float64(idleFootKB)/1024.0,
		float64(baseRSSKB)/1024.0,
		float64(peakRSSKB)/1024.0,
		float64(idleRSSKB)/1024.0,
	)

	peakInuse := float64(msPeak.HeapInuse) / (1 << 20)
	idleInuse := float64(msIdle.HeapInuse) / (1 << 20)
	if peakInuse > 50 && idleInuse > peakInuse*0.25 {
		t.Fatalf("expected HeapInuse to drop below 25%% of peak after idle release: peak=%.1f MB afterIdle=%.1f MB", peakInuse, idleInuse)
	}
	// The OS footprint depends on system-wide memory pressure and on other
	// test processes, so it is asserted only on request (make memtest).
	if os.Getenv("ARMARI_MEMTEST") == "1" && peakFootKB > 0 && idleFootKB > 0 && !raceDetectorEnabled {
		peakDeltaMB := float64(peakFootKB-baseFootKB) / 1024.0
		idleDeltaMB := float64(idleFootKB-baseFootKB) / 1024.0
		if peakDeltaMB > 50 && idleDeltaMB > peakDeltaMB*0.40 {
			t.Fatalf("expected OS footprint spike to drop below 40%% after idle release: baseline=%.1f MB peak=%.1f MB afterIdle=%.1f MB",
				float64(baseFootKB)/1024.0, float64(peakFootKB)/1024.0, float64(idleFootKB)/1024.0)
		}
	}

	// Verify re-acquisition still works after idle memory release (I5).
	res2, err := Identify(ctx, ext, samplePDFPath(t), IdentifyOptions{})
	if err != nil {
		t.Fatalf("Identify 2 (re-acquire): %v", err)
	}
	if res2.PageCount != res.PageCount {
		t.Fatalf("PageCount mismatch on re-acquire: %d vs %d", res2.PageCount, res.PageCount)
	}
}

func TestFixPipeline_E2E5_IdentifyLocalAuthorsAndYearHeuristics(t *testing.T) {
	// 1. Metadata /Author fallback when page-1 has no clear author line, ignoring junk.
	resMeta := IdentifyFromPage("scan.pdf", pdftext.Page{
		Number: 1,
		Text:   "A Paper Title\nAbstract: Body without extractable author lines from 1998 study.",
		Lines: []pdftext.Line{
			{Text: "A Paper Title", FontSize: 18},
			{Text: "Abstract: Body without extractable author lines.", FontSize: 10},
		},
	}, pdftext.DocumentMetadata{Author: "Alice Smith", Subject: "Proceedings of NeurIPS 2023"}, 4)
	if len(resMeta.BestCreators()) != 1 || resMeta.BestCreators()[0].Family != "Smith" || resMeta.BestCreators()[0].Given != "Alice" {
		t.Fatalf("expected /Author fallback Alice Smith, got %+v", resMeta.BestCreators())
	}
	if resMeta.BestYear() != 2023 {
		t.Fatalf("expected Year=2023 from conference header in Subject, got %d", resMeta.BestYear())
	}

	// 2. Page-1 superscript markers and multiple authors override partial /Author.
	resPage1 := IdentifyFromPage("paper.pdf", pdftext.Page{
		Number: 1,
		Text:   "Deep Retrieval\nAlice Smith1, Bob Jones2*\n1 Stanford University\nAbstract: We propose...",
		Lines: []pdftext.Line{
			{Text: "Deep Retrieval", FontSize: 20},
			{Text: "Alice Smith1, Bob Jones2*", FontSize: 12},
			{Text: "1 Stanford University", FontSize: 10},
			{Text: "Abstract: We propose...", FontSize: 10},
		},
	}, pdftext.DocumentMetadata{Author: "Alice Smith"}, 8)
	creators := resPage1.BestCreators()
	if len(creators) != 2 || creators[0].Family != "Smith" || creators[1].Family != "Jones" {
		t.Fatalf("expected 2 page-1 creators [Smith, Jones], got %+v", creators)
	}

	// 3. Single "Family, Given" in /Author must NOT be split into two authors.
	resComma := IdentifyFromPage("single.pdf", pdftext.Page{Number: 1, Text: "Title\nAbstract: No authors."}, pdftext.DocumentMetadata{Author: "Vaswani, Ashish"}, 2)
	if cr := resComma.BestCreators(); len(cr) != 1 || cr[0].Family != "Vaswani" || cr[0].Given != "Ashish" {
		t.Fatalf("expected single creator Vaswani, Ashish, got %+v", cr)
	}

	// 4. Reject boilerplate software strings like Microsoft Word / Unknown.
	resJunk := IdentifyFromPage("junk.pdf", pdftext.Page{Number: 1, Text: "Title\nAbstract: Body mentioning 2019."}, pdftext.DocumentMetadata{Author: "Microsoft Word"}, 2)
	if len(resJunk.BestCreators()) != 0 {
		t.Fatalf("expected junk /Author filtered out, got %+v", resJunk.BestCreators())
	}
	if resJunk.BestYear() != 0 {
		t.Fatalf("expected unreliable body year 0, got %d", resJunk.BestYear())
	}
}
