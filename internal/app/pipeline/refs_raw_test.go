package pipeline

import (
	"context"
	"database/sql"
	"testing"

	"github.com/signalridge/armari/internal/domain/parse"
)

func refRows(t *testing.T, d Deps, paperID string) (n int, titled int) {
	t.Helper()
	err := d.DB.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*), COALESCE(SUM(COALESCE(title, '') <> ''), 0) FROM refs WHERE paper_id = ?`, paperID).Scan(&n, &titled)
	if err != nil {
		t.Fatal(err)
	}
	return n, titled
}

func saveRefs(t *testing.T, d Deps, paperID string, refs []parse.RefEntry, raw bool) {
	t.Helper()
	err := d.DB.WithTx(context.Background(), func(tx *sql.Tx) error {
		return d.saveParsedRefsTx(context.Background(), tx, paperID, refs, raw)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// PaddleOCR gives raw citation strings only. They must fill an empty list but
// never replace what GROBID parsed into titles and authors.
func TestRawOnlyRefsNeverReplaceParsedRefs(t *testing.T) {
	d, lib := newTestDeps(t)
	id := lib.Papers[0].Paper.ID

	raw := []parse.RefEntry{{Ordinal: 1, Raw: "A. One. First. 2015."}, {Ordinal: 2, Raw: "B. Two. Second. 2016."}}
	saveRefs(t, d, id, raw, true)
	if n, titled := refRows(t, d, id); n != 2 || titled != 0 {
		t.Fatalf("raw refs on an empty paper: rows=%d titled=%d", n, titled)
	}

	parsed := []parse.RefEntry{{Ordinal: 1, Raw: "A. One. First. 2015.", Title: "First", Authors: "One, A."}}
	saveRefs(t, d, id, parsed, false)
	if n, titled := refRows(t, d, id); n != 1 || titled != 1 {
		t.Fatalf("parsed refs replace raw ones: rows=%d titled=%d", n, titled)
	}

	saveRefs(t, d, id, raw, true)
	if n, titled := refRows(t, d, id); n != 1 || titled != 1 {
		t.Fatalf("raw refs replaced parsed ones: rows=%d titled=%d", n, titled)
	}
}
