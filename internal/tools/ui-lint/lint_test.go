package main

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeduplicateAndGroup_CollapsesAcrossStatesAndGroupsByView(t *testing.T) {
	results := []StateAuditResult{
		{
			View:   "library-list",
			Locale: "en",
			Size:   "1280x800",
			Theme:  "light",
			Violations: []RawViolation{
				{Rule: "contrast-text", Severity: "error", Selector: "button.primary", Message: "low contrast", Rect: Rect{X: 10, Y: 10, Width: 50, Height: 24}},
				{Rule: "touch-target-small", Severity: "warn", Selector: "button.tiny", Message: "<24px", Rect: Rect{X: 20, Y: 20, Width: 18, Height: 18}},
			},
		},
		{
			View:   "library-list",
			Locale: "de",
			Size:   "900x700",
			Theme:  "dark",
			Violations: []RawViolation{
				{Rule: "contrast-text", Severity: "error", Selector: "button.primary", Message: "low contrast", Rect: Rect{X: 10, Y: 10, Width: 50, Height: 24}},
			},
		},
		{
			View:   "reader",
			Locale: "ar",
			Size:   "1280x800",
			Theme:  "light",
			Violations: []RawViolation{
				{Rule: "toolbar-hscroll", Severity: "error", Selector: ".reader-toolbar", Message: "overflow", Rect: Rect{X: 0, Y: 34, Width: 900, Height: 36}},
			},
		},
	}

	baseKey := ViolationKey("library-list", "touch-target-small", "button.tiny")
	baseline := map[string]bool{baseKey: true}

	groups, byRule, totalRaw, newViol := DeduplicateAndGroup(results, baseline, "")
	if totalRaw != 4 {
		t.Fatalf("totalRaw = %d, want 4", totalRaw)
	}
	if byRule["contrast-text"] != 2 || byRule["touch-target-small"] != 1 || byRule["toolbar-hscroll"] != 1 {
		t.Fatalf("unexpected byRule counts: %+v", byRule)
	}
	if len(groups) != 2 {
		t.Fatalf("len(groups) = %d, want 2", len(groups))
	}
	if groups[0].View != "library-list" || groups[0].TotalCount != 3 || groups[0].NewCount != 1 {
		t.Fatalf("unexpected library-list group: %+v", groups[0])
	}
	if len(groups[0].Items) != 2 || groups[0].Items[0].Count != 2 || len(groups[0].Items[0].States) != 2 {
		t.Fatalf("expected deduplicated contrast-text count=2 across 2 states, got %+v", groups[0].Items)
	}
	if len(newViol) != 2 {
		t.Fatalf("len(newViol) = %d, want 2", len(newViol))
	}
}

func TestUpdateBaseline_MonotonicShrinkOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "baseline.json")

	k1 := ViolationKey("library-list", "overlap", ".a")
	k2 := ViolationKey("reader", "toolbar-hscroll", ".b")
	seedRep := Report{
		Views: []ViewGroup{
			{
				View: "library-list",
				Items: []DedupViolation{
					{Key: k1, View: "library-list", Rule: "overlap", Selector: ".a", Count: 2, Message: "m1"},
				},
			},
			{
				View: "reader",
				Items: []DedupViolation{
					{Key: k2, View: "reader", Rule: "toolbar-hscroll", Selector: ".b", Count: 1, Message: "m2"},
				},
			},
		},
	}

	if _, err := UpdateBaseline(path, seedRep, true); err != nil {
		t.Fatalf("seed UpdateBaseline failed: %v", err)
	}

	// Adding a new key without seed=true must fail.
	k3 := ViolationKey("settings-general", "contrast-text", ".c")
	growRep := Report{
		Views: append(seedRep.Views, ViewGroup{
			View: "settings-general",
			Items: []DedupViolation{
				{Key: k3, View: "settings-general", Rule: "contrast-text", Selector: ".c", Count: 1, Message: "m3"},
			},
		}),
	}
	if _, err := UpdateBaseline(path, growRep, false); err == nil {
		t.Fatal("expected UpdateBaseline to refuse new violation without --seed-baseline")
	}

	// Shrinking baseline succeeds.
	shrinkRep := Report{
		Views: []ViewGroup{seedRep.Views[0]},
	}
	updated, err := UpdateBaseline(path, shrinkRep, false)
	if err != nil {
		t.Fatalf("shrink UpdateBaseline failed: %v", err)
	}
	if len(updated.Entries) != 1 || updated.Entries[0].Key != k1 {
		t.Fatalf("unexpected shrunk baseline entries: %+v", updated.Entries)
	}
}

func TestCropScreenshot_ClampsBoundsAndScalesDPR(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "full.png")
	dst := filepath.Join(dir, "crops", "out.png")

	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
		}
	}
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// DPR=2: rect (5,5,20,10) with pad=10 -> (-5..35)*2 = (0..70) x (0..50)
	if err := CropScreenshot(src, dst, Rect{X: 5, Y: 5, Width: 20, Height: 10}, 2.0, 10); err != nil {
		t.Fatalf("CropScreenshot: %v", err)
	}
	cf, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	cropped, err := png.Decode(cf)
	if err != nil {
		t.Fatal(err)
	}
	if got := cropped.Bounds().Size(); got != image.Pt(70, 50) {
		t.Fatalf("cropped size = %v, want (70, 50)", got)
	}
}

