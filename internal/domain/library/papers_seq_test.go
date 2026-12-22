package library_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestCreatePaperSeqNotReusedAfterHardDelete(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	st, db, _ := openTestLibrary(t, func() time.Time { return now })

	p1 := model.Paper{
		Status: model.StatusOK,
		Type:   "article",
		Title:  "Paper One",
	}
	if err := st.CreatePaper(ctx, &p1); err != nil {
		t.Fatalf("CreatePaper p1: %v", err)
	}
	p2 := model.Paper{
		Status: model.StatusOK,
		Type:   "article",
		Title:  "Paper Two",
	}
	if err := st.CreatePaper(ctx, &p2); err != nil {
		t.Fatalf("CreatePaper p2: %v", err)
	}
	if p2.Seq <= p1.Seq {
		t.Fatalf("expected p2.Seq (%d) > p1.Seq (%d)", p2.Seq, p1.Seq)
	}

	if err := st.SoftDeletePaper(ctx, p2.ID); err != nil {
		t.Fatalf("SoftDeletePaper p2: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, perr := library.PurgePaperTx(ctx, tx, now.UnixMilli(), p2.ID)
		return perr
	}); err != nil {
		t.Fatalf("PurgePaperTx p2: %v", err)
	}

	p3 := model.Paper{
		Status: model.StatusOK,
		Type:   "article",
		Title:  "Paper Three",
	}
	if err := st.CreatePaper(ctx, &p3); err != nil {
		t.Fatalf("CreatePaper p3: %v", err)
	}
	if p3.Seq <= p2.Seq {
		t.Fatalf("p3.Seq = %d reused hard-deleted p2.Seq = %d; want > %d", p3.Seq, p2.Seq, p2.Seq)
	}
}

func TestChildSideIndexesUsedByQueryPlanner(t *testing.T) {
	ctx := context.Background()
	_, db, _ := openTestLibrary(t, nil)

	cases := []struct {
		name      string
		query     string
		wantIndex string
		forbid    string
	}{
		{
			name:      "notes by paper_id ordered",
			query:     `EXPLAIN QUERY PLAN SELECT body_md FROM notes WHERE paper_id = 'p1' ORDER BY created_at ASC, id ASC`,
			wantIndex: "notes_paper",
			forbid:    "TEMP B-TREE",
		},
		{
			name:      "annotations by attachment_id",
			query:     `EXPLAIN QUERY PLAN SELECT text FROM annotations WHERE attachment_id = 'a1'`,
			wantIndex: "annotations_attachment",
		},
		{
			name:      "paper_tags by tag_id",
			query:     `EXPLAIN QUERY PLAN SELECT paper_id FROM paper_tags WHERE tag_id = 't1'`,
			wantIndex: "paper_tags_tag",
		},
		{
			name:      "collection_papers by paper_id",
			query:     `EXPLAIN QUERY PLAN SELECT collection_id FROM collection_papers WHERE paper_id = 'p1'`,
			wantIndex: "collection_papers_paper",
		},
		{
			name:      "feed_entries by paper_id",
			query:     `EXPLAIN QUERY PLAN SELECT id FROM feed_entries WHERE paper_id = 'p1'`,
			wantIndex: "feed_entries_paper",
		},
		{
			name:      "trashed papers by deleted_at",
			query:     `EXPLAIN QUERY PLAN SELECT id FROM papers WHERE deleted_at IS NOT NULL AND deleted_at <= 1000`,
			wantIndex: "papers_trashed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.Reader().QueryContext(ctx, tc.query)
			if err != nil {
				t.Fatalf("explain failed: %v", err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				plan = append(plan, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("iterate plan: %v", err)
			}
			joined := strings.Join(plan, " | ")
			if !strings.Contains(joined, tc.wantIndex) {
				t.Fatalf("plan %q does not use index %q", joined, tc.wantIndex)
			}
			if tc.forbid != "" && strings.Contains(joined, tc.forbid) {
				t.Fatalf("plan %q unexpectedly contains %q", joined, tc.forbid)
			}
		})
	}
}
