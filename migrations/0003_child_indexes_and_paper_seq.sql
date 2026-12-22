-- 0003_child_indexes_and_paper_seq.sql: Add missing child-side FK/FTS/trash
-- indexes and seed a monotonic papers.next_seq counter in meta so hard-deleted
-- paper sequence numbers are never reused.

CREATE INDEX IF NOT EXISTS notes_paper ON notes(paper_id, created_at, id);
CREATE INDEX IF NOT EXISTS annotations_attachment ON annotations(attachment_id);
CREATE INDEX IF NOT EXISTS paper_tags_tag ON paper_tags(tag_id);
CREATE INDEX IF NOT EXISTS collection_papers_paper ON collection_papers(paper_id);
CREATE INDEX IF NOT EXISTS feed_entries_paper ON feed_entries(paper_id) WHERE paper_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS papers_trashed ON papers(deleted_at) WHERE deleted_at IS NOT NULL;

INSERT INTO meta (key, value)
VALUES (
  'papers.next_seq',
  CAST((SELECT COALESCE(MAX(seq), 0) + 1 FROM papers) AS TEXT)
)
ON CONFLICT(key) DO UPDATE SET
  value = CAST(
    MAX(
      CAST(meta.value AS INTEGER),
      (SELECT COALESCE(MAX(seq), 0) + 1 FROM papers)
    ) AS TEXT
  );