func TestDownloadArxivCorpus_EnforcesDelayAndValidatesPDF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "Mozilla") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/bad":
			_, _ = w.Write([]byte("<html>not a pdf</html>"))
		default:
			_, _ = w.Write([]byte("%PDF-1.4\n%fake test pdf\n%%EOF\n"))
		}
	}))
	defer srv.Close()

	dstDir := t.TempDir()
	var sleeps []time.Duration
	opts := CorpusDownloadOptions{
		BaseURL:   srv.URL,
		DstDir:    dstDir,
		IDs:       []string{"bad", "1706.03762", "1810.04805", "2005.11401"},
		Count:     2,
		Delay:     1 * time.Second, // must clamp up to >= 3s
		UserAgent: "Mozilla/5.0 (compatible; armari-ui-lint-test/1.0)",
		Sleep: func(d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Fetcher: func(ctx context.Context, urlStr, ua, outPath string) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
			if err != nil {
				return err
			}
			req.Header.Set("User-Agent", ua)
			resp, err := srv.Client().Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return http.ErrAbortHandler
			}
			data, err := os.ReadFile("/dev/null")
			_ = data
			buf := make([]byte, 0, 128)
			tmp := make([]byte, 128)
			for {
				n, rerr := resp.Body.Read(tmp)
				if n > 0 {
					buf = append(buf, tmp[:n]...)
				}
				if rerr != nil {
					break
				}
			}
			return os.WriteFile(outPath, buf, 0o644)
		},
	}

	files, err := DownloadArxivCorpus(context.Background(), opts)
	if err != nil {
		t.Fatalf("DownloadArxivCorpus: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("len(files) = %d, want 2", len(files))
	}
	if len(sleeps) < 2 {
		t.Fatalf("expected sleep calls between requests, got %v", sleeps)
	}
	for _, d := range sleeps {
		if d < 3*time.Second {
			t.Fatalf("sleep duration %v < 3s minimum", d)
		}
	}
}

func TestFormatReportMarkdown_IncludesTopRulesAndViewGroups(t *testing.T) {
	rep := Report{
		RunID:             "test-run",
		GeneratedAt:       "2026-12-06T00:00:00Z",
		Locales:           []string{"en", "de"},
		Sizes:             []string{"1280x800"},
		Themes:            []string{"light"},
		StatesAudited:     4,
		TotalRawCount:     3,
		TotalUniqueCount:  2,
		NewViolationCount: 1,
		BaselineCount:     1,
		ByRuleCounts:      map[string]int{"overlap": 2, "contrast-text": 1},
		Views: []ViewGroup{
			{
				View:       "reader",
				TotalCount: 3,
				NewCount:   1,
				Items: []DedupViolation{
					{Key: "reader | overlap | .a", View: "reader", Rule: "overlap", Selector: ".a", Count: 2, Message: "overlaps", States: []string{"en@1280x800:light"}, CropPath: "crops/abc.png", Baselined: false},
				},
			},
		},
	}
	md := FormatReportMarkdown(rep)
	if !strings.Contains(md, "New violations vs baseline: 1") || !strings.Contains(md, "### reader") || !strings.Contains(md, "[crop](crops/abc.png)") {
		t.Fatalf("unexpected markdown:\n%s", md)
	}
}

func TestDiscoverLocales_AutoDiscoversFromJSONFiles(t *testing.T) {
	dir := t.TempDir()
	localesDir := filepath.Join(dir, "locales")
	if err := os.MkdirAll(localesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"de.json", "en.json", "ja.json", "zh-Hans.json", "zh-Hant.json", "catalog_gen.go"} {
		if err := os.WriteFile(filepath.Join(localesDir, name), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := DiscoverLocales(localesDir)
	if err != nil {
		t.Fatalf("DiscoverLocales: %v", err)
	}
	want := []string{"en", "zh-Hans", "zh-Hant", "ja", "de"}
	if len(got) != len(want) {
		t.Fatalf("DiscoverLocales = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DiscoverLocales[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestSplitNarrow_DropsSizesAlreadyInTheFullMatrix(t *testing.T) {
	sizes, narrow := splitNarrow([]string{"900x700", "640x800"}, []string{"640x800", "460x700"})
	if len(sizes) != 2 {
		t.Fatalf("sizes = %v, want unchanged", sizes)
	}
	if len(narrow) != 1 || narrow[0] != "460x700" {
		t.Fatalf("narrow = %v, want [460x700]", narrow)
	}
}

func TestQueuedJobsParked(t *testing.T) {
	cases := []struct {
		name string
		jobs []queuedJob
		want bool
	}{
		{"empty queue is not parked", nil, false},
		{"first-run pipeline job is pending", []queuedJob{{Kind: "parse.builtin"}}, false},
		{"retrying job is parked", []queuedJob{{Kind: "fetch_pdf", Attempts: 2}}, true},
		{"periodic maintenance is parked", []queuedJob{{Kind: "retraction_check"}, {Kind: "preprint_recheck"}}, true},
		{"one pending job among parked ones", []queuedJob{{Kind: "retraction_check"}, {Kind: "embed"}}, false},
	}
	for _, c := range cases {
		if got := queuedJobsParked(c.jobs); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
