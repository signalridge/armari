package op

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

type sampleIn struct {
	WriteMeta
	Selector *Selector          `json:"selector,omitzero"`
	Scope    *Scope             `json:"scope,omitzero"`
	Title    PatchField[string] `json:"title,omitzero"`
	Tags     []string           `json:"tags,omitzero"`
}

type sampleOut struct {
	Items []string `json:"items"`
	Title string   `json:"title"`
}

func allOnSurfaces() Surfaces {
	return Surfaces{
		CLI:     On(),
		MCP:     On(),
		Desktop: On(),
		HTTP:    On(),
	}
}

func TestRegisterValidation(t *testing.T) {
	r := NewRegistry()

	// Missing surface declaration fails.
	err := Register(r, Spec{
		Name: "paper.get",
		Surfaces: Surfaces{
			CLI:     On(),
			MCP:     Off(ReasonNotYet),
			Desktop: On(),
			// HTTP omitted
		},
		Effect: EffectRead,
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	})
	if err == nil {
		t.Fatal("expected error for missing HTTP surface")
	}

	// Off without OffReason fails.
	err = Register(r, Spec{
		Name: "paper.get",
		Surfaces: Surfaces{
			CLI:     On(),
			MCP:     SurfacePolicy{Mode: SurfaceOff},
			Desktop: On(),
			HTTP:    On(),
		},
		Effect: EffectRead,
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	})
	if err == nil {
		t.Fatal("expected error for SurfaceOff without OffReason")
	}

	// MCP on without MCPTool fails.
	err = Register(r, Spec{
		Name:     "paper.get",
		Surfaces: allOnSurfaces(),
		Effect:   EffectRead,
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	})
	if err == nil {
		t.Fatal("expected error for MCP On without MCPTool")
	}

	// Plural noun fails.
	err = Register(r, Spec{
		Name:     "papers.list",
		Surfaces: allOnSurfaces(),
		MCPTool:  "list_papers",
		Effect:   EffectRead,
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	})
	if err == nil {
		t.Fatal("expected error for plural noun")
	}

	// Unregistered feature fails.
	err = Register(r, Spec{
		Name:     "paper.get",
		Surfaces: allOnSurfaces(),
		MCPTool:  "get_paper",
		Effect:   EffectRead,
		Feature:  "unregistered_flag",
	}, func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) {
		return sampleOut{}, nil
	})
	if err == nil {
		t.Fatal("expected error for unregistered feature flag")
	}

	// Valid registration derives InputSchema & OutputSchema including PatchField.
	err = Register(r, Spec{
		Name:     "paper.get",
		Surfaces: allOnSurfaces(),
		MCPTool:  "get_paper",
		Effect:   EffectRead,
	}, func(_ context.Context, _ Caller, in sampleIn) (sampleOut, error) {
		return sampleOut{Title: "a&b <c>"}, nil
	})
	if err != nil {
		t.Fatalf("valid Register failed: %v", err)
	}
	registered, ok := r.Get("paper.get")
	if !ok {
		t.Fatal("expected registered op")
	}
	if registered.InputSchema() == nil || registered.OutputSchema() == nil {
		t.Fatal("expected derived InputSchema and OutputSchema")
	}
	if _, hasProp := registered.InputSchema().Properties["title"]; !hasProp {
		t.Fatalf("expected title property in InputSchema, got %+v", registered.InputSchema().Properties)
	}
}

