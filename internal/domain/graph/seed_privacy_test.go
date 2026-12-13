package graph_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func setPaperExtra(t *testing.T, db interface {
	WithTx(context.Context, func(*sql.Tx) error) error
}, id, extra string) {
	t.Helper()
	if err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE papers SET extra = ? WHERE id = ?`, extra, id)
		return err
	}); err != nil {
		t.Fatalf("set extra: %v", err)
	}
}

// A private paper known only by an OpenAlex ID (no DOI/arXiv) must never be
// sent upstream, and a cached node keyed openalex:/s2: for it must stay hidden.
func TestPrivatePaperKnownOnlyByOpenAlexIDIsNeverSentOrExposed(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	insertPaper(t, db, "p-priv", 1, "Private", "", "", 2025, true, false, "A", "B")
	setPaperExtra(t, db, "p-priv", `{"openalex_id":"https://openalex.org/W999","s2_id":"abcDEF"}`)
	insertPaper(t, db, "p-pub", 2, "Public", "", "", 2025, false, false, "A", "B")
	setPaperExtra(t, db, "p-pub", `{"openalex_id":"W111"}`)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	auth := &fakeAuthorizer{approved: map[string]bool{graph.ProviderOpenAlex: true}}
	svc := graph.NewService(db, graph.ServiceOptions{
		Privacy:    privMgr,
		Authorizer: auth,
		Providers: map[string]graph.Provider{
			graph.ProviderOpenAlex: graph.NewOpenAlexProvider(graph.ProviderConfig{BaseURL: srv.URL, Privacy: privMgr, Authorizer: auth}),
		},
	})
	req := graph.ExpandRequest{LibraryID: "lib1", SeedIDs: []string{"p-priv"}, Providers: []string{graph.ProviderOpenAlex}, Direction: graph.DirectionBoth}

	if _, err := svc.CheckExpansionPreflight(ctx, req); !errors.Is(err, graph.ErrPrivatePaper) {
		t.Fatalf("preflight err = %v, want ErrPrivatePaper", err)
	}
	if _, err := svc.PrepareExpansion(ctx, req); !errors.Is(err, graph.ErrPrivatePaper) {
		t.Fatalf("prepare err = %v, want ErrPrivatePaper", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("private paper caused %d upstream requests", hits.Load())
	}

	// A public paper with only an OpenAlex ID is a valid seed keyed by that ID.
	seed, err := svc.LoadSeedPaper(ctx, "p-pub")
	if err != nil || seed.CanonicalSeedKey() != "openalex:W111" {
		t.Fatalf("public seed = %+v, %v; want key openalex:W111", seed, err)
	}

	// Cached nodes known only by openalex:/s2: IDs are hidden when they match a private paper.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO graph_nodes (id, title, authors, openalex_id, updated_at) VALUES ('openalex:W999', 'T', '[]', 'W999', 1)`,
			`INSERT INTO graph_nodes (id, title, authors, s2_id, updated_at) VALUES ('s2:abcdef', 'T', '[]', 'abcdef', 1)`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"openalex:W999", "s2:abcdef"} {
		if _, err := svc.Neighbors(ctx, graph.NeighborsOptions{SeedNodeID: id, IncludeExternal: true}); !errors.Is(err, graph.ErrNotFound) {
			t.Fatalf("Neighbors(%s) err = %v, want ErrNotFound", id, err)
		}
		if _, err := svc.Neighbors(ctx, graph.NeighborsOptions{SeedNodeID: id, IncludeExternal: true, AllowPrivate: true}); err != nil {
			t.Fatalf("Neighbors(%s) with AllowPrivate: %v", id, err)
		}
	}
}
