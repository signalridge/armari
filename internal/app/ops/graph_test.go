package ops_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

type opsTestGraphAuth struct {
	approved map[string]bool
}

func (a *opsTestGraphAuth) Authorize(_ context.Context, req graph.AuthRequest) error {
	if req.Private {
		return graph.ErrPrivatePaper
	}
	if !a.approved[req.Provider] {
		return graph.ErrApprovalRequired
	}
	return nil
}

type fakeGraphJobBackend struct {
	jobs  map[string]model.Job
	onEnq func(ctx context.Context, tx *sql.Tx, in ops.EnqueueJobInput) (model.Job, error)
}

func (b *fakeGraphJobBackend) ListJobs(_ context.Context, _ ops.JobListFilter) ([]model.Job, model.JobStats, error) {
	return nil, model.JobStats{}, nil
}
func (b *fakeGraphJobBackend) GetJob(_ context.Context, id string, _, _ bool) (model.Job, error) {
	j, ok := b.jobs[id]
	if !ok {
		return model.Job{}, errs.New(errs.CodeNotFound, "job not found")
	}
	return j, nil
}
func (b *fakeGraphJobBackend) CancelJob(_ context.Context, _ string, _, _ bool) (model.Job, error) {
	return model.Job{}, nil
}
func (b *fakeGraphJobBackend) RetryJob(_ context.Context, _ string, _, _ bool) (model.Job, error) {
	return model.Job{}, nil
}
func (b *fakeGraphJobBackend) RetryJobsByStatus(_ context.Context, _ string, _, _ bool) (sched.BatchRetryResult, error) {
	return sched.BatchRetryResult{}, nil
}
func (b *fakeGraphJobBackend) PauseJobs(_ context.Context) error  { return nil }
func (b *fakeGraphJobBackend) ResumeJobs(_ context.Context) error { return nil }
func (b *fakeGraphJobBackend) EnqueueJob(_ context.Context, in ops.EnqueueJobInput) (model.Job, error) {
	j := model.Job{ID: "river:100", Kind: in.Kind, PaperID: in.PaperID, Status: model.JobDone}
	b.jobs[j.ID] = j
	return j, nil
}
func (b *fakeGraphJobBackend) EnqueueJobTx(ctx context.Context, tx *sql.Tx, in ops.EnqueueJobInput) (model.Job, error) {
	if b.onEnq != nil {
		return b.onEnq(ctx, tx, in)
	}
	j := model.Job{ID: "river:100", Kind: in.Kind, PaperID: in.PaperID, Status: model.JobDone}
	b.jobs[j.ID] = j
	return j, nil
}

