package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func fakeGROBID(t *testing.T, tei []byte) (*httptest.Server, *int) {
	t.Helper()
	headerCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/processHeaderDocument":
			headerCalls++
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(tei)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &headerCalls
}

func TestIdentifyUsesGROBIDHeaderWhenAvailable(t *testing.T) {
	tei, err := os.ReadFile(filepath.Join("..", "..", "domain", "parse", "testdata", "external", "header-doi-arxiv.grobid.tei.xml"))
	if err != nil {
		t.Fatal(err)
	}
	srv, calls := fakeGROBID(t, tei)
	pdf := filepath.Join(t.TempDir(), "p.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := parse.NewServiceManager(parse.ServiceManagerOptions{HTTPClient: srv.Client()})
	ctx := context.Background()
	if err := mgr.Configure(ctx, parse.ServiceConfig{Service: parse.ServiceGROBID, URL: srv.URL, Enabled: true, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	d := Deps{ServiceMgr: mgr, Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))}

	// Enabled but not yet probed: not available, so no hook and no request.
	if hp := d.grobidHeaderParser(ctx, model.Paper{}); hp != nil {
		t.Fatal("hook returned before GROBID was probed available")
	}
	if _, err := mgr.Probe(ctx, parse.ServiceGROBID); err != nil {
		t.Fatal(err)
	}
	hp := d.grobidHeaderParser(ctx, model.Paper{})
	if hp == nil {
		t.Fatal("no header parser for an available GROBID")
	}
	clue, err := hp.ParseHeader(ctx, pdf)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("header calls = %d, want 1", *calls)
	}
	if clue.Title != "Attention Is All You Need" || clue.DOI != "10.48550/arXiv.1706.03762" ||
		clue.ArXivID != "arXiv:1706.03762v7" || clue.Year != 2017 ||
		len(clue.Authors) != 2 || clue.Authors[0] != "Ashish Vaswani" {
		t.Fatalf("clue = %+v", clue)
	}
}

func TestIdentifySkipsGROBIDHeaderWhenDisabled(t *testing.T) {
	d := Deps{ServiceMgr: parse.NewServiceManager(parse.ServiceManagerOptions{})}
	if hp := d.grobidHeaderParser(context.Background(), model.Paper{}); hp != nil {
		t.Fatal("hook returned with GROBID not configured")
	}
	if hp := (Deps{}).grobidHeaderParser(context.Background(), model.Paper{}); hp != nil {
		t.Fatal("hook returned without a service manager")
	}
}
