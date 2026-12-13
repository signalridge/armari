package op

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestRegistrySafetyRepro(t *testing.T) {
	t.Run("#2 unclassified write handler error defaults to unknown", func(t *testing.T) {
		r := NewRegistry()
		_ = Register(r, Spec{
			Name:     "note.create",
			Surfaces: allOnSurfaces(),
			MCPTool:  "create_note",
			Effect:   EffectWrite,
		}, func(_ context.Context, _ Caller, in sampleIn) (sampleOut, error) {
			return sampleOut{}, errors.New("post-side-effect failure")
		})
		caller := Caller{
			Transport: TransportCLI,
			Locality:  LocalityLocal,
			LibraryID: "default",
			Principal: "owner",
			Scopes:    NewScopes(ScopeRead, ScopeWrite),
		}
		_, err := r.Invoke(context.Background(), caller, "note.create", []byte(`{"requestId":"r-unknown"}`))
		e, ok := errs.As(err)
		if !ok {
			t.Fatalf("expected *errs.Error, got %v", err)
		}
		if e.CommitState != errs.CommitUnknown {
			t.Fatalf("CommitState = %q, want %q", e.CommitState, errs.CommitUnknown)
		}
	})

	t.Run("#3 identified write with nil receipt store fails and omitted requestId auto-generates", func(t *testing.T) {
		ctx := context.Background()
		db, err := store.Open(ctx, t.TempDir(), store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		key := ReceiptKey{LibraryID: "default", OpName: "tag.create", Principal: "owner", RequestID: "req-1"}
		_, _, err = RunIdempotentTx(ctx, db, nil, time.Hour, time.Now, key, "h1", func(_ *sql.Tx) ([]byte, error) {
			return []byte(`{}`), nil
		})
		if err == nil {
			t.Fatal("expected error when requestId is non-empty and ReceiptStore is nil")
		}

		r := NewRegistry()
		var seenReqID string
		_ = Register(r, Spec{
			Name:     "tag.create",
			Surfaces: allOnSurfaces(),
			MCPTool:  "create_tag",
			Effect:   EffectWrite,
		}, func(_ context.Context, _ Caller, in sampleIn) (sampleOut, error) {
			seenReqID = in.RequestID
			return sampleOut{}, nil
		})
		caller := Caller{
			Transport: TransportCLI,
			Locality:  LocalityLocal,
			LibraryID: "default",
			Principal: "owner",
			Scopes:    NewScopes(ScopeRead, ScopeWrite),
		}
		if _, err := r.Invoke(ctx, caller, "tag.create", []byte(`{}`)); err != nil {
			t.Fatalf("Invoke tag.create: %v", err)
		}
		if seenReqID == "" {
			t.Fatal("expected shared Invoke boundary to auto-generate requestId when omitted")
		}

		// Replay via RunIdempotentProjected re-projects under current caller permissions (§11.3).
		rs := NewSQLiteReceiptStore(db)
		allowNotes := true
		mutate := func(tx *sql.Tx) (string, error) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES ('t-proj', 'proj')`); err != nil {
				return "", err
			}
			return "t-proj", nil
		}
		project := func(_ context.Context, id string, replayed bool) (sampleOut, error) {
			if !allowNotes {
				return sampleOut{}, errs.New(errs.CodeForbidden, "permission revoked")
			}
			return sampleOut{Title: id, Items: []string{"secret-note"}}, nil
		}
		rKey := ReceiptKey{LibraryID: "default", OpName: "tag.create", Principal: "owner", RequestID: "req-proj-1"}
		out1, err := RunIdempotentProjected(ctx, db, rs, time.Hour, time.Now, rKey, "h-proj", mutate, project)
		if err != nil || out1.Title != "t-proj" {
			t.Fatalf("first RunIdempotentProjected = (%+v, %v)", out1, err)
		}
		allowNotes = false
		if _, err := RunIdempotentProjected(ctx, db, rs, time.Hour, time.Now, rKey, "h-proj", mutate, project); !errors.Is(err, errs.New(errs.CodeForbidden, "")) {
			t.Fatalf("expected replay to fail when permission was revoked, got %v", err)
		}
	})

	t.Run("#4 merge patch preserves large 64-bit integer precision", func(t *testing.T) {
		got, err := ApplyMergePatch([]byte(`{"x":9007199254740993}`), []byte(`{}`))
		if err != nil {
			t.Fatalf("ApplyMergePatch: %v", err)
		}
		if string(got) != `{"x":9007199254740993}` {
			t.Fatalf("ApplyMergePatch corrupted large integer: got %s", got)
		}
	})

	t.Run("#5 AsyncOutcome OutputSchema validates both completed and accepted JobRef", func(t *testing.T) {
		r := NewRegistry()
		if err := Register(r, Spec{
			Name:        "paper.import",
			Surfaces:    allOnSurfaces(),
			MCPTool:     "import_paper",
			Effect:      EffectWrite,
			LongRunning: true,
		}, func(_ context.Context, _ Caller, _ sampleIn) (AsyncOutcome[sampleOut], error) {
			return AsyncOutcome[sampleOut]{}, nil
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		entry, _ := r.Get("paper.import")
		resolved, err := entry.OutputSchema().Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve OutputSchema: %v", err)
		}
		for _, payload := range []string{
			`{"items":["a"],"title":"done"}`,
			`{"jobId":"job-1","status":"queued"}`,
		} {
			var doc any
			if err := json.Unmarshal([]byte(payload), &doc); err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(doc); err != nil {
				t.Fatalf("OutputSchema rejected valid runtime payload %s: %v", payload, err)
			}
		}
		var wrapperDoc any
		_ = json.Unmarshal([]byte(`{"Accepted":false,"Result":{"items":[],"title":""},"Job":{"jobId":"","status":""}}`), &wrapperDoc)
		if err := resolved.Validate(wrapperDoc); err == nil {
			t.Fatal("OutputSchema should reject internal AsyncOutcome struct wrapper")
		}
	})

	t.Run("#6 Scope malformed empty/null objects rejected and recursive beside collection", func(t *testing.T) {
		for _, bad := range []string{`{}`, `{"ids":null}`, `{"all":false}`, `{"recursive":true}`} {
			var s Scope
			if err := Unmarshal([]byte(bad), &s); err != nil {
				continue
			}
			if _, err := s.Validate(false); err == nil {
				t.Fatalf("expected invalidArgument for malformed scope %s", bad)
			}
		}

		// Valid §11.3 form: {"collection":{"id":"c1"},"recursive":true}
		type scopeHolder struct {
			Scope Scope `json:"scope,omitzero"`
		}
		var h scopeHolder
		if err := Unmarshal([]byte(`{"scope":{"collection":{"id":"c1"},"recursive":true}}`), &h); err != nil {
			t.Fatalf("Unmarshal recursive beside collection failed: %v", err)
		}
		if kind, err := h.Scope.Validate(false); err != nil || kind != ScopeCollection {
			t.Fatalf("Validate = (%q, %v), want ScopeCollection", kind, err)
		}

		// Selector JSON Schema must reject empty object {}.
		r := NewRegistry()
		_ = Register(r, Spec{
			Name:     "paper.get",
			Surfaces: allOnSurfaces(),
			MCPTool:  "get_paper",
			Effect:   EffectRead,
		}, func(_ context.Context, _ Caller, _ Selector) (sampleOut, error) {
			return sampleOut{}, nil
		})
		entry, _ := r.Get("paper.get")
		resolved, err := entry.InputSchema().Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		var emptyObj any
		_ = json.Unmarshal([]byte(`{}`), &emptyObj)
		if err := resolved.Validate(emptyObj); err == nil {
			t.Fatal("Selector InputSchema must reject empty object {}")
		}
	})

	t.Run("#12 domain verbs check and context are allowed while common synonyms remain blacklisted", func(t *testing.T) {
		for _, v := range []string{"check", "context"} {
			if err := CheckVerb(v); err != nil {
				t.Fatalf("domain verb %q unexpectedly rejected: %v", v, err)
			}
		}
		if err := CheckVerb("fetch"); err == nil {
			t.Fatal("expected fetch to remain blacklisted")
		}
	})
}