func TestInvokeCodecAuthorizationAndDryRun(t *testing.T) {
	r := NewRegistry()
	if err := Register(r, Spec{
		Name: "paper.update",
		Surfaces: Surfaces{
			CLI:     On(),
			MCP:     Off(ReasonNotYet),
			Desktop: On(),
			HTTP:    LocalOnly(),
		},
		Effect: EffectWrite,
		DryRun: false,
	}, func(_ context.Context, caller Caller, in sampleIn) (sampleOut, error) {
		return sampleOut{Title: "ok<" + caller.Principal + ">"}, nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	localDesktop := Caller{
		Transport:    TransportDesktop,
		Locality:     LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		Scopes:       NewScopes(ScopeRead, ScopeWrite),
		Host:         HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
	}

	// Success from Desktop with expectedRevision: nil slice encodes as [], HTML characters unescaped, camelCase fields.
	res, err := r.Invoke(context.Background(), localDesktop, "paper.update", []byte(`{"expectedRevision":1}`))
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}
	gotJSON := string(res.JSON)
	if gotJSON != `{"items":[],"title":"ok<owner>"}` {
		t.Fatalf("Invoke JSON = %s, want {\"items\":[],\"title\":\"ok<owner>\"}", gotJSON)
	}

	// Desktop update without expectedRevision is rejected.
	_, errNoRev := r.Invoke(context.Background(), localDesktop, "paper.update", []byte(`{}`))
	if !errors.Is(errNoRev, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected invalidArgument for desktop update without expectedRevision, got %v", errNoRev)
	}
	// CLI update without expectedRevision succeeds (M-I-17).
	cliCaller := localDesktop
	cliCaller.Transport = TransportCLI
	if _, err := r.Invoke(context.Background(), cliCaller, "paper.update", []byte(`{}`)); err != nil {
		t.Fatalf("CLI update without expectedRevision should succeed: %v", err)
	}

	// Unknown input field rejected with invalid_argument and commitState=not_committed.
	_, err = r.Invoke(context.Background(), localDesktop, "paper.update", []byte(`{"unknownField":1}`))
	e, ok := errs.As(err)
	if !ok || e.Code != errs.CodeInvalidArgument || e.CommitState != errs.CommitNotCommitted {
		t.Fatalf("unexpected error for unknown field: %+v", err)
	}

	// Unsupported dryRun rejected centrally with CodeUnsupported.
	_, err = r.Invoke(context.Background(), localDesktop, "paper.update", []byte(`{"dryRun":true,"requestId":"r1"}`))
	e, ok = errs.As(err)
	if !ok || e.Code != errs.CodeUnsupported || e.RequestID != "r1" || e.CommitState != errs.CommitNotCommitted {
		t.Fatalf("unexpected error for unsupported dryRun: %+v", err)
	}

	// Remote HTTP rejected for LocalOnly with policy_denied (403, no challenge).
	remoteHTTP := localDesktop
	remoteHTTP.Transport = TransportHTTP
	remoteHTTP.Locality = LocalityRemote
	_, err = r.Invoke(context.Background(), remoteHTTP, "paper.update", []byte(`{}`))
	e, ok = errs.As(err)
	if !ok || e.Code != errs.CodePolicyDenied {
		t.Fatalf("expected policy_denied for remote HTTP on localOnly op, got %+v", err)
	}

	// Local HTTP missing write scope -> insufficient_scope (403 + challenge).
	localHTTPReadOnly := localDesktop
	localHTTPReadOnly.Transport = TransportHTTP
	localHTTPReadOnly.Scopes = NewScopes(ScopeRead)
	_, err = r.Invoke(context.Background(), localHTTPReadOnly, "paper.update", []byte(`{}`))
	e, ok = errs.As(err)
	if !ok || e.Code != errs.CodeInsufficientScope {
		t.Fatalf("expected insufficient_scope, got %+v", err)
	}

	// Remote caller can never see private/trash/paths even if flags were set.
	if remoteHTTP.CanSeePrivate() || remoteHTTP.CanSeeTrash() || remoteHTTP.CanExposePaths() {
		t.Fatal("remote caller must never see private, trash, or local paths")
	}
}

func TestSelectorScopePageCursorAndPatch(t *testing.T) {
	// Selector validation + CLI shorthand.
	if _, err := ParseSelectorCLI("bad"); err != nil {
		t.Fatalf("bare ID should parse: %v", err)
	}
	sel, err := ParseSelectorCLI("doi:10.1000/xyz")
	if err != nil || sel.DOI != "10.1000/xyz" {
		t.Fatalf("ParseSelectorCLI doi failed: %+v, %v", sel, err)
	}
	sel, err = ParseSelectorCLI("@smith2024")
	if err != nil || sel.CitationKey != "smith2024" {
		t.Fatalf("ParseSelectorCLI @key failed: %+v, %v", sel, err)
	}
	if _, err := ParseSelectorCLI("sha256:abcd"); err == nil {
		t.Fatal("expected error for <8 char sha256 prefix")
	}
	both := Selector{ID: "1", DOI: "10.1000/1"}
	if _, _, err := both.Validate(); err == nil {
		t.Fatal("expected error when two selector fields are set")
	}

	// Scope omitted vs explicit {} vs null vs empty [] vs ids (M-I-09, M-I-10).
	type scopeWrapper struct {
		Scope Scope `json:"scope,omitzero"`
	}
	var wOmitted scopeWrapper
	if err := Unmarshal([]byte(`{}`), &wOmitted); err != nil {
		t.Fatal(err)
	}
	if kind, err := wOmitted.Scope.Validate(false); err != nil || kind != ScopeAll {
		t.Fatalf("omitted read scope = (%q, %v), want ScopeAll", kind, err)
	}
	if _, err := wOmitted.Scope.Validate(true); err == nil {
		t.Fatal("omitted write scope should fail requireExplicit")
	}
	var sEmptyObj Scope
	if err := Unmarshal([]byte(`{}`), &sEmptyObj); err != nil {
		t.Fatal(err)
	}
	if _, err := sEmptyObj.Validate(false); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("explicit empty object {} scope should fail with invalidArgument, got %v", err)
	}
	var sNull Scope
	if err := Unmarshal([]byte(`null`), &sNull); err != nil {
		t.Fatal(err)
	}
	if _, err := sNull.Validate(false); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("explicit null scope should fail with invalidArgument, got %v", err)
	}
	var sEmpty Scope
	if err := Unmarshal([]byte(`{"ids":[]}`), &sEmpty); err != nil {
		t.Fatal(err)
	}
	if kind, err := sEmpty.Validate(true); err != nil || kind != ScopeEmpty {
		t.Fatalf("explicit empty ids scope = (%q, %v), want ScopeEmpty", kind, err)
	}
	rawEmpty, err := Marshal(sEmpty)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawEmpty) != `{"ids":[]}` {
		t.Fatalf("Marshal empty ids = %s, want {\"ids\":[]}", rawEmpty)
	}

	// Page & Cursor.
	if lim, err := (Page{}).Normalize(); err != nil || lim != DefaultPageLimit {
		t.Fatalf("default limit = (%d, %v)", lim, err)
	}
	if _, err := (Page{Limit: MaxPageLimit + 1}).Normalize(); err == nil {
		t.Fatal("expected error when limit > MaxPageLimit")
	}
	cur, err := EncodeCursor(Cursor{Op: "paper.list", Fingerprint: "fp1", Sort: "addedDesc", Values: []any{1234, 5}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeCursor(cur, "paper.list", "fp1", "addedDesc"); err != nil {
		t.Fatalf("DecodeCursor valid failed: %v", err)
	}
	if _, err := DecodeCursor(cur, "paper.list", "fp2", "addedDesc"); !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected stale_cursor on fingerprint drift, got %v", err)
	}

	// PatchField three-state + RFC 7396 ApplyMergePatch + CheckRevision.
	type patchDoc struct {
		Title PatchField[string] `json:"title,omitzero"`
		Year  PatchField[*int]   `json:"year,omitzero"`
	}
	var p1, p2, p3 patchDoc
	if err := Unmarshal([]byte(`{}`), &p1); err != nil {
		t.Fatal(err)
	}
	if p1.Title.Set || p1.Year.Set {
		t.Fatalf("omitted fields should have Set=false: %+v", p1)
	}
	if err := Unmarshal([]byte(`{"title":null,"year":2025}`), &p2); err != nil {
		t.Fatal(err)
	}
	if !p2.Title.Set || !p2.Title.Clear || !p2.Year.Set || p2.Year.Clear || *p2.Year.Value != 2025 {
		t.Fatalf("unexpected decoded patch: %+v", p2)
	}
	b2, err := Marshal(p2)
	if err != nil || string(b2) != `{"title":null,"year":2025}` {
		t.Fatalf("round-trip patch = (%s, %v)", b2, err)
	}
	_ = p3
	merged, err := ApplyMergePatch([]byte(`{"a":1,"b":"keep","c":{"x":1}}`), []byte(`{"a":null,"c":{"y":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(merged) != `{"b":"keep","c":{"x":1,"y":2}}` {
		t.Fatalf("ApplyMergePatch = %s", merged)
	}
	exp := int64(5)
	if err := CheckRevision(&exp, 6); !errors.Is(err, errs.New(errs.CodeRevisionConflict, "")) {
		t.Fatalf("expected revision_conflict, got %v", err)
	}
}

func TestBudgetAndWaitShort(t *testing.T) {
	items := []string{"alpha-item", "beta-item", "gamma-item", "delta-item", "epsilon-item"}
	build := func(prefix []string, truncated bool) (any, error) {
		var warnings []errs.Warning
		if truncated {
			warnings = append(warnings, errs.Warning{Code: errs.CodeTruncatedByBudget})
		}
		return PageResult[string]{Data: prefix, Warnings: warnings}, nil
	}

	packed, encoded, truncated, err := PackWithinBudget(items, 75, build)
	if err != nil {
		t.Fatalf("PackWithinBudget failed: %v", err)
	}
	if !truncated || len(packed) >= len(items) || len(packed) == 0 {
		t.Fatalf("unexpected pack result: len=%d truncated=%v json=%s", len(packed), truncated, encoded)
	}
	if len(encoded) > 75 {
		t.Fatalf("encoded length %d exceeded budget 75", len(encoded))
	}

	// Budget smaller than a single item -> budget_too_small with minBytes.
	_, _, _, err = PackWithinBudget(items, 10, build)
	e, ok := errs.As(err)
	if !ok || e.Code != errs.CodeBudgetTooSmall {
		t.Fatalf("expected budget_too_small, got %+v", err)
	}
	if _, hasMin := e.Details["minBytes"]; !hasMin {
		t.Fatalf("expected minBytes in details, got %+v", e.Details)
	}

	// Fast WaitShort returns completed result.
	fastOut, err := WaitShort(context.Background(), 200*time.Millisecond, "req-fast", func() (string, string, <-chan AsyncResult[string], error) {
		ch := make(chan AsyncResult[string], 1)
		ch <- AsyncResult[string]{Value: "done-val"}
		return "job-1", "running", ch, nil
	})
	if err != nil || fastOut.Accepted || fastOut.Result != "done-val" {
		t.Fatalf("fast WaitShort = (%+v, %v)", fastOut, err)
	}

	// Slow WaitShort returns JobRef{jobId, status} without canceling background work.
	ch := make(chan AsyncResult[string], 1)
	slowOut, err := WaitShort(context.Background(), 15*time.Millisecond, "req-slow", func() (string, string, <-chan AsyncResult[string], error) {
		return "job-2", "running", ch, nil
	})
	if err != nil || !slowOut.Accepted || slowOut.Job.JobID != "job-2" || slowOut.Job.Status != "running" || slowOut.Job.RequestID != "req-slow" {
		t.Fatalf("slow WaitShort = (%+v, %v)", slowOut, err)
	}
	rawJob, err := Marshal(slowOut.Job)
	if err != nil || !strings.Contains(string(rawJob), `"jobId":"job-2"`) {
		t.Fatalf("JobRef JSON = (%s, %v)", rawJob, err)
	}
}

func TestRunIdempotentTxWithSQLite(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	now := time.UnixMilli(1_700_000_000_000)
	rs := NewSQLiteReceiptStore(db)

	execCount := 0
	key := ReceiptKey{
		LibraryID: "default",
		OpName:    "tag.create",
		Principal: "owner",
		RequestID: "req-idem-1",
	}

	// First call executes business mutation and stores receipt in the same tx.
	res1, replayed1, err := RunIdempotentTx(ctx, db, rs, 24*time.Hour, func() time.Time { return now }, key, "hash-a", func(tx *sql.Tx) ([]byte, error) {
		execCount++
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES ('t1', 'ml')`); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]string{"id": "t1", "name": "ml"})
	})
	if err != nil || replayed1 || execCount != 1 {
		t.Fatalf("first RunIdempotentTx = (%s, %v, %v) execCount=%d", res1, replayed1, err, execCount)
	}

	// Same requestId + same hash replays without re-running fn.
	res2, replayed2, err := RunIdempotentTx(ctx, db, rs, 24*time.Hour, func() time.Time { return now.Add(time.Hour) }, key, "hash-a", func(tx *sql.Tx) ([]byte, error) {
		execCount++
		return nil, errors.New("must not execute on replay")
	})
	if err != nil || !replayed2 || execCount != 1 || string(res2) != string(res1) {
		t.Fatalf("replay RunIdempotentTx = (%s, %v, %v) execCount=%d", res2, replayed2, err, execCount)
	}

	// Same requestId + different hash returns request_id_conflict.
	_, _, err = RunIdempotentTx(ctx, db, rs, 24*time.Hour, func() time.Time { return now.Add(time.Hour) }, key, "hash-b", func(tx *sql.Tx) ([]byte, error) {
		execCount++
		return nil, nil
	})
	if !errors.Is(err, errs.New(errs.CodeRequestIDConflict, "")) || execCount != 1 {
		t.Fatalf("expected request_id_conflict without running fn, got err=%v execCount=%d", err, execCount)
	}

	// Expired receipt can be purged and re-executed.
	purged, err := rs.PurgeExpired(ctx, now.Add(25*time.Hour).UnixMilli())
	if err != nil || purged != 1 {
		t.Fatalf("PurgeExpired = (%d, %v), want 1", purged, err)
	}
}

