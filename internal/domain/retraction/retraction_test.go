package retraction

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestRetractionCheckerStatesAndPrivateIsolation(t *testing.T) {
	crRetracted := readFixture(t, "crossref_retracted.json")
	crRetractNotice := readFixture(t, "crossref_retraction_notice.json")
	crCorrected := readFixture(t, "crossref_corrected.json")
	crCorrectNotice := readFixture(t, "crossref_correction_notice.json")
	crConcern := readFixture(t, "crossref_concern.json")
	crClean := readFixture(t, "crossref_clean.json")

	oaRetracted := readFixture(t, "openalex_retracted.json")
	oaRetractNotice := readFixture(t, "openalex_retraction_notice.json")
	oaClean := readFixture(t, "openalex_clean.json")

	var totalHits atomic.Int32
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/works/10.1021/am300292v":
			_, _ = w.Write(crRetracted)
		case "/works/10.1021/acsami.9b11759":
			_, _ = w.Write(crRetractNotice)
		case "/works/10.1088/1361-6595/aaebdb":
			_, _ = w.Write(crCorrected)
		case "/works/10.1088/1361-6595/ab245f":
			_, _ = w.Write(crCorrectNotice)
		case "/works/10.1371/journal.pone.0085625":
			_, _ = w.Write(crConcern)
		case "/works/10.1038/s41467-024-44824-z":
			_, _ = w.Write(crClean)
		case "/works/10.5555/relation-retracted":
			_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.5555/relation-retracted","relation":{"is-retracted-by":[{"id-type":"doi","id":"10.5555/notice-rel","asserted-by":"publisher"}]}}}`))
		case "/works/10.5555/redirect-to-evil":
			http.Redirect(w, r, "https://evil.unapproved.example/works/10.5555/redirect-to-evil", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"failed"}`))
		}
	}))
	defer crSrv.Close()

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/works/https://doi.org/10.1021/am300292v":
			_, _ = w.Write(oaRetracted)
		case "/works/https://doi.org/10.1021/acsami.9b11759":
			_, _ = w.Write(oaRetractNotice)
		case "/works/https://doi.org/10.1038/s41467-024-44824-z":
			_, _ = w.Write(oaClean)
		case "/works/https://doi.org/10.5555/oa-only-retracted":
			_, _ = w.Write([]byte(`{"id":"https://openalex.org/W999","doi":"https://doi.org/10.5555/oa-only-retracted","is_retracted":true}`))
		case "/works/https://doi.org/10.1088/1361-6595/aaebdb",
			"/works/https://doi.org/10.1088/1361-6595/ab245f",
			"/works/https://doi.org/10.1371/journal.pone.0085625",
			"/works/https://doi.org/10.5555/relation-retracted":
			_, _ = w.Write([]byte(`{"id":"https://openalex.org/W1","is_retracted":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer oaSrv.Close()

	fixedNow := func() time.Time { return time.UnixMilli(1700000000000) }
	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	approveAll := OutboundAuthorizerFunc(func(_ context.Context, req AuthRequest) error {
		if strings.Contains(req.TargetURL, "evil.unapproved.example") {
			return errors.New("outbound approval required")
		}
		return nil
	})

	chk := NewChecker(Config{
		Privacy:          mgr,
		Authorizer:       approveAll,
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
		Now:              fixedNow,
	})

	ctx := context.Background()

	// 1. Retracted paper (Crossref Retraction Watch + OpenAlex is_retracted).
	resRetracted, err := chk.Check(ctx, Input{PaperID: "p1", DOI: "https://doi.org/10.1021/am300292v"})
	if err != nil {
		t.Fatalf("Check retracted: %v", err)
	}
	if resRetracted.Status != StatusRetracted {
		t.Fatalf("retracted Status = %q, want %q (%+v)", resRetracted.Status, StatusRetracted, resRetracted)
	}
	if resRetracted.CheckedAt != 1700000000000 {
		t.Errorf("CheckedAt = %d, want 1700000000000", resRetracted.CheckedAt)
	}
	if len(resRetracted.NoticeDOIs) == 0 || resRetracted.NoticeDOIs[0] != "10.1021/acsami.9b11759" {
		t.Errorf("NoticeDOIs = %v, want [10.1021/acsami.9b11759]", resRetracted.NoticeDOIs)
	}
	if len(resRetracted.Notices) == 0 || resRetracted.Notices[0].Date != "2019-07-26" || resRetracted.Notices[0].Source != "retraction-watch" {
		t.Errorf("Notices = %+v", resRetracted.Notices)
	}

	// 2. Retraction notice itself (paired DOI) must NOT be classified as retracted.
	resNotice, err := chk.Check(ctx, Input{PaperID: "p2", DOI: "10.1021/acsami.9b11759"})
	if err != nil {
		t.Fatalf("Check retraction notice: %v", err)
	}
	if resNotice.Status != StatusClean || !resNotice.IsUpdateNotice {
		t.Fatalf("retraction notice got Status=%q IsUpdateNotice=%v, want clean + true", resNotice.Status, resNotice.IsUpdateNotice)
	}
	if len(resNotice.UpdatesTargetDOIs) == 0 || resNotice.UpdatesTargetDOIs[0] != "10.1021/am300292v" {
		t.Errorf("UpdatesTargetDOIs = %v", resNotice.UpdatesTargetDOIs)
	}

	// 3. Corrected paper vs correction notice (paired DOIs).
	resCorrected, err := chk.Check(ctx, Input{PaperID: "p3", DOI: "10.1088/1361-6595/aaebdb"})
	if err != nil {
		t.Fatalf("Check corrected: %v", err)
	}
	if resCorrected.Status != StatusCorrected || len(resCorrected.NoticeDOIs) == 0 || resCorrected.NoticeDOIs[0] != "10.1088/1361-6595/ab245f" {
		t.Fatalf("corrected got %+v", resCorrected)
	}
	resCorrNotice, err := chk.Check(ctx, Input{PaperID: "p4", DOI: "10.1088/1361-6595/ab245f"})
	if err != nil {
		t.Fatalf("Check correction notice: %v", err)
	}
	if resCorrNotice.Status != StatusClean || !resCorrNotice.IsUpdateNotice {
		t.Fatalf("correction notice got Status=%q IsUpdateNotice=%v", resCorrNotice.Status, resCorrNotice.IsUpdateNotice)
	}

	// 4. Expression of concern.
	resConcern, err := chk.Check(ctx, Input{PaperID: "p5", DOI: "10.1371/journal.pone.0085625"})
	if err != nil {
		t.Fatalf("Check concern: %v", err)
	}
	if resConcern.Status != StatusConcern || len(resConcern.NoticeDOIs) == 0 || resConcern.NoticeDOIs[0] != "10.1371/journal.pone.0100716" {
		t.Fatalf("concern got %+v", resConcern)
	}

	// 5. Clean paper.
	resClean, err := chk.Check(ctx, Input{PaperID: "p6", DOI: "10.1038/s41467-024-44824-z"})
	if err != nil {
		t.Fatalf("Check clean: %v", err)
	}
	if resClean.Status != StatusClean || len(resClean.Notices) != 0 {
		t.Fatalf("clean got %+v", resClean)
	}

	// 6. 404 in both Crossref and OpenAlex -> unchecked (not falsely marked clean).
	res404, err := chk.Check(ctx, Input{PaperID: "p7", DOI: "10.9999/does-not-exist"})
	if err != nil {
		t.Fatalf("Check 404: %v", err)
	}
	if res404.Status != StatusUnchecked {
		t.Fatalf("404 Status = %q, want %q (%+v)", res404.Status, StatusUnchecked, res404)
	}
	if res404.SourceOutcomes[SourceCrossref].Status != "not_found" || res404.SourceOutcomes[SourceOpenAlex].Status != "not_found" {
		t.Errorf("404 SourceOutcomes = %+v", res404.SourceOutcomes)
	}

	// 7. Crossref relation.is-retracted-by and OpenAlex-only is_retracted.
	resRel, err := chk.Check(ctx, Input{PaperID: "p8", DOI: "10.5555/relation-retracted"})
	if err != nil || resRel.Status != StatusRetracted {
		t.Fatalf("relation retracted got (%+v, %v)", resRel, err)
	}
	resOAOnly, err := chk.Check(ctx, Input{PaperID: "p9", DOI: "10.5555/oa-only-retracted"})
	if err != nil || resOAOnly.Status != StatusRetracted {
		t.Fatalf("oa-only retracted got (%+v, %v)", resOAOnly, err)
	}

	// 8. Redirect to unapproved host blocked by Authorizer.
	resRedir, err := chk.Check(ctx, Input{PaperID: "p10", DOI: "10.5555/redirect-to-evil"})
	if err != nil {
		t.Fatalf("redirect check err: %v", err)
	}
	if resRedir.Status != StatusUnchecked || !resRedir.ApprovalBlocked {
		t.Fatalf("expected ApprovalBlocked unchecked on unapproved redirect, got %+v", resRedir)
	}

	// 9. Private paper, offline mode, and missing outbound approval make ZERO network requests.
	hitsBefore := totalHits.Load()

	resPriv, err := chk.Check(ctx, Input{PaperID: "p11", DOI: "10.1021/am300292v", Private: true})
	if err != nil {
		t.Fatalf("private Check err: %v", err)
	}
	if resPriv.Status != StatusUnchecked || !resPriv.PrivacyBlocked {
		t.Fatalf("private got %+v", resPriv)
	}

	offlineChk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
		Authorizer:       approveAll,
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
	})
	resOffline, err := offlineChk.Check(ctx, Input{PaperID: "p12", DOI: "10.1021/am300292v"})
	if err != nil {
		t.Fatalf("offline Check err: %v", err)
	}
	if resOffline.Status != StatusUnchecked || !resOffline.PrivacyBlocked {
		t.Fatalf("offline got %+v", resOffline)
	}

	denyChk := NewChecker(Config{
		Privacy:          mgr,
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return errors.New("denied") }),
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
	})
	resDenied, err := denyChk.Check(ctx, Input{PaperID: "p13", DOI: "10.1021/am300292v"})
	if err != nil {
		t.Fatalf("denied Check err: %v", err)
	}
	if resDenied.Status != StatusUnchecked || !resDenied.ApprovalBlocked {
		t.Fatalf("denied got %+v", resDenied)
	}

	if totalHits.Load() != hitsBefore {
		t.Fatalf("expected 0 HTTP requests for private/offline/denied checks, got %d", totalHits.Load()-hitsBefore)
	}

	// 10. Extra cache round-trip.
	extra := SetExtra(nil, resRetracted)
	parsed, ok := ParseExtra(extra)
	if !ok || parsed.Status != StatusRetracted || len(parsed.NoticeDOIs) != 1 {
		t.Fatalf("ParseExtra round-trip got (%+v, %v)", parsed, ok)
	}
}

