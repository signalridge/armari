package parse

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestStaticServiceCapabilitiesPerEngine(t *testing.T) {
	g := StaticServiceCapabilities(ServiceGROBID, "", "0.8.2", PaddleOCROptions{})
	if !slices.Contains(g.Provides, CapReferences) || !slices.Contains(g.Provides, CapMetadata) || g.Coords != CoordsSentence || slices.Contains(g.Provides, CapFormulasLaTeX) {
		t.Fatalf("grobid = %+v", g)
	}
	d := StaticServiceCapabilities(ServiceDocling, "", "", PaddleOCROptions{})
	if slices.Contains(d.Provides, CapReferences) || !slices.Contains(d.Provides, CapTables) || d.Coords != CoordsBlock {
		t.Fatalf("docling = %+v", d)
	}
	// MinerU grows with its line: code arrives in 2.5, charts in 3.x, the cloud has both.
	for ver, want := range map[string][2]bool{"2.1.0": {false, false}, "2.5.4": {true, false}, "3.0.1": {true, true}} {
		m := StaticServiceCapabilities(ServiceMinerU, "", ver, PaddleOCROptions{})
		if slices.Contains(m.Provides, CapCode) != want[0] || slices.Contains(m.Provides, CapCharts) != want[1] {
			t.Errorf("mineru %s: code=%v charts=%v, want %v", ver, slices.Contains(m.Provides, CapCode), slices.Contains(m.Provides, CapCharts), want)
		}
	}
	if c := StaticServiceCapabilities(ServiceMinerU, ServiceModeCloud, "cloud", PaddleOCROptions{}); !slices.Contains(c.Provides, CapCode) || !slices.Contains(c.Provides, CapCharts) {
		t.Fatalf("mineru cloud = %+v", c)
	}
	p := StaticServiceCapabilities(ServicePaddleOCR, "", "", PaddleOCROptions{})
	if slices.Contains(p.Provides, CapCharts) || !slices.Contains(p.Provides, CapFormulasLaTeX) || !slices.Contains(p.Provides, CapReferencesRaw) || slices.Contains(p.Provides, CapReferences) {
		t.Fatalf("paddleocr = %+v", p)
	}
	// Charts need the option and a service that takes the field.
	opts := PaddleOCROptions{ChartRecognition: true}
	if c := paddleCapabilities("paddleocr-vl", map[string]bool{"useChartRecognition": true}, opts); !slices.Contains(c.Provides, CapCharts) {
		t.Fatalf("charts missing: %+v", c)
	}
	if c := paddleCapabilities("paddleocr-vl", map[string]bool{"useLayoutDetection": true}, opts); slices.Contains(c.Provides, CapCharts) {
		t.Fatalf("charts listed for a service without the field: %+v", c)
	}
	if c := paddleCloudCapabilities("PP-StructureV3", opts); c.Engine != "pp-structurev3" || !slices.Contains(c.Provides, CapCharts) {
		t.Fatalf("cloud caps = %+v", c)
	}
	pc := StaticServiceCapabilities(ServicePaddleOCR, "", "", PaddleOCROptions{ChartRecognition: true})
	if !slices.Contains(pc.Provides, CapCharts) {
		t.Fatal("chart recognition option must add charts")
	}
}

func TestPaddlePipelineFromOpenAPI(t *testing.T) {
	vl := `{"paths":{"/layout-parsing":{},"/restructure-pages":{},"/health":{}},"components":{"schemas":{"InferRequest":{"properties":{"useLayoutDetection":{},"useChartRecognition":{}}}}}}`
	if p, f := paddlePipelineFromOpenAPI([]byte(vl)); p != "paddleocr-vl" || !f["useChartRecognition"] {
		t.Fatalf("vl = %q %v", p, f)
	}
	v3 := `{"paths":{"/layout-parsing":{}},"components":{"schemas":{"InferRequest":{"properties":{"useTableRecognition":{}}}}}}`
	if p, _ := paddlePipelineFromOpenAPI([]byte(v3)); p != "pp-structurev3" {
		t.Fatalf("v3 = %q", p)
	}
	for _, raw := range []string{`{}`, `not json`, `{"paths":{"/other":{}}}`} {
		if p, _ := paddlePipelineFromOpenAPI([]byte(raw)); p != "" {
			t.Errorf("%q gave %q", raw, p)
		}
	}
}

