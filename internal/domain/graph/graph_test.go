package graph_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/store"
)

func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func insertPaper(t *testing.T, db *store.DB, id string, seq int, title, doi, arxiv string, year int, private bool, deleted bool, authorFamily, authorGiven string) {
	t.Helper()
	privInt := 0
	if private {
		privInt = 1
	}
	var deletedVal any
	if deleted {
		deletedVal = int64(1700000000000)
	}
	var doiVal, arxivVal any
	if doi != "" {
		doiVal = doi
	}
	if arxiv != "" {
		arxivVal = arxiv
	}
	err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			INSERT INTO papers (id, seq, status, type, title, year, venue, doi, arxiv_id, citation_key, private, added_at, updated_at, deleted_at)
			VALUES (?, ?, 'ok', 'article', ?, ?, 'NeurIPS', ?, ?, ?, ?, 1000, 1000, ?)
		`, id, seq, title, year, doiVal, arxivVal, "key_"+id, privInt, deletedVal); err != nil {
			return err
		}
		if authorFamily != "" {
			cid := "c_" + id
			if _, err := tx.Exec(`INSERT INTO creators (id, family, given) VALUES (?, ?, ?)`, cid, authorFamily, authorGiven); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 0)`, id, cid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insertPaper %s: %v", id, err)
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

type fakeAuthorizer struct {
	mu       sync.Mutex
	approved map[string]bool
	denyErr  error
	calls    int
}

func (a *fakeAuthorizer) Authorize(_ context.Context, req graph.AuthRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if req.Private {
		return graph.ErrPrivatePaper
	}
	if a.denyErr != nil {
		return a.denyErr
	}
	if !a.approved[req.Provider] {
		return graph.ErrApprovalRequired
	}
	return nil
}

type fakeLimiter struct {
	mu          sync.Mutex
	acquires    map[string]int
	pauses      map[string]time.Duration
	quotaCalls  map[string]int
	retryAfters map[string]time.Duration
	acquireErr  error
	quotaErr    error
}

func newFakeLimiter() *fakeLimiter {
	return &fakeLimiter{
		acquires:    make(map[string]int),
		pauses:      make(map[string]time.Duration),
		quotaCalls:  make(map[string]int),
		retryAfters: make(map[string]time.Duration),
	}
}

func (l *fakeLimiter) Acquire(_ context.Context, provider string, _ int) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acquires[provider]++
	if l.acquireErr != nil {
		return nil, l.acquireErr
	}
	return func() {}, nil
}

func (l *fakeLimiter) Pause(provider string, retryAfter time.Duration) {
	l.mu.Lock()
	l.pauses[provider] = retryAfter
	l.mu.Unlock()
}

func (l *fakeLimiter) ReserveQuota(_ context.Context, provider string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.quotaCalls[provider]++
	return l.quotaErr
}

func (l *fakeLimiter) RecordRetryAfter(provider string, retryAfter time.Duration) {
	l.mu.Lock()
	l.retryAfters[provider] = retryAfter
	l.mu.Unlock()
}

