package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/sched"
)

func laneDeps(t *testing.T, cfgs ...parse.ServiceConfig) Deps {
	t.Helper()
	mgr := parse.NewServiceManager(parse.ServiceManagerOptions{})
	for _, c := range cfgs {
		c.Enabled = true
		c.Confirmed = true
		if err := mgr.Configure(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	return Deps{ServiceMgr: mgr}
}

func TestParseLanesSplitLocalAndRemoteServices(t *testing.T) {
	cases := []struct {
		name string
		cfgs []parse.ServiceConfig
		want string
	}{
		{"no layout service", nil, sched.QueueParse},
		{"loopback docling", []parse.ServiceConfig{{Service: parse.ServiceDocling, URL: "http://127.0.0.1:5001"}}, sched.QueueParse},
		{"loopback paddleocr", []parse.ServiceConfig{{Service: parse.ServicePaddleOCR, URL: "http://127.0.0.1:8080"}}, sched.QueueParse},
		{"mineru cloud", []parse.ServiceConfig{{Service: parse.ServiceMinerU, Mode: parse.ServiceModeCloud}}, sched.QueueParseRemote},
		{"paddleocr cloud", []parse.ServiceConfig{{Service: parse.ServicePaddleOCR, Mode: parse.ServiceModeCloud}}, sched.QueueParseRemote},
		{"paddleocr on another machine", []parse.ServiceConfig{{Service: parse.ServicePaddleOCR, URL: "http://gpu.example.test:8080"}}, sched.QueueParseRemote},
		// The stage picks mineru first, so a local mineru decides the lane even
		// when a cloud paddleocr is also enabled.
		{"local mineru before cloud paddleocr", []parse.ServiceConfig{
			{Service: parse.ServiceMinerU, URL: "http://127.0.0.1:8000"},
			{Service: parse.ServicePaddleOCR, Mode: parse.ServiceModeCloud},
		}, sched.QueueParse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := laneDeps(t, tc.cfgs...)
			if got := d.layoutParseQueue(); got != tc.want {
				t.Fatalf("layout lane = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseLaneDefaultsKeepLocalAtTwoAndRemoteAtFour(t *testing.T) {
	q := sched.DefaultQueues()
	if got := q[sched.QueueParse].MaxWorkers; got != 2 {
		t.Fatalf("local parse lane = %d workers, want 2 (CPU-bound)", got)
	}
	if got := q[sched.QueueParseRemote].MaxWorkers; got != 4 {
		t.Fatalf("remote parse lane = %d workers, want 4", got)
	}
}

// The lane follows the parser the stage will really pick: the first enabled
// and available one, so an enabled but down MinerU does not send a job that
// runs on a local PaddleOCR to the remote lane (or the other way round).
func TestLayoutLaneSkipsAnEnabledButUnavailableParser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errorCode":0,"errorMsg":"Healthy"}`))
	}))
	defer srv.Close()
	mgr := parse.NewServiceManager(parse.ServiceManagerOptions{HTTPClient: srv.Client()})
	ctx := context.Background()
	// MinerU cloud without a token: enabled, never available.
	for _, c := range []parse.ServiceConfig{
		{Service: parse.ServiceMinerU, Mode: parse.ServiceModeCloud},
		{Service: parse.ServicePaddleOCR, URL: srv.URL},
	} {
		c.Enabled, c.Confirmed = true, true
		if err := mgr.Configure(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := mgr.Probe(ctx, parse.ServicePaddleOCR); err != nil || !st.Available {
		t.Fatalf("paddleocr probe: %+v %v", st, err)
	}
	d := Deps{ServiceMgr: mgr}
	if got := d.layoutParseQueue(); got != sched.QueueParse {
		t.Fatalf("lane = %q, want the local lane of the available PaddleOCR", got)
	}
}

// Manual, CLI and MCP enqueues take the same lane as the automatic one.
func TestJobLaneOptsFollowsTheService(t *testing.T) {
	d := laneDeps(t, parse.ServiceConfig{Service: parse.ServicePaddleOCR, Mode: parse.ServiceModeCloud})
	if o := d.JobLaneOpts(KindParseLayout); o == nil || o.Queue != sched.QueueParseRemote {
		t.Fatalf("layout opts = %+v, want the remote lane", o)
	}
	if o := d.JobLaneOpts(KindParseGROBID); o != nil {
		t.Fatalf("grobid is not enabled, want the default lane, got %+v", o)
	}
	if o := d.JobLaneOpts(KindChunk); o != nil {
		t.Fatalf("chunk opts = %+v, want nil", o)
	}
	if o := (Deps{}).JobLaneOpts(KindParseLayout); o != nil {
		t.Fatalf("no service manager: %+v", o)
	}
}
