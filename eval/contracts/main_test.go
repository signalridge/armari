package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestContractCheckClassificationsOffline(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			// Valid Crossref response.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"status": "ok",
				"message": {
					"DOI": "10.1109/CVPR.2016.90",
					"type": "proceedings-article",
					"title": ["Deep Residual Learning for Image Recognition"],
					"author": [{"given": "Kaiming", "family": "He"}],
					"published-print": {"date-parts": [[2016]]},
					"container-title": ["CVPR"]
				}
			}`)
		case 1:
			// Auth failure (403).
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":"invalid api key"}`)
		case 2:
			// Rate limit (429).
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"error":"too many requests"}`)
		case 3:
			// Schema change: HTTP 200 with broken/changed JSON fields.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"ok","payload":{"headline":"unexpected schema"}}`)
		case 4:
			// Network/upstream 503 outage.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `upstream unavailable`)
		case 5:
			// Schema drift: valid JSON with unrelated title + non-nil year.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"status": "ok",
				"message": {
					"DOI": "10.1109/CVPR.2016.90",
					"type": "proceedings-article",
					"title": ["Completely Unrelated Paper Title"],
					"author": [{"given": "Alice", "family": "Smith"}],
					"published-print": {"date-parts": [[2020]]}
				}
			}`)
		case 6:
			// Schema drift: expected title substring present, but year missing.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"status": "ok",
				"message": {
					"DOI": "10.1109/CVPR.2016.90",
					"type": "proceedings-article",
					"title": ["Deep Residual Learning for Image Recognition"],
					"author": [{"given": "Kaiming", "family": "He"}]
				}
			}`)
		}
	}))
	defer srv.Close()

	runCrossref := func() CheckResult {
		rep := RunAllChecks(context.Background(), ProbeConfig{
			Timeout:         2 * time.Second,
			Only:            map[string]bool{"scrape:crossref": true},
			ScrapeBaseURLs:  map[string]string{"crossref": srv.URL},
			DisableRateWait: true,
		})
		if len(rep.Results) != 1 {
			t.Fatalf("expected 1 check result, got %d", len(rep.Results))
		}
		return rep.Results[0]
	}

	mode.Store(0)
	if r := runCrossref(); r.Status != StatusOK {
		t.Fatalf("mode 0 status = %s (%s), want ok", r.Status, r.Detail)
	}

	mode.Store(1)
	if r := runCrossref(); r.Status != StatusAuth {
		t.Fatalf("mode 1 status = %s (%s), want auth", r.Status, r.Detail)
	}

	mode.Store(2)
	if r := runCrossref(); r.Status != StatusRateLimit {
		t.Fatalf("mode 2 status = %s (%s), want rate_limit", r.Status, r.Detail)
	}

	mode.Store(3)
	if r := runCrossref(); r.Status != StatusSchemaChange {
		t.Fatalf("mode 3 status = %s (%s), want schema_change", r.Status, r.Detail)
	}

	mode.Store(4)
	if r := runCrossref(); r.Status != StatusNetwork {
		t.Fatalf("mode 4 status = %s (%s), want network", r.Status, r.Detail)
	}

	mode.Store(5)
	if r := runCrossref(); r.Status != StatusSchemaChange {
		t.Fatalf("mode 5 unrelated title status = %s (%s), want schema_change", r.Status, r.Detail)
	}

	mode.Store(6)
	if r := runCrossref(); r.Status != StatusSchemaChange {
		t.Fatalf("mode 6 missing year status = %s (%s), want schema_change", r.Status, r.Detail)
	}
}