func TestLocalGraphFromParsedRefsAndRematch(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	insertPaper(t, db, "pA", 1, "Paper A Root", "10.1000/a", "", 2022, false, false, "Alice", "A.")
	insertPaper(t, db, "pB", 2, "Paper B Foundational", "10.1000/b", "", 2018, false, false, "Bob", "B.")
	insertPaper(t, db, "pC", 3, "Paper C Methods", "10.1000/c", "", 2019, false, false, "Carol", "C.")
	insertPaper(t, db, "pD", 4, "Paper D Followup", "10.1000/d", "", 2023, false, false, "Dan", "D.")
	insertPaper(t, db, "pP", 5, "Private Manuscript", "10.1000/priv", "", 2021, true, false, "Eve", "E.")
	insertPaper(t, db, "pE", 6, "Paper E Target", "10.1000/e", "", 2020, false, false, "Frank", "F.")
	insertPaper(t, db, "pT", 7, "Trashed Paper", "10.1000/trash", "", 2017, false, true, "Grace", "G.")

	y2018, y2019, y2021, y2020, y2016 := 2018, 2019, 2021, 2020, 2016
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := library.SaveParsedRefsTx(ctx, tx, "pA", []library.ParsedRef{
			{Ordinal: 1, Raw: "Bob (2018) Paper B Foundational 10.1000/b", Title: "Paper B Foundational", Authors: "Bob", Year: &y2018, DOI: "10.1000/b"},
			{Ordinal: 2, Raw: "Carol (2019) Paper C Methods 10.1000/c", Title: "Paper C Methods", Authors: "Carol", Year: &y2019, DOI: "10.1000/c"},
			{Ordinal: 3, Raw: "Eve (2021) Private Manuscript 10.1000/priv", Title: "Private Manuscript", Authors: "Eve", Year: &y2021, DOI: "10.1000/priv"},
			{Ordinal: 4, Raw: "Unmatched Ref (2016) External Work 10.1000/unmatched", Title: "External Work", Authors: "Zoe", Year: &y2016, DOI: "10.1000/unmatched"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		if err := library.SaveParsedRefsTx(ctx, tx, "pD", []library.ParsedRef{
			{Ordinal: 1, Raw: "Bob (2018) 10.1000/b", Title: "Paper B Foundational", Year: &y2018, DOI: "10.1000/b"},
			{Ordinal: 2, Raw: "Carol (2019) 10.1000/c", Title: "Paper C Methods", Year: &y2019, DOI: "10.1000/c"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		return library.SaveParsedRefsTx(ctx, tx, "pP", []library.ParsedRef{
			{Ordinal: 1, Raw: "Frank (2020) 10.1000/e", Title: "Paper E Target", Year: &y2020, DOI: "10.1000/e"},
		}, library.RematchOptions{})
	}); err != nil {
		t.Fatalf("seed refs: %v", err)
	}

	var netHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		netHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc := graph.NewService(db, graph.ServiceOptions{
		Providers: map[string]graph.Provider{
			graph.ProviderOpenAlex: graph.NewOpenAlexProvider(graph.ProviderConfig{
				BaseURL: srv.URL,
				Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline)),
			}),
		},
	})

	// 1. Subgraph for non-private caller: excludes private pP and trashed pT.
	subPub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		SeedPaperIDs:    []string{"pA"},
		Depth:           2,
		Direction:       graph.DirectionBoth,
		IncludeExternal: false,
		AllowPrivate:    false,
	})
	if err != nil {
		t.Fatalf("GetSubgraph public: %v", err)
	}
	if subPub.Scope != graph.ScopeLocalLibrary {
		t.Fatalf("Scope = %q, want %q", subPub.Scope, graph.ScopeLocalLibrary)
	}
	for _, n := range subPub.Nodes {
		if n.PaperID == "pP" || n.PaperID == "pT" || n.DOI == "10.1000/priv" {
			t.Fatalf("invisible paper leaked into public subgraph: %+v", n)
		}
	}
	if len(subPub.Nodes) != 4 || len(subPub.Edges) != 4 {
		t.Fatalf("public subgraph got nodes=%d edges=%d, want 4/4", len(subPub.Nodes), len(subPub.Edges))
	}

	// 2. IncludeUnmatchedRefs exposes unmatched external ref AND completely hides private pP ref.
	subUnmatched, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		SeedPaperIDs:         []string{"pA"},
		Depth:                1,
		Direction:            graph.DirectionOutgoing,
		IncludeExternal:      true,
		IncludeUnmatchedRefs: true,
		AllowPrivate:         false,
	})
	if err != nil {
		t.Fatalf("GetSubgraph unmatched: %v", err)
	}
	foundUnmatched := false
	for _, n := range subUnmatched.Nodes {
		if n.PaperID == "pP" || n.DOI == "10.1000/priv" {
			t.Fatalf("private paper leaked via unmatched ref: %+v", n)
		}
		if n.DOI == "10.1000/unmatched" && !n.InLibrary {
			foundUnmatched = true
		}
	}
	if !foundUnmatched {
		t.Fatalf("expected unmatched external ref node in subgraph, got %+v", subUnmatched.Nodes)
	}

	// 3. Neighbors + co-citation & bibliographic coupling verification.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r-d-a', 'pD', 3, 'Alice (2022)', 'pA')`)
		return err
	}); err != nil {
		t.Fatalf("insert ref d->a: %v", err)
	}
	nbrsA, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:     "pA",
		Direction:       graph.DirectionBoth,
		IncludeExternal: false,
		AllowPrivate:    false,
	})
	if err != nil {
		t.Fatalf("Neighbors(pA): %v", err)
	}
	foundD := false
	for _, nb := range nbrsA.Items {
		if nb.Node.PaperID == "pD" {
			foundD = true
			if nb.Direction != graph.DirectionIncoming {
				t.Fatalf("pD direction = %q, want incoming", nb.Direction)
			}
			if nb.BibliographicCouplingCount != 2 {
				t.Fatalf("pD bibliographic coupling with pA = %d, want 2", nb.BibliographicCouplingCount)
			}
		}
	}
	if !foundD {
		t.Fatalf("expected pD as neighbor of pA, got %+v", nbrsA.Items)
	}

	// 4. Shortest paths: pA -> pP -> pE hidden when AllowPrivate=false, visible when AllowPrivate=true.
	pathsPub, err := svc.Paths(ctx, graph.PathsOptions{
		FromPaperID:     "pA",
		ToPaperID:       "pE",
		MaxHops:         4,
		Directed:        true,
		IncludeExternal: true,
		AllowPrivate:    false,
	})
	if err != nil {
		t.Fatalf("Paths public: %v", err)
	}
	if pathsPub.Found || len(pathsPub.Paths) != 0 {
		t.Fatalf("expected NO path through private paper pP for public caller, got %+v", pathsPub)
	}

	pathsOwner, err := svc.Paths(ctx, graph.PathsOptions{
		FromPaperID:     "pA",
		ToPaperID:       "pE",
		MaxHops:         4,
		Directed:        true,
		IncludeExternal: false,
		AllowPrivate:    true,
	})
	if err != nil {
		t.Fatalf("Paths owner: %v", err)
	}
	if !pathsOwner.Found || len(pathsOwner.Paths) != 1 || pathsOwner.Paths[0].Length != 2 {
		t.Fatalf("expected 1 path of length 2 for owner, got %+v", pathsOwner)
	}

	undir, err := svc.Paths(ctx, graph.PathsOptions{
		FromPaperID:     "pB",
		ToPaperID:       "pC",
		MaxHops:         4,
		MaxPaths:        5,
		Directed:        false,
		IncludeExternal: false,
		AllowPrivate:    false,
	})
	if err != nil {
		t.Fatalf("Paths undirected pB<->pC: %v", err)
	}
	if !undir.Found || len(undir.Paths) != 2 || undir.Paths[0].Length != 2 {
		t.Fatalf("expected 2 shortest undirected paths of length 2, got %+v", undir)
	}

	// 5. Context serves structured refs.raw without fulltext chunk snippets.
	ctxRes, err := svc.Context(ctx, graph.ContextOptions{
		PaperID:      "pA",
		PeerPaperID:  "pB",
		Direction:    graph.DirectionOutgoing,
		AllowPrivate: false,
	})
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	if len(ctxRes.Items) != 1 || ctxRes.Items[0].RawRef == "" {
		t.Fatalf("expected structured rawRef in Context, got %+v", ctxRes.Items)
	}

	if netHits.Load() != 0 {
		t.Fatalf("graph read operations made %d network requests, want 0", netHits.Load())
	}
}

