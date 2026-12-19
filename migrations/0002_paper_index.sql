-- 0002_paper_index.sql: Replace chunk-based index with per-attachment paper_docs,
-- single-row contentless paper_body_fts, paper-level paper_embeddings, and
-- orphan-free AFTER DELETE FTS triggers.

-- Capture pre-migration semantic state BEFORE dropping embeddings:
--   - Libraries with existing embeddings keep semantic search enabled ('true').
--   - Brand-new empty libraries (no papers yet) default semantic search to 'true'.
--   - Existing libraries with papers and zero embeddings (e.g. large corpora)
--     default semantic search to 'false' so searches do not warn semanticUnavailable.
INSERT INTO settings(key, value)
SELECT 'indexing.semantic_enabled',
       CASE
         WHEN EXISTS (SELECT 1 FROM embeddings) OR NOT EXISTS (SELECT 1 FROM papers) THEN 'true'
         ELSE 'false'
       END
WHERE 1
ON CONFLICT(key) DO NOTHING;

-- Schedule one-shot startup backfill of annotation text into paper_fts.notes
-- only when existing annotations are present.
INSERT INTO settings(key, value)
SELECT 'index.annotations_fts_backfill_v2', 'true'
WHERE EXISTS (SELECT 1 FROM annotations)
ON CONFLICT(key) DO NOTHING;

-- Preserve pointers to current, SHA-matched non-builtin external parsed_docs
-- (e.g. MinerU / PaddleOCR / Docling / GROBID) BEFORE dropping parsed_docs so
-- startup or offline rebuild can import existing derived/*/doc.json once into
-- paper_docs without re-running paid external parsers.
INSERT INTO settings(key, value)
SELECT 'index.legacy_external_parses_v2',
       json_group_array(json_object(
         'attachmentId', pd.attachment_id,
         'paperId', a.paper_id,
         'sha256', pd.attachment_sha256,
         'parser', pd.parser,
         'parserVersion', pd.parser_version,
         'configHash', pd.config_hash,
         'artifactDir', pd.artifact_dir
       ))
FROM parsed_docs pd
JOIN attachments a ON a.id = pd.attachment_id
WHERE pd.is_current = 1
  AND pd.status = 'ok'
  AND lower(pd.parser) <> 'builtin'
  AND pd.artifact_dir <> ''
  AND pd.attachment_sha256 = a.sha256
HAVING COUNT(*) > 0
ON CONFLICT(key) DO NOTHING;

DROP TABLE IF EXISTS chunk_fts;
DROP TABLE IF EXISTS embeddings;
DROP TABLE IF EXISTS chunks;
DROP TABLE IF EXISTS parsed_docs;

-- One row per PDF attachment (main, supplement, or other). Retains failed/empty
-- records so corrupted or scanned PDFs are not retried indefinitely.
CREATE TABLE paper_docs (
  seq               INTEGER PRIMARY KEY AUTOINCREMENT,
  attachment_id     TEXT NOT NULL UNIQUE REFERENCES attachments(id) ON DELETE CASCADE,
  paper_id          TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  attachment_sha256 TEXT NOT NULL,
  parser            TEXT NOT NULL,
  parser_version    TEXT NOT NULL,
  config_hash       TEXT NOT NULL,
  status            TEXT NOT NULL CHECK (status IN ('ok','failed','empty')),
  error             TEXT NOT NULL DEFAULT '',
  has_sections      INTEGER NOT NULL DEFAULT 0,
  has_coords        INTEGER NOT NULL DEFAULT 0,
  has_tables        INTEGER NOT NULL DEFAULT 0,
  has_garbled_pages INTEGER NOT NULL DEFAULT 0,
  page_count        INTEGER NOT NULL DEFAULT 0,
  text_chars        INTEGER NOT NULL DEFAULT 0,
  body_hash         TEXT NOT NULL DEFAULT '',
  outline_json      TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(outline_json)),
  text_z            BLOB,
  layout_z          BLOB,
  updated_at        INTEGER NOT NULL,
  CHECK (status <> 'ok' OR text_z IS NOT NULL)
);
CREATE INDEX paper_docs_paper ON paper_docs(paper_id);
CREATE INDEX paper_docs_ok_seq ON paper_docs(seq) WHERE status = 'ok';

-- Contentless single-row-per-attachment body FTS5 index; headings weighted 3x.
CREATE VIRTUAL TABLE paper_body_fts USING fts5(
  headings, body,
  content='', contentless_delete=1,
  tokenize='unicode61 remove_diacritics 2'
);
INSERT INTO paper_body_fts(paper_body_fts, rank) VALUES('rank', 'bm25(3.0, 1.0)');

-- Vocabulary table for O(1) document-frequency lookup on broad single-term queries.
CREATE VIRTUAL TABLE paper_body_vocab USING fts5vocab(paper_body_fts, 'row');

-- Prevent orphan FTS rows on direct or cascaded deletes (eliminates seq-reuse leaks).
CREATE TRIGGER paper_docs_fts_ad AFTER DELETE ON paper_docs BEGIN
  DELETE FROM paper_body_fts WHERE rowid = OLD.seq;
END;
CREATE TRIGGER papers_fts_ad AFTER DELETE ON papers BEGIN
  DELETE FROM paper_fts WHERE rowid = OLD.seq;
END;

-- Paper-level semantic vectors (strictly one row per paper per model, optional).
CREATE TABLE paper_embeddings (
  paper_id   TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  model_id   TEXT NOT NULL REFERENCES embedding_models(id) ON DELETE CASCADE,
  input_hash TEXT NOT NULL,
  vec        BLOB NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (paper_id, model_id)
) WITHOUT ROWID;