func TestRetractionChecker_NilAuthorizerFailsClosed(t *testing.T) {
	var crHits, oaHits, evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crHits.Add(1)
		http.Redirect(w, r, evilSrv.URL+"/redirected", http.StatusFound)
	}))
	defer crSrv.Close()

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaHits.Add(1)
		_, _ = w.Write([]byte(`{"id":"https://openalex.org/W1","doi":"https://doi.org/10.1000/test","is_retracted":false}`))
	}))
	defer oaSrv.Close()

	// Omitted Authorizer (nil) must fail closed with zero HTTP requests.
	chk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       nil,
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
	})
	res, err := chk.Check(context.Background(), Input{LibraryID: "lib-1", PaperID: "p-1", DOI: "10.1000/test"})
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if res.Status != StatusUnchecked || !res.ApprovalBlocked {
		t.Fatalf("expected StatusUnchecked + ApprovalBlocked, got %+v", res)
	}
	if crHits.Load() > 0 || oaHits.Load() > 0 || evilHits.Load() > 0 {
		t.Fatalf("nil Authorizer made requests: cr=%d oa=%d evil=%d", crHits.Load(), oaHits.Load(), evilHits.Load())
	}

	// Typed nil OutboundAuthorizerFunc(nil) must also fail closed.
	var nilFn OutboundAuthorizerFunc
	chkFn := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       nilFn,
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
	})
	resFn, err := chkFn.Check(context.Background(), Input{LibraryID: "lib-1", PaperID: "p-2", DOI: "10.1000/test"})
	if err != nil {
		t.Fatalf("Check typed-nil error: %v", err)
	}
	if resFn.Status != StatusUnchecked || !resFn.ApprovalBlocked {
		t.Fatalf("expected StatusUnchecked + ApprovalBlocked for typed-nil, got %+v", resFn)
	}
	if crHits.Load() > 0 || oaHits.Load() > 0 {
		t.Fatalf("typed nil OutboundAuthorizerFunc allowed requests: cr=%d oa=%d", crHits.Load(), oaHits.Load())
	}
}