func TestExpansionApprovalBudgetCachePrivacyAnd429(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	insertPaper(t, db, "seed-pub", 1, "UniquePaperTitleNeverSent", "10.1000/seed-attention", "", 2017, false, false, "Vaswani", "Ashish")
	insertPaper(t, db, "seed-priv", 2, "Confidential Draft", "10.1000/private-seed", "", 2024, true, false, "Secret", "Author")
	// Private library paper matching BERT (10.1000/cite-bert) -> completely hidden from !AllowPrivate callers!
	insertPaper(t, db, "priv-bert", 3, "My Private Copy of BERT", "10.1000/cite-bert", "", 2019, true, false, "Devlin", "Jacob")
	// Public library paper matching Bahdanau (10.1000/ref-bahdanau) -> unified into paper:pub-bahdanau!
	insertPaper(t, db, "pub-bahdanau", 4, "Neural Machine Translation", "10.1000/ref-bahdanau", "", 2015, false, false, "Bahdanau", "Dzmitry")

	oaSeed := readFixture(t, "openalex_seed.json")
	oaRefs := readFixture(t, "openalex_refs.json")
	oaCites := readFixture(t, "openalex_cites.json")
	s2Refs := readFixture(t, "s2_refs.json")
	s2Cites := readFixture(t, "s2_cites.json")

	var oaHits, s2Hits atomic.Int32
	var force429 atomic.Bool

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaHits.Add(1)
		if strings.Contains(strings.ToLower(r.URL.String()), "uniquepapertitleneversent") {
			t.Errorf("paper title leaked into OpenAlex request URL: %s", r.URL.String())
		}
		if force429.Load() {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/"):
			_, _ = w.Write(oaSeed)
		case strings.Contains(r.URL.RawQuery, "cites:"):
			_, _ = w.Write(oaCites)
		default:
			_, _ = w.Write(oaRefs)
		}
	}))
	defer oaSrv.Close()

	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s2Hits.Add(1)
		if strings.Contains(strings.ToLower(r.URL.String()), "uniquepapertitleneversent") {
			t.Errorf("paper title leaked into S2 request URL: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/references") {
			_, _ = w.Write(s2Refs)
			return
		}
		_, _ = w.Write(s2Cites)
	}))
	defer s2Srv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	auth := &fakeAuthorizer{approved: map[string]bool{}}
	limiter := newFakeLimiter()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	svc := graph.NewService(db, graph.ServiceOptions{
		CacheTTL:   24 * time.Hour,
		Now:        func() time.Time { return now },
		Privacy:    privMgr,
		Authorizer: auth,
		Limiter:    limiter,
		Providers: map[string]graph.Provider{
			graph.ProviderOpenAlex: graph.NewOpenAlexProvider(graph.ProviderConfig{
				BaseURL:    oaSrv.URL,
				APIKeyFunc: func(context.Context) string { return "secret-oa-key" },
				Privacy:    privMgr,
				Authorizer: auth,
				Limiter:    limiter,
				Now:        func() time.Time { return now },
			}),
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(graph.ProviderConfig{
				BaseURL:    s2Srv.URL,
				APIKeyFunc: func(context.Context) string { return "secret-s2-key" },
				Privacy:    privMgr,
				Authorizer: auth,
				Limiter:    limiter,
				Now:        func() time.Time { return now },
			}),
		},
	})

	// 1. Without approval -> preflight rejects with ErrApprovalRequired, 0 network hits.
	_, err := svc.CheckExpansionPreflight(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Direction: graph.DirectionBoth,
	})
	if !errors.Is(err, graph.ErrApprovalRequired) {
		t.Fatalf("preflight without approval err = %v, want ErrApprovalRequired", err)
	}
	if oaHits.Load() != 0 || s2Hits.Load() != 0 {
		t.Fatalf("unexpected network hits before approval: oa=%d s2=%d", oaHits.Load(), s2Hits.Load())
	}

	// 2. Approve both providers, try expanding a PRIVATE seed -> ErrPrivatePaper, 0 network hits.
	auth.approved[graph.ProviderOpenAlex] = true
	auth.approved[graph.ProviderSemanticScholar] = true

	if _, err = svc.CheckExpansionPreflight(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-priv"},
		Direction: graph.DirectionBoth,
	}); !errors.Is(err, graph.ErrPrivatePaper) {
		t.Fatalf("preflight private seed err = %v, want ErrPrivatePaper", err)
	}
	if _, err = svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-priv"},
		Direction: graph.DirectionBoth,
	}); !errors.Is(err, graph.ErrPrivatePaper) {
		t.Fatalf("PrepareExpansion private seed err = %v, want ErrPrivatePaper", err)
	}
	if oaHits.Load() != 0 || s2Hits.Load() != 0 {
		t.Fatalf("private seed triggered network hits: oa=%d s2=%d", oaHits.Load(), s2Hits.Load())
	}

	// 3. Strict request budget: MaxRequests=1 -> only 1 HTTP request made, BudgetExhausted=true.
	prepBudget, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionBoth,
		Budget:    graph.ExpandBudget{MaxRequests: 1, MaxNodes: 50, MaxEdges: 50},
	})
	if err != nil {
		t.Fatalf("PrepareExpansion tight budget: %v", err)
	}
	if !prepBudget.Summary.BudgetExhausted || prepBudget.Summary.RequestsUsed != 1 || oaHits.Load() != 1 {
		t.Fatalf("expected budget exhausted at 1 request, got summary=%+v oaHits=%d", prepBudget.Summary, oaHits.Load())
	}

	// 4. Full approved expansion across OpenAlex + S2 within budget, then commit to SQLite cache.
	oaHits.Store(0)
	s2Hits.Store(0)
	prep, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Direction: graph.DirectionBoth,
		Budget:    graph.ExpandBudget{MaxRequests: 10, MaxNodes: 100, MaxEdges: 100},
	})
	if err != nil {
		t.Fatalf("PrepareExpansion full: %v", err)
	}
	if prep.Summary.BudgetExhausted || prep.Summary.CacheHit {
		t.Fatalf("unexpected summary flags: %+v", prep.Summary)
	}
	if oaHits.Load() != 3 || s2Hits.Load() != 2 {
		t.Fatalf("expected 3 OpenAlex + 2 S2 HTTP requests, got oa=%d s2=%d", oaHits.Load(), s2Hits.Load())
	}

	var nodesAdded, edgesAdded int
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var aErr error
		nodesAdded, edgesAdded, aErr = graph.ApplyExpansionTx(ctx, tx, prep)
		return aErr
	}); err != nil {
		t.Fatalf("ApplyExpansionTx: %v", err)
	}
	if nodesAdded < 4 || edgesAdded < 4 {
		t.Fatalf("expected >=4 nodes and >=4 edges added, got nodes=%d edges=%d", nodesAdded, edgesAdded)
	}

	// 5. Repeat expansion without Force -> 100% cache hit, ZERO network requests.
	oaHits.Store(0)
	s2Hits.Store(0)
	pfCached, err := svc.CheckExpansionPreflight(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Direction: graph.DirectionBoth,
	})
	if err != nil || !pfCached.AllCached || pfCached.NeedsNetwork {
		t.Fatalf("expected preflight AllCached=true, got %+v err=%v", pfCached, err)
	}
	prepCached, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Direction: graph.DirectionBoth,
	})
	if err != nil || !prepCached.Summary.CacheHit || prepCached.Summary.RequestsUsed != 0 {
		t.Fatalf("expected cached expansion hit, got %+v err=%v", prepCached.Summary, err)
	}
	if oaHits.Load() != 0 || s2Hits.Load() != 0 {
		t.Fatalf("cached expansion hit network: oa=%d s2=%d", oaHits.Load(), s2Hits.Load())
	}

	// 6. Dynamic unification & strict private filtering:
	// - Bahdanau (public) -> unified as paper:pub-bahdanau (InLibrary=true) with S2 contexts
	// - BERT (private library paper) -> completely filtered out for AllowPrivate=false, visible for AllowPrivate=true!
	nbrsPub, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:     "seed-pub",
		Direction:       graph.DirectionBoth,
		IncludeExternal: true,
		AllowPrivate:    false,
	})
	if err != nil {
		t.Fatalf("Neighbors public after expansion: %v", err)
	}
	var sawBahdanauLib, sawS2Context, sawSeq2Seq bool
	for _, nb := range nbrsPub.Items {
		if nb.Node.DOI == "10.1000/cite-bert" || nb.Node.PaperID == "priv-bert" {
			t.Fatalf("PRIVATE paper BERT leaked into non-private neighbors: %+v", nb.Node)
		}
		if nb.Node.DOI == "10.1000/ref-bahdanau" {
			if !nb.Node.InLibrary || nb.Node.PaperID != "pub-bahdanau" {
				t.Fatalf("expected Bahdanau unified with public library paper, got %+v", nb.Node)
			}
			sawBahdanauLib = true
			if nb.IsInfluential && len(nb.Contexts) > 0 && len(nb.Intents) > 0 {
				sawS2Context = true
			}
		}
		if nb.Node.DOI == "10.1000/ref-seq2seq" && !nb.Node.InLibrary {
			sawSeq2Seq = true
		}
	}
	if !sawBahdanauLib || !sawS2Context || !sawSeq2Seq {
		t.Fatalf("missing expected cached neighbors: bahdanau=%v s2Ctx=%v seq2seq=%v items=%+v", sawBahdanauLib, sawS2Context, sawSeq2Seq, nbrsPub.Items)
	}

	// Owner with AllowPrivate=true sees priv-bert unified cleanly.
	nbrsOwner, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:     "seed-pub",
		Direction:       graph.DirectionIncoming,
		IncludeExternal: true,
		AllowPrivate:    true,
	})
	if err != nil {
		t.Fatalf("Neighbors owner: %v", err)
	}
	foundPrivBert := false
	for _, nb := range nbrsOwner.Items {
		if nb.Node.PaperID == "priv-bert" && nb.Node.InLibrary {
			foundPrivBert = true
		}
	}
	if !foundPrivBert {
		t.Fatalf("expected owner to see priv-bert unified in incoming neighbors, got %+v", nbrsOwner.Items)
	}

	// 7. HTTP 429 on forced expansion -> pauses limiter & returns *RateLimitError.
	force429.Store(true)
	_, err = svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionReferences,
		Force:     true,
	})
	var rlErr *graph.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter != 45*time.Second {
		t.Fatalf("expected RateLimitError(45s) on 429, got %v", err)
	}
	if limiter.pauses[graph.ProviderOpenAlex] != 45*time.Second || limiter.retryAfters[graph.ProviderOpenAlex] != 45*time.Second {
		t.Fatalf("expected limiter Pause & RecordRetryAfter = 45s, got pauses=%+v retryAfters=%+v", limiter.pauses, limiter.retryAfters)
	}

	// 8. Offline mode blocks forced expansion with zero HTTP hits.
	force429.Store(false)
	oaHits.Store(0)
	privMgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeOffline))
	_, err = svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"seed-pub"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionReferences,
		Force:     true,
	})
	if !errors.Is(err, graph.ErrOutboundDenied) {
		t.Fatalf("expected ErrOutboundDenied in offline mode, got %v", err)
	}
	if oaHits.Load() != 0 {
		t.Fatalf("offline mode sent %d HTTP requests, want 0", oaHits.Load())
	}
}