func TestGraphOpsRegistryReadVisibilityPaginationAndExpand(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('p1', 1, 'ok', 'article', 'Alpha Seed', 2023, '10.1000/alpha', 'alpha2023', 0, 1000, 1000)`,
			`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('p2', 2, 'ok', 'article', 'Beta Ref', 2021, '10.1000/beta', 'beta2021', 0, 1000, 1000)`,
			`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('p3', 3, 'ok', 'article', 'Gamma Root', 2019, '10.1000/gamma', 'gamma2019', 0, 1000, 1000)`,
			`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('pPriv', 4, 'ok', 'article', 'Private Bridge', 2022, '10.1000/priv-bridge', 'priv2022', 1, 1000, 1000)`,
			`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('p4', 5, 'ok', 'article', 'Delta Beyond Private', 2020, '10.1000/delta', 'delta2020', 0, 1000, 1000)`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		y2021, y2019, y2022, y2020 := 2021, 2019, 2022, 2020
		if err := library.SaveParsedRefsTx(ctx, tx, "p1", []library.ParsedRef{
			{Ordinal: 1, Raw: "BetaAuthor (2021) Beta Ref", Title: "Beta Ref", Year: &y2021, DOI: "10.1000/beta"},
			{Ordinal: 2, Raw: "Private (2022) Private Bridge", Title: "Private Bridge", Year: &y2022, DOI: "10.1000/priv-bridge"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		if err := library.SaveParsedRefsTx(ctx, tx, "p2", []library.ParsedRef{
			{Ordinal: 1, Raw: "Gamma (2019) Gamma Root", Title: "Gamma Root", Year: &y2019, DOI: "10.1000/gamma"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		return library.SaveParsedRefsTx(ctx, tx, "pPriv", []library.ParsedRef{
			{Ordinal: 1, Raw: "Delta (2020) Delta Beyond Private", Title: "Delta Beyond Private", Year: &y2020, DOI: "10.1000/delta"},
		}, library.RematchOptions{})
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	var oaHits atomic.Int32
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/works/") {
			if strings.Contains(r.URL.Path, "beta") {
				_, _ = w.Write([]byte(`{"id":"https://openalex.org/W101","doi":"https://doi.org/10.1000/beta","title":"Beta Ref","publication_year":2021,"referenced_works":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"id":"https://openalex.org/W100",
				"doi":"https://doi.org/10.1000/alpha",
				"title":"Alpha Seed",
				"publication_year":2023,
				"referenced_works":["https://openalex.org/W200"]
			}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"https://openalex.org/W200","doi":"https://doi.org/10.1000/ext-new","title":"External Discovered","publication_year":2018}]}`))
	}))
	defer oaSrv.Close()

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	auth := &opsTestGraphAuth{approved: map[string]bool{}}
	graphSvc := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Providers: map[string]graph.Provider{
			graph.ProviderOpenAlex: graph.NewOpenAlexProvider(graph.ProviderConfig{
				BaseURL:    oaSrv.URL,
				Privacy:    privMgr,
				Authorizer: auth,
			}),
		},
	})

	var nextJobID atomic.Int64
	var enqueuedPaperIDs []string
	jobBackend := &fakeGraphJobBackend{jobs: make(map[string]model.Job)}
	jobBackend.onEnq = func(ctx context.Context, tx *sql.Tx, in ops.EnqueueJobInput) (model.Job, error) {
		if in.PaperID == "" {
			t.Errorf("expected non-empty PaperID on per-seed graph_expand job, got empty")
		}
		enqueuedPaperIDs = append(enqueuedPaperIDs, in.PaperID)
		var args pipeline.GraphExpandJobArgs
		if err := json.Unmarshal(in.Payload, &args); err != nil {
			return model.Job{}, err
		}
		prep, err := graphSvc.PrepareExpansion(ctx, graph.ExpandRequest{
			LibraryID: args.LibraryID,
			SeedIDs:   []string{args.PaperID},
			Providers: args.Providers,
			Direction: args.Direction,
			Budget: graph.ExpandBudget{
				MaxRequests: args.MaxRequests,
				MaxNodes:    args.MaxNodes,
				MaxEdges:    args.MaxEdges,
			},
			Force: args.Force,
		})
		if err != nil {
			return model.Job{}, err
		}
		if _, _, err := graph.ApplyExpansionTx(ctx, tx, prep); err != nil {
			return model.Job{}, err
		}
		jobID := "river:" + string(rune('1'+nextJobID.Add(1)))
		j := model.Job{ID: jobID, Kind: in.Kind, PaperID: in.PaperID, Status: model.JobDone}
		jobBackend.jobs[jobID] = j
		return j, nil
	}

	reg := op.NewRegistry()
	bus := event.NewBus(event.Options{})
	if err := ops.RegisterGraph(reg, ops.GraphDeps{
		CommonDeps: ops.CommonDeps{DB: db},
		Graph:      graphSvc,
		Jobs:       jobBackend,
		Bus:        bus,
		ShortWait:  500 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterGraph: %v", err)
	}

	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "lib-1",
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeOnline, op.ScopeWrite),
		AllowPrivate: true,
	}
	remoteReadOnly := op.Caller{
		Transport:    op.TransportHTTP,
		Locality:     op.LocalityRemote,
		LibraryID:    "lib-1",
		Principal:    "remote-agent",
		Scopes:       op.NewScopes(op.ScopeRead),
		AllowPrivate: true,
	}

	// 1. Fail-closed check when GraphDeps.Graph is nil.
	unwiredReg := op.NewRegistry()
	if err := ops.RegisterGraph(unwiredReg, ops.GraphDeps{CommonDeps: ops.CommonDeps{DB: db}}); err != nil {
		t.Fatalf("RegisterGraph unwired: %v", err)
	}
	for _, tc := range []struct {
		name string
		in   any
	}{
		{"graph.get", ops.GraphGetIn{}},
		{"graph.neighbors", ops.GraphNeighborsIn{Selector: &op.Selector{ID: "p1"}}},
		{"graph.paths", ops.GraphPathsIn{From: op.Selector{ID: "p1"}, To: op.Selector{ID: "p2"}}},
		{"graph.context", ops.GraphContextIn{Selector: op.Selector{ID: "p1"}}},
		{"graph.expand", ops.GraphExpandIn{Seeds: []op.Selector{{ID: "p1"}}}},
	} {
		_, uErr := invokeOp[map[string]any](t, unwiredReg, owner, tc.name, tc.in)
		if uErr == nil || uErr.Code != errs.CodeUnavailable {
			t.Fatalf("unwired %s err = %v, want unavailable", tc.name, uErr)
		}
	}

	// 2. graph.get: remote caller hides pPriv; private seed returns notFound.
	resRemoteGet, opErr := invokeOp[ops.GraphGetOut](t, reg, remoteReadOnly, "graph.get", ops.GraphGetIn{
		Seeds: []op.Selector{{ID: "p1"}},
		Depth: 1,
	})
	if opErr != nil {
		t.Fatalf("remote graph.get: %v", opErr)
	}
	for _, n := range resRemoteGet.Nodes {
		if n.PaperID == "pPriv" {
			t.Fatalf("remote graph.get leaked private paper: %+v", n)
		}
	}
	_, opErr = invokeOp[ops.GraphGetOut](t, reg, remoteReadOnly, "graph.get", ops.GraphGetIn{
		Seeds: []op.Selector{{ID: "pPriv"}},
	})
	if opErr == nil || opErr.Code != errs.CodeNotFound {
		t.Fatalf("remote graph.get private seed err = %v, want notFound", opErr)
	}

	// 3. graph.neighbors: keyset cursor pagination + staleCursor + stability under insertion.
	page1, opErr := invokeOp[ops.GraphNeighborsOut](t, reg, owner, "graph.neighbors", ops.GraphNeighborsIn{
		Selector: &op.Selector{ID: "p1"},
		Sort:     graph.SortTitleAsc,
		Page:     op.Page{Limit: 1},
	})
	if opErr != nil || len(page1.Data) != 1 || page1.NextCursor == "" || page1.Data[0].Node.PaperID != "p2" {
		t.Fatalf("owner graph.neighbors page 1 = %+v err=%v", page1, opErr)
	}
	// Cross-visibility cursor -> staleCursor.
	_, opErr = invokeOp[ops.GraphNeighborsOut](t, reg, remoteReadOnly, "graph.neighbors", ops.GraphNeighborsIn{
		Selector: &op.Selector{ID: "p1"},
		Sort:     graph.SortTitleAsc,
		Page:     op.Page{Limit: 1, Cursor: page1.NextCursor},
	})
	if opErr == nil || opErr.Code != errs.CodeStaleCursor {
		t.Fatalf("cross-visibility cursor err = %v, want staleCursor", opErr)
	}
	// Insert a new neighbor sorting BEFORE page1 ("AAA First") -> keyset cursor must NOT duplicate "Beta Ref"!
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO papers (id, seq, status, type, title, year, doi, citation_key, private, added_at, updated_at) VALUES ('p0', 99, 'ok', 'article', 'AAA First', 2024, '10.1000/aaa', 'aaa2024', 0, 1000, 1000)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r-p1-p0', 'p1', 99, 'AAA', 'p0')`)
		return err
	}); err != nil {
		t.Fatalf("insert p0 ref: %v", err)
	}
	page2, opErr := invokeOp[ops.GraphNeighborsOut](t, reg, owner, "graph.neighbors", ops.GraphNeighborsIn{
		Selector: &op.Selector{ID: "p1"},
		Sort:     graph.SortTitleAsc,
		Page:     op.Page{Limit: 1, Cursor: page1.NextCursor},
	})
	if opErr != nil || len(page2.Data) != 1 || page2.Data[0].Node.PaperID != "pPriv" {
		t.Fatalf("keyset cursor page 2 should advance to pPriv without duplicating p2, got %+v err=%v", page2, opErr)
	}

	// 4. graph.paths + budget.maxBytes on empty result.
	pHidden, opErr := invokeOp[ops.GraphPathsOut](t, reg, remoteReadOnly, "graph.paths", ops.GraphPathsIn{
		From: op.Selector{ID: "p1"},
		To:   op.Selector{ID: "p4"},
	})
	if opErr != nil || pHidden.Found {
		t.Fatalf("remote graph.paths p1->p4 should NOT traverse private pPriv: %+v err=%v", pHidden, opErr)
	}
	_, opErr = invokeOp[ops.GraphPathsOut](t, reg, remoteReadOnly, "graph.paths", ops.GraphPathsIn{
		From:   op.Selector{ID: "p1"},
		To:     op.Selector{ID: "p4"},
		Budget: op.Budget{MaxBytes: 10},
	})
	if opErr == nil || opErr.Code != errs.CodeBudgetTooSmall || opErr.Details["minBytes"] == nil {
		t.Fatalf("empty graph.paths under budget=10 err = %+v, want budgetTooSmall with minBytes", opErr)
	}

	// Add a second path p1 -> p2 -> p4 so owner sees 2 shortest paths, then verify budget trims paths AND prunes out.Nodes.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r-p2-p4', 'p2', 99, 'Delta', 'p4')`)
		return err
	}); err != nil {
		t.Fatalf("insert r-p2-p4: %v", err)
	}
	twoPaths, opErr := invokeOp[ops.GraphPathsOut](t, reg, owner, "graph.paths", ops.GraphPathsIn{
		From:     op.Selector{ID: "p1"},
		To:       op.Selector{ID: "p4"},
		MaxPaths: 5,
	})
	if opErr != nil || !twoPaths.Found || len(twoPaths.Paths) != 2 {
		t.Fatalf("owner graph.paths two paths = %+v err=%v", twoPaths, opErr)
	}
	fullBytes, _ := json.Marshal(twoPaths)
	// Pick a budget strictly smaller than 2 paths + 4 nodes, large enough for 1 path + 3 nodes.
	trimBudget := len(fullBytes) - 80
	trimmedPaths, opErr := invokeOp[ops.GraphPathsOut](t, reg, owner, "graph.paths", ops.GraphPathsIn{
		From:     op.Selector{ID: "p1"},
		To:       op.Selector{ID: "p4"},
		MaxPaths: 5,
		Budget:   op.Budget{MaxBytes: trimBudget},
	})
	hasTruncWarn := false
	for _, w := range trimmedPaths.Warnings {
		if w.Code == errs.CodeTruncatedByBudget {
			hasTruncWarn = true
			break
		}
	}
	if opErr != nil || !hasTruncWarn || len(trimmedPaths.Paths) != 1 {
		t.Fatalf("budget-trimmed graph.paths = len:%d warnings:%+v err:%v (full=%d budget=%d)",
			len(trimmedPaths.Paths), trimmedPaths.Warnings, opErr, len(fullBytes), trimBudget)
	}
	keptNodeSet := make(map[string]bool)
	for _, nid := range trimmedPaths.Paths[0].NodeIDs {
		keptNodeSet[nid] = true
	}
	if len(trimmedPaths.Nodes) != len(keptNodeSet) {
		t.Fatalf("graph.paths budget trim did not prune out.Nodes: nodes=%d want=%d", len(trimmedPaths.Nodes), len(keptNodeSet))
	}
	for _, n := range trimmedPaths.Nodes {
		if !keptNodeSet[n.ID] {
			t.Fatalf("graph.paths out.Nodes contains orphaned node %q not in surviving path", n.ID)
		}
	}

	// 5. graph.context + budget.maxBytes on empty result.
	_, opErr = invokeOp[ops.GraphContextOut](t, reg, remoteReadOnly, "graph.context", ops.GraphContextIn{
		Selector: op.Selector{ID: "p3"},
		Budget:   op.Budget{MaxBytes: 10},
	})
	if opErr == nil || opErr.Code != errs.CodeBudgetTooSmall || opErr.Details["minBytes"] == nil {
		t.Fatalf("empty graph.context under budget=10 err = %+v, want budgetTooSmall with minBytes", opErr)
	}

	// 6. graph.expand: approval gate, private block, per-seed jobs, M-I-18 idempotency on cache hit.
	_, opErr = invokeOp[ops.GraphExpandOut](t, reg, remoteReadOnly, "graph.expand", ops.GraphExpandIn{
		Seeds: []op.Selector{{ID: "p1"}},
	})
	if opErr == nil || opErr.Code != errs.CodeInsufficientScope {
		t.Fatalf("graph.expand without ScopeOnline err = %v, want insufficientScope", opErr)
	}
	_, opErr = invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		Seeds:     []op.Selector{{ID: "p1"}},
		Direction: "references",
	})
	if opErr == nil || opErr.Code != errs.CodePolicyDenied || opErr.Details["purpose"] != "graph" {
		t.Fatalf("graph.expand unapproved err = %+v, want policyDenied(purpose=graph)", opErr)
	}

	auth.approved[graph.ProviderOpenAlex] = true
	_, opErr = invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		Seeds:     []op.Selector{{ID: "pPriv"}},
		Direction: "references",
	})
	if opErr == nil || opErr.Code != errs.CodePolicyDenied {
		t.Fatalf("graph.expand private seed err = %v, want policyDenied", opErr)
	}

	// Multi-seed expansion enqueues 1 job per seed paper with real PaperIDs.
	expMulti, opErr := invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		RequestID:   "req-expand-multi",
		Seeds:       []op.Selector{{ID: "p1"}, {ID: "p2"}},
		Direction:   "references",
		MaxRequests: 6,
	})
	if opErr != nil || expMulti.CacheHit || len(expMulti.JobIDs) != 2 || len(enqueuedPaperIDs) != 2 {
		t.Fatalf("multi-seed graph.expand = %+v enqueued=%v err=%v", expMulti, enqueuedPaperIDs, opErr)
	}

	// M-I-18: replaying the SAME requestId AFTER cache population returns original receipt (NOT cacheHit=true, jobId="").
	oaHits.Store(0)
	replayOut, opErr := invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		RequestID:   "req-expand-multi",
		Seeds:       []op.Selector{{ID: "p1"}, {ID: "p2"}},
		Direction:   "references",
		MaxRequests: 6,
	})
	if opErr != nil || replayOut.CacheHit || len(replayOut.JobIDs) != 2 || replayOut.JobIDs[0] != expMulti.JobIDs[0] || oaHits.Load() != 0 {
		t.Fatalf("M-I-18 replay after cache hit = %+v want %+v oaHits=%d err=%v", replayOut, expMulti, oaHits.Load(), opErr)
	}

	// M-I-18: replaying the SAME requestId with DIFFERENT payload AFTER cache population MUST return requestIdConflict!
	_, opErr = invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		RequestID:   "req-expand-multi",
		Seeds:       []op.Selector{{ID: "p1"}},
		Direction:   "references",
		MaxRequests: 6,
	})
	if opErr == nil || opErr.Code != errs.CodeRequestIDConflict {
		t.Fatalf("M-I-18 conflicting requestId on cache hit err = %v, want requestIdConflict", opErr)
	}

	// Fresh requestId on cached seed -> immediate cacheHit=true, 0 HTTP hits!
	cachedOut, opErr := invokeOp[ops.GraphExpandOut](t, reg, owner, "graph.expand", ops.GraphExpandIn{
		RequestID: "req-expand-cached",
		Seeds:     []op.Selector{{ID: "p1"}},
		Direction: "references",
	})
	if opErr != nil || !cachedOut.CacheHit || oaHits.Load() != 0 {
		t.Fatalf("fresh requestId cache hit = %+v oaHits=%d err=%v", cachedOut, oaHits.Load(), opErr)
	}
}
