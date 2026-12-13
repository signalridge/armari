package parse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

type stubAuthorizer struct {
	confirmNonLoopback bool
	confirmErr         error
	allowPaper         bool
	allowErr           error
}

func (s *stubAuthorizer) ConfirmNonLoopback(_ context.Context, _ ServiceKind, _ string) (bool, error) {
	return s.confirmNonLoopback, s.confirmErr
}

func (s *stubAuthorizer) AllowPaperToService(_ context.Context, _ ServiceKind, _ string, paperPrivate bool) (bool, error) {
	if s.allowErr != nil {
		return false, s.allowErr
	}
	return s.allowPaper && !paperPrivate, nil
}

type stubProbe struct {
	avail atomic.Bool
	ver   string
	err   error
}

func (p *stubProbe) ProbeHealth(_ context.Context, _ string, _ bool) (bool, string, error) {
	return p.avail.Load(), p.ver, p.err
}

func TestValidateServiceURLAndPrivacyPolicy(t *testing.T) {
	cases := []struct {
		name             string
		url              string
		allowNonLoopback bool
		wantLoopback     bool
		wantErr          error
	}{
		{"localhost", "http://localhost:8070", false, true, nil},
		{"127.0.0.1", "http://127.0.0.1:5001", false, true, nil},
		{"ipv6 loopback", "http://[::1]:8000", false, true, nil},
		{"remote blocked", "https://grobid.example.org", false, false, ErrNonLoopbackUnconfirmed},
		{"remote allowed", "https://grobid.example.org", true, false, nil},
		{"empty", "", false, false, ErrInvalidServiceURL},
		{"bad scheme", "ftp://127.0.0.1:8070", false, false, ErrInvalidServiceURL},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, lb, err := ValidateServiceURL(tc.url, tc.allowNonLoopback)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if lb != tc.wantLoopback {
				t.Fatalf("loopback = %v, want %v", lb, tc.wantLoopback)
			}
		})
	}
}

func TestServiceManagerNonLoopbackConfirmationAndPrivatePapers(t *testing.T) {
	ctx := context.Background()

	// Unconfirmed non-loopback endpoint must be rejected.
	mgr := NewServiceManager(ServiceManagerOptions{
		Authorizer: &stubAuthorizer{confirmNonLoopback: false, allowPaper: true},
	})
	err := mgr.Configure(ctx, ServiceConfig{
		Service: ServiceGROBID,
		URL:     "https://parser.internal.lan:8070",
		Enabled: true,
	})
	if !errors.Is(err, ErrNonLoopbackUnconfirmed) {
		t.Fatalf("Configure unconfirmed remote = %v, want ErrNonLoopbackUnconfirmed", err)
	}

	// Confirmed non-loopback endpoint succeeds, but private papers are still blocked.
	mgrConfirmed := NewServiceManager(ServiceManagerOptions{
		Authorizer: &stubAuthorizer{confirmNonLoopback: true, allowPaper: true},
	})
	if err := mgrConfirmed.Configure(ctx, ServiceConfig{
		Service:   ServiceGROBID,
		URL:       "https://parser.internal.lan:8070",
		Enabled:   true,
		Confirmed: true,
	}); err != nil {
		t.Fatalf("Configure confirmed remote: %v", err)
	}
	if err := mgrConfirmed.CheckSendAllowed(ctx, ServiceGROBID, false); err != nil {
		t.Fatalf("CheckSendAllowed non-private paper: %v", err)
	}
	if err := mgrConfirmed.CheckSendAllowed(ctx, ServiceGROBID, true); !errors.Is(err, ErrPrivatePaperDisallowed) {
		t.Fatalf("CheckSendAllowed private paper = %v, want ErrPrivatePaperDisallowed", err)
	}
}