// TestS2NeverCachesLocalMetadataOrLeaksAfterPrivate covers the regression:
// S2 returns 404 -> zero nodes cached (never copies local title/venue into graph_nodes),
// and marking a previously expanded paper private hides it completely from !AllowPrivate callers.
func TestS2NeverCachesLocalMetadataOrLeaksAfterPrivate(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	insertPaper(t, db, "p-embargo", 1, "CONFIDENTIAL EMBARGOED DRAFT TITLE", "10.1000/embargo-draft", "", 2025, false, false, "Secret", "Lab")

	s2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s2Srv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	auth := &fakeAuthorizer{approved: map[string]bool{graph.ProviderSemanticScholar: true}}
	svc := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Providers: map[string]graph.Provider{
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(graph.ProviderConfig{
				BaseURL:    s2Srv.URL,
				Privacy:    privMgr,
				Authorizer: auth,
			}),
		},
	})

	prep, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p-embargo"},
		Providers: []string{graph.ProviderSemanticScholar},
		Direction: graph.DirectionBoth,
	})
	if err != nil {
		t.Fatalf("PrepareExpansion 404: %v", err)
	}
	if len(prep.Nodes) != 0 || len(prep.Edges) != 0 {
		t.Fatalf("expected 0 nodes/edges cached on S2 404, got nodes=%+v edges=%+v", prep.Nodes, prep.Edges)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := graph.ApplyExpansionTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("ApplyExpansionTx: %v", err)
	}

	// Mark paper private; also insert an upstream cached node for it and verify !AllowPrivate NEVER sees it.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE papers SET private = 1 WHERE id = 'p-embargo'`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO graph_nodes (id, title, authors, year, venue, doi, url, updated_at) VALUES ('doi:10.1000/embargo-draft', 'Upstream Title', '[]', 2025, 'Conf', '10.1000/embargo-draft', '', 1000)`)
		return err
	}); err != nil {
		t.Fatalf("mark private + seed cache: %v", err)
	}

	sub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{IncludeExternal: true, AllowPrivate: false})
	if err != nil {
		t.Fatalf("GetSubgraph {}: %v", err)
	}
	if len(sub.Nodes) != 0 {
		t.Fatalf("unseeded GetSubgraph leaked private cached node: %+v", sub.Nodes)
	}

	if _, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedNodeID:      "doi:10.1000/embargo-draft",
		IncludeExternal: true,
		AllowPrivate:    false,
	}); !errors.Is(err, graph.ErrNotFound) {
		t.Fatalf("Neighbors(private cached nodeId) err = %v, want ErrNotFound", err)
	}
}

