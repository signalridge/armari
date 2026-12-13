package library_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestNormalizeStoredCreators(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	mk := func(title, key string, cs ...model.Creator) *model.Paper {
		t.Helper()
		p := &model.Paper{Status: model.StatusOK, Type: "article", Title: title, CitationKey: key, Creators: cs}
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatalf("CreatePaper %s: %v", title, err)
		}
		return p
	}
	p1 := mk("Shouting", "SANH2019", model.Creator{Family: "SANH", Given: "Victor", Role: "author"}, model.Creator{Family: "VAN DER MAATEN", Given: "Laurens", Role: "author"})
	// Same person already stored mixed-case: the shouting row must fold into it.
	p2 := mk("Mixed", "sanh2020", model.Creator{Family: "Sanh", Given: "Victor", Role: "author"})
	p3 := mk("Org", "face2022", model.Creator{Family: "Face", Given: "Hugging", Role: "author"})
	p4 := mk("Clean", "lee2021", model.Creator{Family: "Lee", Given: "Ann", Role: "author"})

	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.Reader().QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(`SELECT COUNT(*) FROM creators`); got != 5 {
		t.Fatalf("setup creators = %d, want 5", got)
	}

	idsBefore := map[string]string{}
	rows, err := db.Reader().QueryContext(ctx, `SELECT id, family FROM creators`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, fam string
		_ = rows.Scan(&id, &fam)
		idsBefore[id] = fam
	}
	_ = rows.Close()

	res, err := lib.NormalizeStoredCreators(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Creators != 3 || res.Papers != 2 {
		t.Fatalf("result = %+v, want 3 creators / 2 papers (p2 already clean)", res)
	}

	got1, err := lib.GetPaper(ctx, p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got1.Creators[0].Family != "Sanh" || got1.Creators[1].Family != "van der Maaten" {
		t.Fatalf("p1 creators = %+v", got1.Creators)
	}
	got3, _ := lib.GetPaper(ctx, p3.ID)
	if got3.Creators[0].Literal != "Hugging Face" || got3.Creators[0].Family != "" {
		t.Fatalf("p3 creators = %+v", got3.Creators)
	}
	// Citation keys are stored and must never change.
	for p, key := range map[*model.Paper]string{p1: "SANH2019", p2: "sanh2020", p3: "face2022", p4: "lee2021"} {
		g, _ := lib.GetPaper(ctx, p.ID)
		if g.CitationKey != key {
			t.Fatalf("citation key of %s = %q, want %q", p.Title, g.CitationKey, key)
		}
	}
	// Rows are only renamed, never folded: the shouting row keeps its id and
	// stays separate from the existing "Sanh Victor" row.
	if got := count(`SELECT COUNT(*) FROM creators WHERE family = 'Sanh' AND given = 'Victor'`); got != 2 {
		t.Fatalf("Sanh rows = %d, want 2 (no fold)", got)
	}
	if got := count(`SELECT COUNT(*) FROM creators`); got != 5 {
		t.Fatalf("creators = %d, want 5 (none removed)", got)
	}
	for id, before := range idsBefore {
		var fam string
		if err := db.Reader().QueryRowContext(ctx, `SELECT family FROM creators WHERE id = ?`, id).Scan(&fam); err != nil {
			t.Fatalf("creator %s (%s) vanished: %v", id, before, err)
		}
	}

	res, err = lib.NormalizeStoredCreators(ctx)
	if err != nil || res.Creators != 0 || res.Papers != 0 {
		t.Fatalf("second run = %+v, %v; want no-op", res, err)
	}
}

func TestNormalizeStoredCreatorsOnceRunsOnce(t *testing.T) {
	ctx := context.Background()
	lib, _, _ := openTestLibrary(t, nil)
	mk := func() {
		p := &model.Paper{Status: model.StatusOK, Type: "article", Title: "T", Creators: []model.Creator{{Family: "SANH", Given: "Victor", Role: "author"}}}
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	mk()
	res, err := lib.NormalizeStoredCreatorsOnce(ctx)
	if err != nil || res.Creators != 1 {
		t.Fatalf("first = %+v, %v", res, err)
	}
	// A later shouting row (not produced by a normalising ingest) is left alone
	// by the one-shot: the marker says the pass already ran.
	mk()
	res, err = lib.NormalizeStoredCreatorsOnce(ctx)
	if err != nil || res.Creators != 0 {
		t.Fatalf("second = %+v, %v; want skipped", res, err)
	}
}

// Two devices that hold different creator rows (a private paper or an unsynced
// leftover with the clean twin on one side only) must end up with identical
// (id, name) pairs for the shared creator, so a sync merge sees no difference.
func TestNormalizeStoredCreatorsKeepsIDsStableAcrossDevices(t *testing.T) {
	ctx := context.Background()
	const shared = "0190aaaa-0000-7000-8000-000000000001"
	shout := func() []model.Creator {
		return []model.Creator{{ID: shared, Family: "SANH", Given: "Victor", Role: "author"}}
	}
	type row struct{ family, given, literal string }
	run := func(withTwin bool) row {
		lib, db, _ := openTestLibrary(t, nil)
		if withTwin {
			// This device also holds a clean "Sanh Victor" row from another paper.
			twin := &model.Paper{Status: model.StatusOK, Type: "article", Title: "Private twin", Private: true,
				Creators: []model.Creator{{Family: "Sanh", Given: "Victor", Role: "author"}}}
			if err := lib.CreatePaper(ctx, twin); err != nil {
				t.Fatal(err)
			}
		}
		p := &model.Paper{Status: model.StatusOK, Type: "article", Title: "Shared", Creators: shout()}
		if err := lib.CreatePaper(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.NormalizeStoredCreators(ctx); err != nil {
			t.Fatal(err)
		}
		var r row
		if err := db.Reader().QueryRowContext(ctx, `SELECT family, given, COALESCE(literal,'') FROM creators WHERE id = ?`, shared).Scan(&r.family, &r.given, &r.literal); err != nil {
			t.Fatalf("shared creator id lost (withTwin=%v): %v", withTwin, err)
		}
		var linked string
		if err := db.Reader().QueryRowContext(ctx, `SELECT creator_id FROM paper_creators WHERE paper_id = ?`, p.ID).Scan(&linked); err != nil || linked != shared {
			t.Fatalf("paper creator = %q, %v; want %s", linked, err, shared)
		}
		return r
	}
	a, b := run(false), run(true)
	if a != b || a.family != "Sanh" {
		t.Fatalf("devices diverge: %+v vs %+v", a, b)
	}
}

// The pass used to scan paper_creators once per changed creator (32 s at 10k
// papers). With the creator_id index it must stay well under a few seconds.
func TestNormalizeStoredCreatorsScalesTo10kPapers(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing guard: seeds 10k papers and the race detector slows SQLite about 30x")
	}
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		ci := 0
		for i := 0; i < 10000; i++ {
			pid := uuid.Must(uuid.NewV7()).String()
			if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, status, title, citation_key, added_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
				pid, i+1, "ok", fmt.Sprintf("Paper %d", i), fmt.Sprintf("k%d", i), 1, 1); err != nil {
				return err
			}
			for j := 0; j < 6; j++ {
				ci++
				fam := fmt.Sprintf("Family%d", ci)
				if ci%20 == 0 {
					fam = strings.ToUpper(fam)
				}
				cid := uuid.Must(uuid.NewV7()).String()
				if _, err := tx.ExecContext(ctx, `INSERT INTO creators(id, family, given) VALUES (?,?,?)`, cid, fam, "Given"); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO paper_creators(paper_id, creator_id, role, position) VALUES (?,?,?,?)`, pid, cid, "author", j); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := lib.NormalizeStoredCreators(ctx)
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	t.Logf("normalised %d creators / %d papers in %s", res.Creators, res.Papers, took)
	if res.Creators != 3000 {
		t.Fatalf("creators = %d, want 3000", res.Creators)
	}
	if took > 5*time.Second {
		t.Fatalf("normalisation took %s at 10k papers; the creator_id index is probably missing", took)
	}
}