func TestServiceManagerProbePollingAndCallbacks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			_, _ = w.Write([]byte("0.9.1"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewServiceManager(ServiceManagerOptions{
		PollInterval: 20 * time.Millisecond,
		ProbeTimeout: time.Second,
	})

	doclingStub := &stubProbe{ver: "1.41.0"}
	if err := mgr.RegisterProbe(ServiceDocling, doclingStub); err != nil {
		t.Fatalf("RegisterProbe: %v", err)
	}

	var mu sync.Mutex
	var transitions []ServiceStatus
	mgr.OnStatusChange(func(_, curr ServiceStatus) {
		mu.Lock()
		transitions = append(transitions, curr)
		mu.Unlock()
	})

	if err := mgr.Configure(context.Background(), ServiceConfig{
		Service: ServiceGROBID,
		URL:     srv.URL,
		Enabled: true,
	}); err != nil {
		t.Fatalf("Configure grobid: %v", err)
	}
	if err := mgr.Configure(context.Background(), ServiceConfig{
		Service: ServiceDocling,
		URL:     DefaultDoclingURL,
		Enabled: true,
	}); err != nil {
		t.Fatalf("Configure docling: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Wait for initial probe showing GROBID available and Docling unavailable.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, ok := mgr.Status(ServiceGROBID)
		if ok && st.Available && st.Version == "0.9.1" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	gst, _ := mgr.Status(ServiceGROBID)
	if !gst.Available || gst.Version != "0.9.1" {
		t.Fatalf("GROBID status = %+v, want Available=true Version=0.9.1", gst)
	}

	// Flip Docling probe to available and verify status callback fires.
	doclingStub.avail.Store(true)
	deadline = time.Now().Add(2 * time.Second)
	var dst ServiceStatus
	for time.Now().Before(deadline) {
		dst, _ = mgr.Status(ServiceDocling)
		if dst.Available {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mgr.Stop()

	if !dst.Available || dst.Version != "1.41.0" {
		t.Fatalf("Docling status = %+v, want Available=true Version=1.41.0", dst)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(transitions) == 0 {
		t.Fatalf("expected status change callbacks, got 0")
	}
}

func TestCoordinateConversions(t *testing.T) {
	// Portrait US Letter: 612 x 792, CropBox [0, 0, 612, 792], Rotate = 0.
	// PDF rect [72, 324, 540, 382] (height 792 -> top = 792-382 = 410, bottom = 792-324 = 468).
	box0 := PageBox{
		MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792},
		CropBox:  PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792},
		Rotate:   0,
	}.Normalize()
	got0, err := docjson.FromPDFRect([4]float64{72, 324, 540, 382}, box0.CropBoxArray(), box0.Rotate)
	if err != nil {
		t.Fatalf("FromPDFRect(0): %v", err)
	}
	want0 := model.Rect{72, 410, 540, 468}
	if got0 != want0 {
		t.Fatalf("Rotate=0: got %v, want %v", got0, want0)
	}

	// Cropped + rotated 90 degrees clockwise:
	// MediaBox [0, 0, 612, 792], CropBox [20, 40, 520, 740] (cw=500, ch=700).
	// After 90° clockwise: RotatedWidth=700, RotatedHeight=500.
	// Point (u=100, v=200) -> x=120, y=240 in PDF space -> display (X=200, Y=100).
	box90 := PageBox{
		MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792},
		CropBox:  PDFRect{X1: 20, Y1: 40, X2: 520, Y2: 740},
		Rotate:   90,
	}.Normalize()
	if box90.RotatedWidth != 700 || box90.RotatedHeight != 500 {
		t.Fatalf("box90 size = (%v, %v), want (700, 500)", box90.RotatedWidth, box90.RotatedHeight)
	}
	got90, err := docjson.FromPDFRect([4]float64{120, 240, 220, 340}, box90.CropBoxArray(), box90.Rotate)
	if err != nil {
		t.Fatalf("FromPDFRect(90): %v", err)
	}
	want90 := model.Rect{200, 100, 300, 200}
	if got90 != want90 {
		t.Fatalf("Rotate=90: got %v, want %v", got90, want90)
	}

	// Rotated 180 degrees: cw=500, ch=700.
	// u in [100, 200], v in [200, 300] -> X in [300, 400], Y in [200, 300].
	box180 := PageBox{
		MediaBox: PDFRect{X1: 0, Y1: 0, X2: 500, Y2: 700},
		Rotate:   180,
	}.Normalize()
	got180, err := docjson.FromPDFRect([4]float64{100, 200, 200, 300}, box180.CropBoxArray(), box180.Rotate)
	if err != nil {
		t.Fatalf("FromPDFRect(180): %v", err)
	}
	want180 := model.Rect{300, 200, 400, 300}
	if got180 != want180 {
		t.Fatalf("Rotate=180: got %v, want %v", got180, want180)
	}

	// Rotated 270 degrees: cw=500, ch=700.
	// u in [100, 200], v in [200, 300] -> X = 700 - v in [400, 500], Y = 500 - u in [300, 400].
	box270 := PageBox{
		MediaBox: PDFRect{X1: 0, Y1: 0, X2: 500, Y2: 700},
		Rotate:   270,
	}.Normalize()
	got270, err := docjson.FromPDFRect([4]float64{100, 200, 200, 300}, box270.CropBoxArray(), box270.Rotate)
	if err != nil {
		t.Fatalf("FromPDFRect(270): %v", err)
	}
	want270 := model.Rect{400, 300, 500, 400}
	if got270 != want270 {
		t.Fatalf("Rotate=270: got %v, want %v", got270, want270)
	}

	// Docling BOTTOMLEFT conversion.
	dlRect := docjson.FromBottomLeftRect(72, 324, 540, 382, 792)
	if dlRect != want0 {
		t.Fatalf("FromBottomLeftRect: got %v, want %v", dlRect, want0)
	}

	// MinerU normalized 0..1000 conversion.
	muRect := NormalizedTopLeftToPageRect(600, 800, 100, 250, 500, 750)
	wantMU := model.Rect{60, 200, 300, 600}
	if muRect != wantMU {
		t.Fatalf("NormalizedTopLeftToPageRect: got %v, want %v", muRect, wantMU)
	}
}

func TestReadPDFPageBoxesCropAndRotate(t *testing.T) {
	pdfPath := filepath.Join(t.TempDir(), "crop_rot90.pdf")
	data := buildSyntheticCroppedRotatedPDF("/MediaBox [0 0 612 792] /CropBox [50 60 550 760] /Rotate 90")
	if err := os.WriteFile(pdfPath, data, 0o644); err != nil {
		t.Fatalf("write synthetic pdf: %v", err)
	}

	boxes, err := ReadPDFPageBoxes(pdfPath)
	if err != nil {
		t.Fatalf("ReadPDFPageBoxes: %v", err)
	}
	if len(boxes) != 1 {
		t.Fatalf("len(boxes) = %d, want 1", len(boxes))
	}
	b := boxes[0]
	if b.Rotate != 90 || b.RotatedWidth != 700 || b.RotatedHeight != 500 {
		t.Fatalf("unexpected page box: %+v", b)
	}
	// Baseline at unrotated (x=100, y=600) to (x=319.096, y=616.65)
	// matches the real Docling measurement on crop_rot90.pdf:
	// u in [50, 269.096], v in [540, 556.65] -> Rotate 90 gives X=v, Y=u.
	got, err := docjson.FromPDFRect([4]float64{100, 600, 319.096, 616.65}, b.CropBoxArray(), b.Rotate)
	if err != nil {
		t.Fatalf("FromPDFRect: %v", err)
	}
	want := model.Rect{540, 50, 556.65, 269.096}
	if !approxRect(got, want, 1e-6) {
		t.Fatalf("FromPDFRect on crop_rot90.pdf = %v, want %v", got, want)
	}
}

func buildSyntheticCroppedRotatedPDF(pageAttrs string) []byte {
	stream := "BT /F1 12 Tf 100 600 Td (Test) Tj ET"
	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		fmt.Sprintf("3 0 obj\n<< /Type /Page /Parent 2 0 R %s /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n", pageAttrs),
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(stream), stream),
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, obj := range objs {
		offsets[i] = buf.Len()
		buf.WriteString(obj)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

func TestParserResponseBodyLimits(t *testing.T) {
	ctx := context.Background()
	pdfPath := filepath.Join(t.TempDir(), "sample.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n% minimal\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origGrobid, origDocling, origMinerU := grobidMaxResponseBytes, doclingMaxResponseBytes, mineruMaxResponseBytes
	grobidMaxResponseBytes = 256
	doclingMaxResponseBytes = 256
	mineruMaxResponseBytes = 256
	t.Cleanup(func() {
		grobidMaxResponseBytes = origGrobid
		doclingMaxResponseBytes = origDocling
		mineruMaxResponseBytes = origMinerU
	})

	big200 := bytes.Repeat([]byte("A"), 512)
	big500 := bytes.Repeat([]byte("E"), maxErrorResponseBody*2)

	var statusCode int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		if statusCode == http.StatusOK {
			_, _ = w.Write(big200)
		} else {
			_, _ = w.Write(big500)
		}
	}))
	defer srv.Close()

	g := NewGROBIDParser(GROBIDConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	d := NewDoclingParser(DoclingConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	m := NewMinerUParser(MinerUConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})

	statusCode = http.StatusOK
	if _, err := g.post(ctx, pdfPath, "processFulltextDocument"); !errors.Is(err, ErrParseRejected) {
		t.Fatalf("GROBID oversized 200 err = %v, want ErrParseRejected", err)
	}
	if _, err := d.convertFile(ctx, pdfPath); !errors.Is(err, ErrParseRejected) {
		t.Fatalf("Docling oversized 200 err = %v, want ErrParseRejected", err)
	}
	if _, err := m.parseHTTP(ctx, pdfPath); !errors.Is(err, ErrParseRejected) {
		t.Fatalf("MinerU oversized 200 err = %v, want ErrParseRejected", err)
	}

	statusCode = http.StatusInternalServerError
	for _, tc := range []struct {
		name string
		call func() ([]byte, error)
	}{
		{"grobid", func() ([]byte, error) { return g.post(ctx, pdfPath, "processFulltextDocument") }},
		{"docling", func() ([]byte, error) { return d.convertFile(ctx, pdfPath) }},
		{"mineru", func() ([]byte, error) { return m.parseHTTP(ctx, pdfPath) }},
	} {
		_, err := tc.call()
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s oversized 500 err = %v, want HTTPStatusError(500)", tc.name, err)
		}
		if len(httpErr.Body) > maxErrorResponseBody {
			t.Fatalf("%s error body len = %d, want <= %d", tc.name, len(httpErr.Body), maxErrorResponseBody)
		}
	}
}