func TestSynonymBlacklistAndAntonymPairs(t *testing.T) {
	if err := CheckVerb("get"); err != nil {
		t.Fatalf("canonical verb get rejected: %v", err)
	}
	if err := CheckVerb("fetch"); err == nil || !strings.Contains(err.Error(), "get") {
		t.Fatalf("expected fetch to be blacklisted in favor of get, got %v", err)
	}
	if err := CheckVerb("modify"); err == nil || !strings.Contains(err.Error(), "update") {
		t.Fatalf("expected modify to be blacklisted in favor of update, got %v", err)
	}

	// Mixed antonym pair check.
	r := NewRegistry()
	noop := func(_ context.Context, _ Caller, _ struct{}) (struct{}, error) { return struct{}{}, nil }
	_ = Register(r, Spec{Name: "tag.create", Surfaces: allOnSurfaces(), MCPTool: "create_tag", Effect: EffectWrite}, noop)
	_ = Register(r, Spec{Name: "tag.remove", Surfaces: allOnSurfaces(), MCPTool: "remove_tag", Effect: EffectWrite}, noop)
	if err := ValidateRegistryContracts(r); err == nil {
		t.Fatal("expected error for mixing create and remove instead of create/delete")
	}
}

func TestSpecCLICommandsValidation(t *testing.T) {
	r := NewRegistry()
	noop := func(_ context.Context, _ Caller, _ sampleIn) (sampleOut, error) { return sampleOut{}, nil }

	if err := Register(r, Spec{
		Name:        "tag.apply",
		Surfaces:    allOnSurfaces(),
		MCPTool:     "apply_tags",
		Effect:      EffectWrite,
		Destructive: true,
		CLICommands: []CLICommandMapping{
			{Noun: "tag", Verb: "add", PositionalArgs: "tags"},
			{Noun: "tag", Verb: "remove", PositionalArgs: "tags"},
		},
	}, noop); err != nil {
		t.Fatalf("Register with valid CLICommands: %v", err)
	}

	if err := Register(r, Spec{
		Name:     "tag.bad",
		Surfaces: allOnSurfaces(),
		MCPTool:  "bad_tag",
		Effect:   EffectWrite,
		CLICommands: []CLICommandMapping{
			{Noun: "Tag", Verb: "add"},
		},
	}, noop); err == nil {
		t.Fatal("expected invalid CLICommands noun to fail validation")
	}

	// Cross-op CLI spelling collision (`tag add` already claimed by tag.apply).
	if err := Register(r, Spec{
		Name:     "tag.add",
		Surfaces: allOnSurfaces(),
		MCPTool:  "add_tag",
		Effect:   EffectWrite,
	}, noop); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("expected CLI spelling collision registering tag.add, got %v", err)
	}

	// PositionalArgs referencing unknown schema field fails validation.
	if err := Register(r, Spec{
		Name:     "tag.missingfield",
		Surfaces: allOnSurfaces(),
		MCPTool:  "missing_tag",
		Effect:   EffectWrite,
		CLICommands: []CLICommandMapping{
			{Noun: "tag", Verb: "custom", PositionalArgs: "nonexistent"},
		},
	}, noop); err == nil || !strings.Contains(err.Error(), "not found in input schema") {
		t.Fatalf("expected invalid PositionalArgs to fail, got %v", err)
	}
}