// TestAcquireBeforeDeductAndQuotaExceeded covers the regression:
// Acquire failure deducts 0 budget and 0 quota, and QuotaExceededError propagates intact.
func TestAcquireBeforeDeductAndQuotaExceeded(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	insertPaper(t, db, "p1", 1, "Seed", "10.1000/s1", "", 2024, false, false, "A", "B")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	auth := &fakeAuthorizer{approved: map[string]bool{graph.ProviderSemanticScholar: true}}

	// 1. Acquire fails (paused pool) -> 0 quota reservations, 0 budget consumed, 0 HTTP calls!
	limPaused := newFakeLimiter()
	limPaused.acquireErr = &graph.RateLimitError{Provider: graph.ProviderSemanticScholar, RetryAfter: 12 * time.Second}
	svcPaused := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Limiter:    limPaused,
		Providers: map[string]graph.Provider{
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(graph.ProviderConfig{
				BaseURL:    srv.URL,
				Privacy:    privMgr,
				Authorizer: auth,
				Limiter:    limPaused,
			}),
		},
	})
	prep, err := svcPaused.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Providers: []string{graph.ProviderSemanticScholar},
		Direction: graph.DirectionReferences,
		Budget:    graph.ExpandBudget{MaxRequests: 1, MaxNodes: 10, MaxEdges: 10},
	})
	var rlErr *graph.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter != 12*time.Second {
		t.Fatalf("expected RateLimitError(12s), got %v", err)
	}
	if prep.Summary.RequestsUsed != 0 || limPaused.quotaCalls[graph.ProviderSemanticScholar] != 0 || hits.Load() != 0 {
		t.Fatalf("Acquire failure leaked budget/quota: reqUsed=%d quotaCalls=%d hits=%d", prep.Summary.RequestsUsed, limPaused.quotaCalls[graph.ProviderSemanticScholar], hits.Load())
	}

	// 2. ReserveQuota returns QuotaExceededError -> propagates as *QuotaExceededError, 0 budget consumed, 0 HTTP calls!
	limQuota := newFakeLimiter()
	limQuota.quotaErr = &graph.QuotaExceededError{Provider: graph.ProviderSemanticScholar, Message: "daily limit"}
	svcQuota := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Limiter:    limQuota,
		Providers: map[string]graph.Provider{
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(graph.ProviderConfig{
				BaseURL:    srv.URL,
				Privacy:    privMgr,
				Authorizer: auth,
				Limiter:    limQuota,
			}),
		},
	})
	prepQ, err := svcQuota.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Providers: []string{graph.ProviderSemanticScholar},
		Direction: graph.DirectionReferences,
		Budget:    graph.ExpandBudget{MaxRequests: 1, MaxNodes: 10, MaxEdges: 10},
	})
	var qErr *graph.QuotaExceededError
	if !errors.As(err, &qErr) {
		t.Fatalf("expected *QuotaExceededError, got %v", err)
	}
	if prepQ.Summary.RequestsUsed != 0 || hits.Load() != 0 {
		t.Fatalf("QuotaExceeded leaked budget: reqUsed=%d hits=%d", prepQ.Summary.RequestsUsed, hits.Load())
	}
}