func TestRetractionChecker_PartialEmptyBodyErrorMalformed200AndNoticeTypes(t *testing.T) {
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/works/10.1000/cr-503-empty":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/works/10.1000/cr-500-html-footer":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<html><body>500 Server Error - see our Privacy Policy</body></html>`))
		case "/works/10.1000/empty-200":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"failed"}`))
		case "/works/10.1000/space-concern":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.1000/space-concern","updated-by":[{"DOI":"10.1000/eoc","type":"expression of concern","label":"Expression of Concern","source":"publisher"}]}}`))
		case "/works/10.1000/other-retraction":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.1000/other-retraction","updated-by":[{"DOI":"10.1000/ret","type":"other","label":"Retraction","source":"retraction-watch"}]}}`))
		case "/works/10.1000/retract-replace":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.1000/retract-replace","updated-by":[{"DOI":"10.1000/rr","type":"retract-and-replace","label":"Retraction and Replacement","source":"retraction-watch"}]}}`))
		case "/works/10.1000/undated-retract-after-reinstate":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.1000/undated-retract-after-reinstate","updated-by":[{"DOI":"10.1000/rein","type":"reinstatement","label":"Reinstatement","updated":{"timestamp":1514764800000}}],"relation":{"is-retracted-by":[{"id-type":"doi","id":"10.1000/new-ret","asserted-by":"publisher"}]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer crSrv.Close()

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/works/https://doi.org/10.1000/empty-200" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"https://openalex.org/W1","is_retracted":false}`))
	}))
	defer oaSrv.Close()

	chk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return nil }),
		CrossrefBaseURL:  crSrv.URL,
		OpenAlexBaseURL:  oaSrv.URL,
		DisableRateLimit: true,
	})
	ctx := context.Background()

	// 1. Crossref 503 empty body + OpenAlex 200 is_retracted:false must remain StatusUnchecked.
	r1, _ := chk.Check(ctx, Input{PaperID: "p1", DOI: "10.1000/cr-503-empty"})
	if r1.Status != StatusUnchecked || r1.Error == "" {
		t.Errorf("Crossref 503 (empty body) + OpenAlex 200 got Status=%q Error=%q, want StatusUnchecked with error", r1.Status, r1.Error)
	}

	// 2. Crossref 500 HTML containing "Privacy Policy" must NOT set PrivacyBlocked=true.
	r2, _ := chk.Check(ctx, Input{PaperID: "p2", DOI: "10.1000/cr-500-html-footer"})
	if r2.PrivacyBlocked || r2.ApprovalBlocked {
		t.Errorf("Upstream 500 HTML footer falsely set PrivacyBlocked=%v ApprovalBlocked=%v", r2.PrivacyBlocked, r2.ApprovalBlocked)
	}

	// 3. HTTP 200 {"status":"failed"} + {} must NOT be StatusClean.
	r3, _ := chk.Check(ctx, Input{PaperID: "p3", DOI: "10.1000/empty-200"})
	if r3.Status != StatusUnchecked {
		t.Errorf("Malformed/empty HTTP 200 JSON got Status=%q, want StatusUnchecked", r3.Status)
	}

	// 4. Crossref "expression of concern" (spaces) -> StatusConcern.
	r4, _ := chk.Check(ctx, Input{PaperID: "p4", DOI: "10.1000/space-concern"})
	if r4.Status != StatusConcern {
		t.Errorf("Crossref type='expression of concern' got Status=%q, want %q", r4.Status, StatusConcern)
	}

	// 5. Crossref type="other" + label="Retraction" -> StatusRetracted.
	r5, _ := chk.Check(ctx, Input{PaperID: "p5", DOI: "10.1000/other-retraction"})
	if r5.Status != StatusRetracted {
		t.Errorf("Crossref type='other' label='Retraction' got Status=%q, want %q", r5.Status, StatusRetracted)
	}

	// 6. Crossref type="retract-and-replace" -> StatusRetracted.
	r6, _ := chk.Check(ctx, Input{PaperID: "p6", DOI: "10.1000/retract-replace"})
	if r6.Status != StatusRetracted {
		t.Errorf("Crossref type='retract-and-replace' got Status=%q, want %q", r6.Status, StatusRetracted)
	}

	// 7. Undated relation.is-retracted-by (TimestampMs==0) must NOT be cleared by reinstatement.
	r7, _ := chk.Check(ctx, Input{PaperID: "p7", DOI: "10.1000/undated-retract-after-reinstate"})
	if r7.Status != StatusRetracted {
		t.Errorf("Undated relation retraction cleared by reinstatement, got Status=%q, want %q", r7.Status, StatusRetracted)
	}
}