func TestServiceManagerReportsCapabilitiesAndPaddleStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"errorCode":0,"errorMsg":"Healthy"}`))
		case "/openapi.json":
			_, _ = w.Write([]byte(`{"paths":{"/layout-parsing":{},"/restructure-pages":{}},"components":{"schemas":{"InferRequest":{"properties":{"useLayoutDetection":{}}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	m := NewServiceManager(ServiceManagerOptions{HTTPClient: srv.Client()})
	ctx := context.Background()
	if err := m.Configure(ctx, ServiceConfig{Service: ServicePaddleOCR, URL: srv.URL, Enabled: true, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	st, err := m.Probe(ctx, ServicePaddleOCR)
	if err != nil || !st.Available || st.Version != "paddleocr-vl" {
		t.Fatalf("status = %+v err=%v", st, err)
	}
	if st.Capabilities == nil || st.Capabilities.Engine != "paddleocr-vl" || st.Capabilities.Source != CapSourceProbe || slices.Contains(st.Capabilities.Provides, CapCharts) {
		t.Fatalf("capabilities = %+v", st.Capabilities)
	}
	var seen bool
	for _, s := range m.Statuses() {
		seen = seen || s.Service == ServicePaddleOCR
	}
	if !seen {
		t.Fatal("paddleocr missing from Statuses")
	}
}

func TestPaddleCloudModeNeedsOnlyAToken(t *testing.T) {
	tok := ""
	m := NewServiceManager(ServiceManagerOptions{
		HTTPClient:          http.DefaultClient,
		PaddleOCRCloudToken: func(context.Context) (string, error) { return tok, nil },
	})
	ctx := context.Background()
	cfg := ServiceConfig{Service: ServicePaddleOCR, Mode: ServiceModeCloud, Enabled: true, Confirmed: true, Model: "PP-StructureV3"}
	if err := m.Configure(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if c, _ := m.Config(ServicePaddleOCR); c.URL != DefaultPaddleOCRCloudURL || c.Mode != ServiceModeCloud {
		t.Fatalf("config = %+v", c)
	}
	if st, _ := m.Probe(ctx, ServicePaddleOCR); st.Available {
		t.Fatal("available without a token")
	}
	tok = "secret"
	st, _ := m.Probe(ctx, ServicePaddleOCR)
	if !st.Available || st.Mode != ServiceModeCloud || st.Capabilities == nil || st.Capabilities.Model != "PP-StructureV3" || st.Capabilities.Engine != "pp-structurev3" {
		t.Fatalf("status = %+v caps=%+v", st, st.Capabilities)
	}
}

func TestServiceManagerListsChartsWhenOptionOnAndServiceTakesTheField(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		on, want    bool
	}{
		{"option on, field present", `"useChartRecognition":{},`, true, true},
		{"option on, field missing", ``, true, false},
		{"option off, field present", `"useChartRecognition":{},`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					_, _ = w.Write([]byte(`{"errorCode":0}`))
				case "/openapi.json":
					_, _ = w.Write([]byte(`{"paths":{"/layout-parsing":{},"/restructure-pages":{}},"components":{"schemas":{"InferRequest":{"properties":{` + tc.field + `"useLayoutDetection":{}}}}}}`))
				}
			}))
			defer srv.Close()
			m := NewServiceManager(ServiceManagerOptions{HTTPClient: srv.Client()})
			ctx := context.Background()
			cfg := ServiceConfig{Service: ServicePaddleOCR, URL: srv.URL, Enabled: true, Confirmed: true, PaddleOCR: PaddleOCROptions{ChartRecognition: tc.on}}
			if err := m.Configure(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			st, err := m.Probe(ctx, ServicePaddleOCR)
			if err != nil || st.Capabilities == nil {
				t.Fatalf("status = %+v err=%v", st, err)
			}
			if got := slices.Contains(st.Capabilities.Provides, CapCharts); got != tc.want {
				t.Fatalf("charts listed = %v, want %v (%v)", got, tc.want, st.Capabilities.Provides)
			}
		})
	}
}