// TestNodeEdgeTruncationDoesNotPoisonCacheAndPartialApprovalCacheHit covers the regression.
func TestNodeEdgeTruncationDoesNotPoisonCacheAndPartialApprovalCacheHit(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	insertPaper(t, db, "p1", 1, "Attention", "10.1000/seed-attention", "", 2017, false, false, "Vaswani", "A.")

	oaSeed := readFixture(t, "openalex_seed.json")
	oaRefs := readFixture(t, "openalex_refs.json")
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/works/") {
			_, _ = w.Write(oaSeed)
			return
		}
		_, _ = w.Write(oaRefs)
	}))
	defer oaSrv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	// Only OpenAlex is approved; Semantic Scholar is unapproved.
	auth := &fakeAuthorizer{approved: map[string]bool{graph.ProviderOpenAlex: true}}
	svc := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Providers: map[string]graph.Provider{
			graph.ProviderOpenAlex: graph.NewOpenAlexProvider(graph.ProviderConfig{
				BaseURL:    oaSrv.URL,
				Privacy:    privMgr,
				Authorizer: auth,
			}),
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(graph.ProviderConfig{
				BaseURL:    "http://127.0.0.1:1",
				Privacy:    privMgr,
				Authorizer: auth,
			}),
		},
	})

	// 1. Expand with MaxNodes=2 (seed + 1 ref; 2nd ref truncated!) -> must NOT write graph_expansions watermark!
	prepTrunc, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionReferences,
		Budget:    graph.ExpandBudget{MaxRequests: 5, MaxNodes: 2, MaxEdges: 10},
	})
	if err != nil {
		t.Fatalf("PrepareExpansion truncated: %v", err)
	}
	if !prepTrunc.Summary.BudgetExhausted || len(prepTrunc.Records) != 0 {
		t.Fatalf("expected BudgetExhausted=true and 0 cache watermarks on truncation, got summary=%+v records=%+v", prepTrunc.Summary, prepTrunc.Records)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := graph.ApplyExpansionTx(ctx, tx, prepTrunc)
		return err
	}); err != nil {
		t.Fatalf("ApplyExpansionTx truncated: %v", err)
	}

	// Subsequent preflight with larger MaxNodes must NOT treat truncated run as fresh cache hit!
	pfAfterTrunc, err := svc.CheckExpansionPreflight(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionReferences,
		Budget:    graph.ExpandBudget{MaxRequests: 5, MaxNodes: 100, MaxEdges: 100},
	})
	if err != nil || pfAfterTrunc.AllCached || !pfAfterTrunc.NeedsNetwork {
		t.Fatalf("truncated batch poisoned cache: preflight=%+v err=%v", pfAfterTrunc, err)
	}

	// 2. Now run full expansion with sufficient budget -> writes cache watermark for OpenAlex.
	prepFull, err := svc.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Providers: []string{graph.ProviderOpenAlex},
		Direction: graph.DirectionReferences,
		Budget:    graph.ExpandBudget{MaxRequests: 5, MaxNodes: 100, MaxEdges: 100},
	})
	if err != nil || len(prepFull.Records) != 1 {
		t.Fatalf("PrepareExpansion full = records:%d err=%v", len(prepFull.Records), err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := graph.ApplyExpansionTx(ctx, tx, prepFull)
		return err
	}); err != nil {
		t.Fatalf("ApplyExpansionTx full: %v", err)
	}

	// 3. Omit Providers (only OpenAlex is approved & cached; S2 is unapproved) -> AllCached MUST be true!
	pfOmitted, err := svc.CheckExpansionPreflight(ctx, graph.ExpandRequest{
		LibraryID: "lib1",
		SeedIDs:   []string{"p1"},
		Direction: graph.DirectionReferences,
	})
	if err != nil || !pfOmitted.AllCached || pfOmitted.NeedsNetwork {
		t.Fatalf("expected omitted-providers preflight AllCached=true when sole approved provider is cached, got %+v err=%v", pfOmitted, err)
	}
}