type recordingLimiter struct {
	priorities []int
}

func (l *recordingLimiter) Acquire(_ context.Context, _ string, priority int) (func(), error) {
	l.priorities = append(l.priorities, priority)
	return func() {}, nil
}

func (l *recordingLimiter) Pause(_ string, retryAfter time.Duration) time.Time {
	return time.Now().Add(retryAfter)
}

func TestRetractionChecker_CJKUTF8EncodedSecretsCancelLimiterAndNilReceiver(t *testing.T) {
	// 1. CJK error snippet truncated cleanly on UTF-8 rune boundaries.
	cjkBody := strings.Repeat("a", 511) + "撤稿服务器繁忙"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.Copy(w, bytes.NewReader([]byte(cjkBody)))
	}))
	defer srv.Close()

	f := false
	lim := &recordingLimiter{}
	chk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return nil }),
		Limiter:          lim,
		CrossrefBaseURL:  srv.URL,
		OpenAlexEnabled:  &f,
		DisableRateLimit: true,
	})
	res, err := chk.Check(context.Background(), Input{PaperID: "p-cjk", DOI: "10.1000/cjk"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !utf8.ValidString(res.Error) {
		t.Errorf("truncated CJK error snippet produced invalid UTF-8: %q", res.Error)
	}
	// Default background priority (> 1) avoids preempting interactive requests.
	if len(lim.priorities) != 1 || lim.priorities[0] <= 1 {
		t.Errorf("expected background limiter priority > 1, got %v", lim.priorities)
	}

	// 2. Authorizer returning context.Canceled must NOT set ApprovalBlocked=true.
	cancelChk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return context.Canceled }),
		DisableRateLimit: true,
	})
	resCancel, err := cancelChk.Check(context.Background(), Input{PaperID: "p-cancel", DOI: "10.1000/cancel"})
	if err != nil {
		t.Fatalf("Check(cancel): %v", err)
	}
	if resCancel.ApprovalBlocked || resCancel.Status != StatusUnchecked {
		t.Errorf("context.Canceled misclassified: %+v", resCancel)
	}

	// 3. URL-encoded secrets (mailto / OpenAlex API key with special chars) redacted on transport errors.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	const rawKey = "oa+key/with=special"
	const rawMailto = "user+tag@example.org"
	secChk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return nil }),
		CrossrefBaseURL:  closedURL,
		OpenAlexBaseURL:  closedURL,
		CrossrefMailto:   rawMailto,
		OpenAlexAPIKey:   rawKey,
		DisableRateLimit: true,
	})
	resSec, _ := secChk.Check(context.Background(), Input{PaperID: "p-sec", DOI: "10.1000/sec"})
	for _, needle := range []string{rawKey, url.QueryEscape(rawKey), rawMailto, url.QueryEscape(rawMailto)} {
		if strings.Contains(resSec.Error, needle) ||
			strings.Contains(resSec.SourceOutcomes[SourceCrossref].Message, needle) ||
			strings.Contains(resSec.SourceOutcomes[SourceOpenAlex].Message, needle) {
			t.Errorf("secret %q leaked in retraction errors: %+v", needle, resSec)
		}
	}

	// 4. Huge (>8 MiB) response and nil *Checker do not panic.
	hugeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","message":{"DOI":"10.1000/huge","pad":"`))
		_, _ = w.Write(bytes.Repeat([]byte("x"), 9*1024*1024))
		_, _ = w.Write([]byte(`"}}`))
	}))
	defer hugeSrv.Close()
	hugeChk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       OutboundAuthorizerFunc(func(context.Context, AuthRequest) error { return nil }),
		CrossrefBaseURL:  hugeSrv.URL,
		OpenAlexBaseURL:  hugeSrv.URL,
		DisableRateLimit: true,
	})
	resHuge, err := hugeChk.Check(context.Background(), Input{PaperID: "p-huge", DOI: "10.1000/huge"})
	if err != nil || resHuge.Status != StatusUnchecked {
		t.Errorf("huge response got (%+v, %v), want StatusUnchecked", resHuge, err)
	}

	var nilChk *Checker
	resNil, err := nilChk.Check(context.Background(), Input{DOI: "10.1000/test"})
	if err != nil || resNil.Status != StatusUnchecked {
		t.Errorf("nil *Checker got (%+v, %v), want StatusUnchecked", resNil, err)
	}
}