func TestDiscoverAndGraphContractClassificationsOffline(t *testing.T) {
	var discMode atomic.Int32
	discSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch discMode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"message": {
					"items": [{
						"DOI": "10.5555/3295222.3295349",
						"title": ["Attention Is All You Need"],
						"author": [{"given": "Ashish", "family": "Vaswani"}],
						"published-print": {"date-parts": [[2017]]}
					}]
				}
			}`)
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"message":{"items":[]}}`)
		case 2:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `<html><title>Making sure you're not a bot!</title></html>`)
		}
	}))
	defer discSrv.Close()

	runDisc := func() CheckResult {
		rep := RunAllChecks(context.Background(), ProbeConfig{
			Timeout:         2 * time.Second,
			Only:            map[string]bool{"discover:crossref": true},
			DiscoverURLs:    map[string]string{"crossref": discSrv.URL},
			DisableRateWait: true,
		})
		if len(rep.Results) != 1 {
			t.Fatalf("expected 1 check result, got %d", len(rep.Results))
		}
		return rep.Results[0]
	}

	discMode.Store(0)
	if r := runDisc(); r.Status != StatusOK {
		t.Fatalf("discover ok failed: %+v", r)
	}
	discMode.Store(1)
	if r := runDisc(); r.Status != StatusSchemaChange {
		t.Fatalf("discover empty items should be schema_change, got %+v", r)
	}
	discMode.Store(2)
	dblpRep := RunAllChecks(context.Background(), ProbeConfig{
		Timeout:         2 * time.Second,
		Only:            map[string]bool{"discover:dblp": true},
		DiscoverURLs:    map[string]string{"dblp": discSrv.URL},
		DisableRateWait: true,
	})
	if len(dblpRep.Results) != 1 || dblpRep.Results[0].Status != StatusRateLimit {
		t.Fatalf("discover:dblp anti-bot HTML should be rate_limit, got %+v", dblpRep.Results)
	}

	var graphMode atomic.Int32
	graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch graphMode.Load() {
		case 0:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":"unauthorized"}`)
		case 1:
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = fmt.Fprint(w, `{"error":"payment required"}`)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, `upstream unexpected EOF reading backend json`)
		case 3:
			// Seed node present, but referenced_works renamed/missing -> 0 edges.
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"id": "https://openalex.org/W2194775991",
				"doi": "https://doi.org/10.1109/CVPR.2016.90",
				"title": "Deep Residual Learning for Image Recognition",
				"publication_year": 2016,
				"referenced_works": []
			}`)
		}
	}))
	defer graphSrv.Close()

	runGraph := func() CheckResult {
		rep := RunAllChecks(context.Background(), ProbeConfig{
			Timeout:         2 * time.Second,
			Only:            map[string]bool{"graph:openalex": true},
			GraphBaseURLs:   map[string]string{"openalex": graphSrv.URL},
			DisableRateWait: true,
		})
		if len(rep.Results) != 1 {
			t.Fatalf("expected 1 graph check result, got %d", len(rep.Results))
		}
		return rep.Results[0]
	}

	graphMode.Store(0)
	if r := runGraph(); r.Status != StatusAuth {
		t.Fatalf("graph 401 should classify as auth, got %+v", r)
	}
	graphMode.Store(1)
	if r := runGraph(); r.Status != StatusAuth {
		t.Fatalf("graph 402 should classify as auth, got %+v", r)
	}
	graphMode.Store(2)
	if r := runGraph(); r.Status != StatusNetwork {
		t.Fatalf("graph 502 with 'unexpected' / 'json' message should classify as network, got %+v", r)
	}
	graphMode.Store(3)
	if r := runGraph(); r.Status != StatusSchemaChange {
		t.Fatalf("graph zero-edge seed response should classify as schema_change, got %+v", r)
	}
}

func TestParseFailOnSetValidation(t *testing.T) {
	got, err := parseFailOnSet("schema_change,auth")
	if err != nil || !got["schema_change"] || !got["auth"] {
		t.Fatalf("unexpected parseFailOnSet result: got=%+v err=%v", got, err)
	}
	if _, err := parseFailOnSet("schema-change"); err == nil {
		t.Fatal("expected parseFailOnSet to reject invalid status 'schema-change'")
	}
}