// TestCorruptJSONFailsExplicitly covers the regression (never swallow JSON decode errors).
func TestCorruptJSONFailsExplicitly(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	insertPaper(t, db, "p1", 1, "Seed", "10.1000/c1", "", 2024, false, false, "A", "B")
	// Store valid JSON object (passes sqlite json_valid CHECK) that is NOT a JSON string array!
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO graph_nodes (id, title, authors, doi, updated_at) VALUES ('doi:10.1000/c1', 'Seed', '[]', '10.1000/c1', 1000)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO graph_nodes (id, title, authors, doi, updated_at) VALUES ('doi:10.1000/c2', 'Peer', '{}', '10.1000/c2', 1000)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO graph_edges (id, citing_node_id, cited_node_id, source, contexts, intents, is_influential, fetched_at) VALUES ('e1', 'doi:10.1000/c1', 'doi:10.1000/c2', 'openalex', '[]', '[]', 0, 1000)`)
		return err
	}); err != nil {
		t.Fatalf("seed malformed authors json: %v", err)
	}

	svc := graph.NewService(db, graph.ServiceOptions{})
	if _, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:     "p1",
		IncludeExternal: true,
		AllowPrivate:    true,
	}); err == nil {
		t.Fatal("expected error decoding malformed graph_nodes.authors JSON, got nil")
	}
}

// Test10kPaperNeighborsAndPathsPerformance seeds the reviewer's exact
// 10k-paper fixture (10k papers, 30k paper_creators, 300k refs [5 matched + 25 unmatched/paper],
// 5k graph_nodes, 20k graph_edges) and verifies indexed query plans and interactive latency.
func Test10kPaperNeighborsAndPathsPerformance(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 10k-paper benchmark in -short mode")
	}
	ctx := context.Background()
	db := openTestDB(t)

	const (
		numPapers     = 10000
		matchedPer    = 5
		unmatchedPer  = 25
		numGraphNodes = 5000
		numGraphEdges = 20000
	)

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		pStmt, err := tx.Prepare(`INSERT INTO papers (id, seq, status, type, title, year, venue, doi, citation_key, private, added_at, updated_at) VALUES (?, ?, 'ok', 'article', ?, ?, 'Conf', ?, ?, 0, 1000, 1000)`)
		if err != nil {
			return err
		}
		defer pStmt.Close()
		cStmt, err := tx.Prepare(`INSERT INTO creators (id, family, given) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		defer cStmt.Close()
		pcStmt, err := tx.Prepare(`INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', ?)`)
		if err != nil {
			return err
		}
		defer pcStmt.Close()

		for i := 0; i < numPapers; i++ {
			pid := fmt.Sprintf("p%05d", i)
			doi := fmt.Sprintf("10.1000/p%05d", i)
			if _, err := pStmt.Exec(pid, i+1, fmt.Sprintf("Paper Title %d", i), 2015+(i%10), doi, pid); err != nil {
				return err
			}
			for a := 0; a < 3; a++ {
				cid := fmt.Sprintf("c%05d_%d", i, a)
				if _, err := cStmt.Exec(cid, fmt.Sprintf("Author%d", i), fmt.Sprintf("G%d", a)); err != nil {
					return err
				}
				if _, err := pcStmt.Exec(pid, cid, a); err != nil {
					return err
				}
			}
		}

		rStmt, err := tx.Prepare(`INSERT INTO refs (id, paper_id, ordinal, raw, title, year, doi, matched_paper_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer rStmt.Close()
		refSeq := 0
		for i := 0; i < numPapers; i++ {
			pid := fmt.Sprintf("p%05d", i)
			for m := 1; m <= matchedPer; m++ {
				refSeq++
				tgt := (i + m) % numPapers
				tpid := fmt.Sprintf("p%05d", tgt)
				if _, err := rStmt.Exec(fmt.Sprintf("r%d", refSeq), pid, m, "Ref raw", "Matched", 2020, fmt.Sprintf("10.1000/%s", tpid), tpid); err != nil {
					return err
				}
			}
			for u := 1; u <= unmatchedPer; u++ {
				refSeq++
				if _, err := rStmt.Exec(fmt.Sprintf("r%d", refSeq), pid, matchedPer+u, fmt.Sprintf("Unmatched %d-%d", i, u), "External Ref", 2018, nil, nil); err != nil {
					return err
				}
			}
		}

		gnStmt, err := tx.Prepare(`INSERT INTO graph_nodes (id, title, authors, year, venue, doi, url, updated_at) VALUES (?, ?, '["Ext Author"]', 2021, 'Venue', ?, '', 1000)`)
		if err != nil {
			return err
		}
		defer gnStmt.Close()
		for i := 0; i < numGraphNodes; i++ {
			nid := fmt.Sprintf("doi:10.2000/ext%05d", i)
			if _, err := gnStmt.Exec(nid, fmt.Sprintf("External Work %d", i), fmt.Sprintf("10.2000/ext%05d", i)); err != nil {
				return err
			}
		}

		geStmt, err := tx.Prepare(`INSERT INTO graph_edges (id, citing_node_id, cited_node_id, source, contexts, intents, is_influential, fetched_at) VALUES (?, ?, ?, 'openalex', '[]', '[]', 0, 1000)`)
		if err != nil {
			return err
		}
		defer geStmt.Close()
		for i := 0; i < numGraphEdges; i++ {
			srcIdx := i % numGraphNodes
			hop := (i / numGraphNodes) + 1
			dstIdx := (srcIdx + hop*13) % numGraphNodes
			u := fmt.Sprintf("doi:10.2000/ext%05d", srcIdx)
			v := fmt.Sprintf("doi:10.2000/ext%05d", dstIdx)
			if _, err := geStmt.Exec(fmt.Sprintf("ge%d", i), u, v); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 10k fixture: %v", err)
	}

	// Verify EXPLAIN QUERY PLAN uses our refs indexes (no full table SCAN refs).
	for _, check := range []struct {
		query string
		want  string
	}{
		{`EXPLAIN QUERY PLAN SELECT id FROM refs WHERE paper_id = 'p00001' ORDER BY ordinal`, "refs_paper_ordinal"},
		{`EXPLAIN QUERY PLAN SELECT id FROM refs WHERE matched_paper_id = 'p00001'`, "refs_matched_paper"},
	} {
		rows, err := db.Reader().QueryContext(ctx, check.query)
		if err != nil {
			t.Fatalf("EXPLAIN failed: %v", err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			_ = rows.Scan(&id, &parent, &notused, &detail)
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		rows.Close()
		if !regexp.MustCompile(`SEARCH \w+ USING (COVERING )?INDEX ` + check.want + `\b`).MatchString(plan.String()) {
			t.Fatalf("query plan does not search via index %s:\n%s", check.want, plan.String())
		}
	}

	svc := graph.NewService(db, graph.ServiceOptions{})

	t0 := time.Now()
	nbr1, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:          "p00100",
		Direction:            graph.DirectionBoth,
		IncludeExternal:      true,
		IncludeUnmatchedRefs: false,
		AllowPrivate:         false,
	})
	dNbr1 := time.Since(t0)
	if err != nil || len(nbr1.Items) != 10 {
		t.Fatalf("Neighbors(matched) = len:%d err:%v", len(nbr1.Items), err)
	}

	t1 := time.Now()
	nbr2, err := svc.Neighbors(ctx, graph.NeighborsOptions{
		SeedPaperID:          "p00100",
		Direction:            graph.DirectionBoth,
		IncludeExternal:      true,
		IncludeUnmatchedRefs: true,
		AllowPrivate:         false,
	})
	dNbr2 := time.Since(t1)
	if err != nil || len(nbr2.Items) != 35 {
		t.Fatalf("Neighbors(unmatched) = len:%d err:%v", len(nbr2.Items), err)
	}

	t2 := time.Now()
	pDir, err := svc.Paths(ctx, graph.PathsOptions{
		FromPaperID:     "p00100",
		ToPaperID:       "p00115",
		MaxHops:         4,
		MaxPaths:        5,
		Directed:        true,
		IncludeExternal: true,
		AllowPrivate:    false,
	})
	dPathsDir := time.Since(t2)
	if err != nil || !pDir.Found || pDir.Paths[0].Length != 3 {
		t.Fatalf("Paths(directed) = found:%v paths:%+v err:%v", pDir.Found, pDir.Paths, err)
	}

	t3 := time.Now()
	pUndir, err := svc.Paths(ctx, graph.PathsOptions{
		FromPaperID:     "p00100",
		ToPaperID:       "p05000",
		MaxHops:         6,
		MaxPaths:        5,
		Directed:        false,
		IncludeExternal: true,
		AllowPrivate:    false,
	})
	dPathsUndir := time.Since(t3)
	if err != nil || pUndir.Found {
		t.Fatalf("Paths(undirected miss) = found:%v err:%v", pUndir.Found, err)
	}

	t.Logf("10k-paper benchmark: Neighbors(matched)=%s Neighbors(unmatched)=%s Paths(dir,4)=%s Paths(undir,6)=%s",
		dNbr1.Round(time.Microsecond), dNbr2.Round(time.Microsecond), dPathsDir.Round(time.Microsecond), dPathsUndir.Round(time.Microsecond))

	// Generous CI/race bounds (normal-mode targets: Neighbors < 50ms, Paths < 200ms).
	if dNbr1 > 1500*time.Millisecond {
		t.Fatalf("Neighbors(matched) too slow: %s (want < 1.5s)", dNbr1)
	}
	if dNbr2 > 1500*time.Millisecond {
		t.Fatalf("Neighbors(unmatched) too slow: %s (want < 1.5s)", dNbr2)
	}
	if dPathsDir > 2*time.Second {
		t.Fatalf("Paths(directed) too slow: %s (want < 2s)", dPathsDir)
	}
	if dPathsUndir > 2*time.Second {
		t.Fatalf("Paths(undirected) too slow: %s (want < 2s)", dPathsUndir)
	}
}

func TestGetSubgraph_CollectionSeeds(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	insertPaper(t, db, "pRoot", 1, "Root Collection Paper", "10.1000/r1", "", 2021, false, false, "Auth", "A.")
	insertPaper(t, db, "pChildEmpty", 2, "Child Paper Without Refs", "10.1000/c1", "", 2021, false, false, "Auth", "B.")
	insertPaper(t, db, "pChildSrc", 3, "Child Source Paper", "10.1000/c2", "", 2022, false, false, "Auth", "C.")
	insertPaper(t, db, "pTarget", 4, "Target Paper", "10.1000/t1", "", 2020, false, false, "Auth", "D.")
	insertPaper(t, db, "pPriv", 5, "Private Collection Paper", "10.1000/priv", "", 2022, true, false, "Auth", "E.")

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := library.SaveParsedRefsTx(ctx, tx, "pChildSrc", []library.ParsedRef{
			{Ordinal: 1, Raw: "Target 2020", Title: "Target Paper", DOI: "10.1000/t1"},
			{Ordinal: 2, Raw: "Priv 2022", Title: "Private Collection Paper", DOI: "10.1000/priv"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO collections (id, parent_id, name, position) VALUES ('col-root', NULL, 'Root', 0)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO collections (id, parent_id, name, position) VALUES ('col-child', 'col-root', 'Child', 0)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO collections (id, parent_id, name, position) VALUES ('col-empty', NULL, 'Empty', 1)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO collection_papers (collection_id, paper_id) VALUES ('col-root', 'pRoot')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO collection_papers (collection_id, paper_id) VALUES ('col-child', 'pChildEmpty'), ('col-child', 'pChildSrc'), ('col-child', 'pPriv')`); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed collection fixtures: %v", err)
	}

	svc := graph.NewService(db, graph.ServiceOptions{})

	// 1. Empty collection returns empty subgraph without falling back to full library.
	emptySub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		CollectionID: "col-empty",
		AllowPrivate: false,
	})
	if err != nil {
		t.Fatalf("GetSubgraph empty collection: %v", err)
	}
	if len(emptySub.Nodes) != 0 || len(emptySub.Edges) != 0 {
		t.Fatalf("empty collection subgraph = %+v, want 0 nodes/edges", emptySub)
	}

	// 2. Non-recursive collection only includes direct collection members.
	flatSub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		CollectionID: "col-root",
		Recursive:    false,
		Depth:        1,
		AllowPrivate: false,
	})
	if err != nil {
		t.Fatalf("GetSubgraph flat collection: %v", err)
	}
	if len(flatSub.SeedNodeIDs) != 1 || flatSub.SeedNodeIDs[0] != "paper:pRoot" || len(flatSub.Nodes) != 1 {
		t.Fatalf("flat collection subgraph = seeds:%v nodes:%d, want [paper:pRoot] and 1 node",
			flatSub.SeedNodeIDs, len(flatSub.Nodes))
	}

	// 3. Recursive collection includes child members, excludes private papers, and expands 1-hop.
	colSub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		CollectionID: "col-root",
		Recursive:    true,
		Depth:        1,
		AllowPrivate: false,
	})
	if err != nil {
		t.Fatalf("GetSubgraph recursive collection: %v", err)
	}
	if len(colSub.SeedNodeIDs) != 3 || len(colSub.Nodes) != 4 || len(colSub.Edges) != 1 {
		t.Fatalf("collection subgraph = seeds:%v nodes:%d edges:%d, want 3 seeds, 4 nodes, 1 edge",
			colSub.SeedNodeIDs, len(colSub.Nodes), len(colSub.Edges))
	}

	// 4. Recursive with AllowPrivate=true includes private member.
	privSub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{
		CollectionID: "col-root",
		Recursive:    true,
		Depth:        1,
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("GetSubgraph recursive collection (allowPrivate): %v", err)
	}
	if len(privSub.SeedNodeIDs) != 4 {
		t.Fatalf("allowPrivate collection seeds = %v, want 4 seeds", privSub.SeedNodeIDs)
	}

	// 5. Unknown or whitespace collection IDs return ErrNotFound / ErrInvalidInput.
	if _, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{CollectionID: "nonexistent-col"}); !errors.Is(err, graph.ErrNotFound) {
		t.Fatalf("GetSubgraph unknown collection err = %v, want ErrNotFound", err)
	}
	if sub, err := svc.GetSubgraph(ctx, graph.SubgraphOptions{CollectionID: "   "}); !errors.Is(err, graph.ErrInvalidInput) {
		t.Fatalf("GetSubgraph(CollectionID='   ') err = %v (nodes=%d), want ErrInvalidInput", err, len(sub.Nodes))
	}
}
