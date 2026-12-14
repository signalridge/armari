-- armari 初始结构。来源：spec.md §5.2、§5.3、§19.6（v0.4）。
-- armari 文献库 SQLite 基线结构（v1）；已冻结，后续表结构变更请新增 0002_*.sql 等连续编号迁移脚本。

CREATE TABLE papers (
  id            TEXT NOT NULL PRIMARY KEY,
  seq           INTEGER NOT NULL UNIQUE,          -- 本库内的整数编号，用作 paper_fts 的 rowid
  status        TEXT NOT NULL DEFAULT 'draft'
                CHECK (status IN ('draft','needs_review','ok')),
  type          TEXT NOT NULL DEFAULT 'article'
                CHECK (type IN ('article','conference','preprint','book','chapter','thesis','report','other')),
  title         TEXT NOT NULL DEFAULT '',
  abstract      TEXT NOT NULL DEFAULT '',
  year          INTEGER,
  date          TEXT,                             -- ISO 8601，可只有年或年月
  venue         TEXT NOT NULL DEFAULT '',
  venue_short   TEXT NOT NULL DEFAULT '',
  volume TEXT, issue TEXT, pages TEXT, publisher TEXT,
  doi TEXT, arxiv_id TEXT, pmid TEXT,             -- 已归一化
  url TEXT, language TEXT,
  citation_key  TEXT,                             -- 草稿阶段为空，见 §6.4
  rating        INTEGER NOT NULL DEFAULT 0 CHECK (rating BETWEEN 0 AND 5),
  flagged       INTEGER NOT NULL DEFAULT 0 CHECK (flagged IN (0,1)),
  private       INTEGER NOT NULL DEFAULT 0 CHECK (private IN (0,1)),   -- 私密条目，见 §13.3
  read_status   TEXT NOT NULL DEFAULT 'unread' CHECK (read_status IN ('unread','reading','read')),
  extra         TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(extra)),
  field_sources TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(field_sources)),
  origin        TEXT NOT NULL DEFAULT 'user',
  revision      INTEGER NOT NULL DEFAULT 1,
  added_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, deleted_at INTEGER
);
-- 标识符不设唯一约束：重复由 §6.3 的去重流程处理，不由数据库拒绝写入
CREATE INDEX papers_doi    ON papers(doi)      WHERE doi IS NOT NULL;
CREATE INDEX papers_arxiv  ON papers(arxiv_id) WHERE arxiv_id IS NOT NULL;
CREATE INDEX papers_origin ON papers(origin)   WHERE origin <> 'user';
CREATE UNIQUE INDEX papers_citekey ON papers(citation_key)
  WHERE citation_key IS NOT NULL AND deleted_at IS NULL;
CREATE TRIGGER papers_revision_bump AFTER UPDATE ON papers
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE papers SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

CREATE TABLE creators (
  id TEXT NOT NULL PRIMARY KEY,
  family TEXT NOT NULL DEFAULT '', given TEXT NOT NULL DEFAULT '',
  literal TEXT,                                   -- 机构作者或无法拆分的名字
  orcid TEXT
);
CREATE TABLE paper_creators (
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  creator_id TEXT NOT NULL REFERENCES creators(id),
  role TEXT NOT NULL DEFAULT 'author' CHECK (role IN ('author','editor','translator')),
  position INTEGER NOT NULL,
  PRIMARY KEY (paper_id, role, position)
);
CREATE INDEX paper_creators_creator ON paper_creators(creator_id);

CREATE TABLE tags (
  id TEXT NOT NULL PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  color TEXT,
  revision INTEGER NOT NULL DEFAULT 1
);
CREATE TRIGGER tags_revision_bump AFTER UPDATE ON tags
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE tags SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
CREATE TABLE paper_tags (
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  tag_id   TEXT NOT NULL REFERENCES tags(id)   ON DELETE CASCADE,
  source   TEXT NOT NULL DEFAULT 'user' CHECK (source IN ('user','auto')),
  origin   TEXT NOT NULL DEFAULT 'user',
  PRIMARY KEY (paper_id, tag_id)
);
CREATE TABLE collections (
  id TEXT NOT NULL PRIMARY KEY,
  parent_id TEXT REFERENCES collections(id) ON DELETE CASCADE CHECK (parent_id <> id),
  name TEXT NOT NULL, position INTEGER NOT NULL DEFAULT 0,
  default_private INTEGER NOT NULL DEFAULT 0 CHECK (default_private IN (0,1)),
  revision INTEGER NOT NULL DEFAULT 1
);
CREATE TRIGGER collections_revision_bump AFTER UPDATE ON collections
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE collections SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;
CREATE TABLE collection_papers (
  collection_id TEXT NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
  paper_id      TEXT NOT NULL REFERENCES papers(id)      ON DELETE CASCADE,
  origin        TEXT NOT NULL DEFAULT 'user',
  PRIMARY KEY (collection_id, paper_id)
);
CREATE TABLE smart_filters (
  id TEXT NOT NULL PRIMARY KEY,
  parent_id TEXT REFERENCES smart_filters(id) ON DELETE CASCADE CHECK (parent_id <> id),
  name TEXT NOT NULL,
  query TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1
);
CREATE TRIGGER smart_filters_revision_bump AFTER UPDATE ON smart_filters
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE smart_filters SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

CREATE TABLE attachments (
  id TEXT NOT NULL PRIMARY KEY,
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  role TEXT NOT NULL DEFAULT 'main' CHECK (role IN ('main','supplement','other')),
  link_mode TEXT NOT NULL CHECK (link_mode IN ('managed','linked')),
  path TEXT NOT NULL,                  -- managed 为相对文件库的路径；linked 为绝对路径
  content_type TEXT NOT NULL,          -- 由文件头检测得出，不取自扩展名
  sha256 TEXT NOT NULL, size INTEGER NOT NULL, mtime INTEGER NOT NULL,
  page_count INTEGER,
  has_text_layer INTEGER,              -- 0 表示扫描件
  state TEXT NOT NULL DEFAULT 'ok' CHECK (state IN ('ok','missing','changed','remote')),  -- remote：文件在远程，尚未下载（§19）
  added_at INTEGER NOT NULL
);
CREATE INDEX attachments_sha ON attachments(sha256);
CREATE INDEX attachments_paper_type ON attachments(paper_id, content_type);
CREATE UNIQUE INDEX attachments_one_main ON attachments(paper_id) WHERE role = 'main';
CREATE UNIQUE INDEX attachments_path ON attachments(path);

CREATE TABLE notes (
  id TEXT NOT NULL PRIMARY KEY,
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  body_md TEXT NOT NULL,
  origin TEXT NOT NULL DEFAULT 'user',
  revision INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TRIGGER notes_revision_bump AFTER UPDATE ON notes
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE notes SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

CREATE TABLE annotations (
  id TEXT NOT NULL PRIMARY KEY,
  attachment_id TEXT NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
  type TEXT NOT NULL CHECK (type IN ('highlight','underline','note','image')),
  text TEXT, comment TEXT, color TEXT,
  page_index INTEGER NOT NULL, page_label TEXT,
  rects TEXT NOT NULL CHECK (json_valid(rects)),   -- 页面坐标，见 §5.6
  sort_index TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TRIGGER annotations_revision_bump AFTER UPDATE ON annotations
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE annotations SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

-- 用户对抽取结果的修改。属于用户数据，重建派生数据时保留
CREATE TABLE extraction_edits (
  paper_id  TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  schema_id TEXT NOT NULL,
  path      TEXT NOT NULL,             -- 字段路径；数组项用稳定键定位，如 results[k=3f9a].value
  op        TEXT NOT NULL CHECK (op IN ('set','remove','add')),
  value     TEXT CHECK (value IS NULL OR json_valid(value)),
  schema_version INTEGER NOT NULL,     -- 修改时所依据的模式版本
  locator   TEXT,                      -- 用户确认的证据位置（§5.6），可空
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (paper_id, schema_id, path)
);
CREATE TABLE extraction_schemas (
  id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, version INTEGER NOT NULL,
  json_schema TEXT NOT NULL, instructions TEXT NOT NULL,
  builtin INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE settings (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE meta (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL);   -- schema_fingerprint、schema_version、library_uuid（建库时写入，随备份走，打开时与 device.db 配对核对，§20.3）、embeddings_gen 等

-- 远程同步表（spec.md §19.6）。密钥不在这里，在系统钥匙串
CREATE TABLE remotes (
  id           TEXT NOT NULL PRIMARY KEY,
  kind         TEXT NOT NULL CHECK (kind IN ('git','webdav')),
  url          TEXT NOT NULL,
  branch       TEXT NOT NULL DEFAULT 'main',
  options      TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(options)),
  enabled      INTEGER NOT NULL DEFAULT 1,
  revision     INTEGER NOT NULL DEFAULT 1,
  last_sync_at  INTEGER,
  last_sync_rev TEXT,
  created_at   INTEGER NOT NULL
);
CREATE TRIGGER remotes_revision_bump AFTER UPDATE ON remotes
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE remotes SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

-- WebDAV 远端的已提交清单与共同祖先文件，与 Import 同事务更新以保证单提交点（spec.md §19.6, §19.7）
CREATE TABLE sync_webdav_state (
  remote_id     TEXT NOT NULL PRIMARY KEY REFERENCES remotes(id) ON DELETE CASCADE,
  manifest_json TEXT NOT NULL CHECK (json_valid(manifest_json)),
  etag          TEXT NOT NULL DEFAULT '',
  updated_at    INTEGER NOT NULL
);
CREATE TABLE sync_webdav_base_files (
  remote_id TEXT NOT NULL REFERENCES remotes(id) ON DELETE CASCADE,
  path      TEXT NOT NULL,
  content   BLOB NOT NULL,
  PRIMARY KEY (remote_id, path)
);

-- 同步落盘日志（Git 与 WebDAV 共用）：与 SQLite Import 同事务写入，事务提交后幂等重放到 libraryDir。
-- 不设 ON DELETE CASCADE，避免删除远端时悄悄丢弃尚未重放的落盘计划（删除前必须先重放或拒绝删除）
CREATE TABLE sync_materialization_journal (
  remote_id  TEXT NOT NULL PRIMARY KEY,
  revision   TEXT NOT NULL,
  stage_dir  TEXT NOT NULL,
  plan_json  TEXT NOT NULL CHECK (json_valid(plan_json)),
  created_at INTEGER NOT NULL
);

-- 按规则已自动处理、等待用户过目的同步冲突
CREATE TABLE sync_conflicts (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  remote_id      TEXT NOT NULL REFERENCES remotes(id) ON DELETE CASCADE,
  entity         TEXT NOT NULL,
  entity_id      TEXT NOT NULL,
  field          TEXT NOT NULL DEFAULT '',
  kept           TEXT,
  discarded      TEXT,
  discarded_from TEXT NOT NULL,
  created_at     INTEGER NOT NULL,
  resolved_at    INTEGER
);
CREATE INDEX sync_conflicts_open ON sync_conflicts(remote_id) WHERE resolved_at IS NULL;
-- 解析结果。同一附件可以有多个解析器、多个版本、多种配置的结果，互不覆盖
CREATE TABLE parsed_docs (
  id TEXT NOT NULL PRIMARY KEY,
  attachment_id TEXT NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
  attachment_sha256 TEXT NOT NULL,     -- 解析时的文件内容哈希
  parser TEXT NOT NULL, parser_version TEXT NOT NULL, config_hash TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('ok','failed','empty')),
  -- 实际输出具备的能力，由适配器检查后填写
  has_sections INTEGER NOT NULL DEFAULT 0, has_coords INTEGER NOT NULL DEFAULT 0,
  has_tables INTEGER NOT NULL DEFAULT 0,   has_equations INTEGER NOT NULL DEFAULT 0,
  text_chars INTEGER NOT NULL DEFAULT 0,   pages_ok INTEGER NOT NULL DEFAULT 0,
  is_current INTEGER NOT NULL DEFAULT 0,   -- 分块当前使用的结果
  artifact_dir TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (attachment_id, attachment_sha256, parser, parser_version, config_hash)
);
CREATE UNIQUE INDEX parsed_docs_current ON parsed_docs(attachment_id) WHERE is_current = 1;

CREATE TABLE refs (
  id TEXT NOT NULL PRIMARY KEY,
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  ordinal INTEGER NOT NULL, raw TEXT NOT NULL,
  title TEXT, authors TEXT, year INTEGER, doi TEXT,
  matched_paper_id TEXT REFERENCES papers(id) ON DELETE SET NULL
);
CREATE INDEX refs_paper_ordinal ON refs(paper_id, ordinal);
CREATE INDEX refs_matched_paper ON refs(matched_paper_id) WHERE matched_paper_id IS NOT NULL;

CREATE TABLE chunks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,            -- AUTOINCREMENT 保证编号不被复用
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  attachment_id TEXT REFERENCES attachments(id) ON DELETE CASCADE,   -- 摘要、笔记的分块为空
  doc_id TEXT REFERENCES parsed_docs(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('abstract','text','table','caption','equation','annotation','note')),
  section_path TEXT NOT NULL DEFAULT '',
  ordinal INTEGER NOT NULL,
  text TEXT NOT NULL,                              -- 原文
  page_start INTEGER, page_end INTEGER,
  rects TEXT,                                      -- [{page, rect}]，没有坐标时为空
  token_count INTEGER NOT NULL,
  chunker_version TEXT NOT NULL DEFAULT '',
  content_hash TEXT NOT NULL DEFAULT ''
);
CREATE INDEX chunks_paper ON chunks(paper_id);

-- 全文索引：无内容表。索引内容由 Go 在同一事务里维护（§5.5）
CREATE VIRTUAL TABLE chunk_fts USING fts5(text, content='', contentless_delete=1,
                                          tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE paper_fts USING fts5(title, creators, abstract, venue, tags, notes,
                                          content='', contentless_delete=1,
                                          tokenize='unicode61 remove_diacritics 2');

CREATE TABLE embedding_models (
  id TEXT NOT NULL PRIMARY KEY,        -- 提供方、模型、版本、指令、维度、量化方式的组合
  provider TEXT NOT NULL, name TEXT NOT NULL,
  native_dim INTEGER NOT NULL, dim INTEGER NOT NULL,
  supports_truncation INTEGER NOT NULL DEFAULT 0,  -- 模型是否声明支持截短维度
  quantization TEXT NOT NULL CHECK (quantization IN ('int8','float32')),
  query_instruction TEXT NOT NULL DEFAULT '',
  active INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE embeddings (
  chunk_id INTEGER NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
  model_id TEXT NOT NULL REFERENCES embedding_models(id) ON DELETE CASCADE,
  input_hash TEXT NOT NULL,            -- 实际送入模型的完整文本的哈希（含上下文头）
  content_hash TEXT NOT NULL DEFAULT '',
  vec BLOB NOT NULL,
  PRIMARY KEY (chunk_id, model_id)
) WITHOUT ROWID;
-- 向量索引只在常驻进程内存里维护（§9.3），v0.4 的跨进程 embedding_changes 表已移除（M-A-15）

-- 机器生成的抽取结果。可删除重建
CREATE TABLE extractions (
  id TEXT NOT NULL PRIMARY KEY,
  paper_id TEXT NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  schema_id TEXT NOT NULL REFERENCES extraction_schemas(id),
  schema_version INTEGER NOT NULL,
  model TEXT NOT NULL, input_hash TEXT NOT NULL,
  data TEXT NOT NULL CHECK (json_valid(data)),       -- 数组项带稳定键 k
  evidence TEXT NOT NULL CHECK (json_valid(evidence)), -- [{path, quote, locator, check}]
  created_at INTEGER NOT NULL,
  UNIQUE (paper_id, schema_id, schema_version, model, input_hash)
);

-- 删除/清理事务内排入的待删磁盘附件队列，配合备份锁保证崩溃安全
CREATE TABLE pending_file_deletes (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  rel_path   TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
);

-- 写操作幂等回执（M-A-18, M-I-18）：与业务变更同事务写入，默认保留 24 小时
CREATE TABLE idempotency_receipts (
  library_id  TEXT NOT NULL,
  op_name     TEXT NOT NULL,
  principal   TEXT NOT NULL,
  request_id  TEXT NOT NULL,
  input_hash  TEXT NOT NULL,
  result_json TEXT NOT NULL CHECK (json_valid(result_json)),
  created_at  INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  PRIMARY KEY (library_id, op_name, principal, request_id)
);
CREATE INDEX idempotency_receipts_expires ON idempotency_receipts(expires_at);

-- Thin coordination tables for River-backed scheduler (internal/platform/sched).
-- River's own tables (river_job, river_leader, river_queue, river_notification, river_migration)
-- are managed by rivermigrate on startup.
CREATE TABLE sched_jobs (
  river_job_id   INTEGER PRIMARY KEY,
  kind           TEXT NOT NULL,
  paper_id       TEXT NOT NULL DEFAULT '',
  doc_key        TEXT NOT NULL DEFAULT '',
  dedupe_key     TEXT NOT NULL DEFAULT '',
  active_attempt INTEGER NOT NULL DEFAULT 0,
  claim_gen      INTEGER NOT NULL DEFAULT 0,
  error_class    TEXT NOT NULL DEFAULT '',
  skip_reason    TEXT NOT NULL DEFAULT '',
  canceled_at    INTEGER,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);
CREATE INDEX sched_jobs_paper ON sched_jobs(paper_id) WHERE paper_id <> '';
CREATE INDEX sched_jobs_kind_paper ON sched_jobs(kind, paper_id);
CREATE INDEX sched_jobs_dedupe ON sched_jobs(dedupe_key) WHERE dedupe_key <> '';

CREATE TABLE sched_paper_cancels (
  paper_id    TEXT NOT NULL PRIMARY KEY,
  canceled_at INTEGER NOT NULL
);

CREATE TABLE sched_embed_dispositions (
  paper_id          TEXT NOT NULL,
  model_id          TEXT NOT NULL,
  config_gen        TEXT NOT NULL,
  input_fingerprint TEXT NOT NULL,
  error_class       TEXT NOT NULL,
  last_error        TEXT NOT NULL DEFAULT '',
  updated_at        INTEGER NOT NULL,
  PRIMARY KEY (paper_id, model_id)
);

-- 文献订阅（M-P-11, M-S-05）：保存的发现检索（query）与 RSS/Atom（rss）双源共用条目表
CREATE TABLE subscriptions (
  id               TEXT NOT NULL PRIMARY KEY,
  name             TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('query','rss')),
  query            TEXT NOT NULL DEFAULT '',
  sources          TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(sources)),
  feed_url         TEXT NOT NULL DEFAULT '',
  enabled          INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
  interval_minutes INTEGER NOT NULL DEFAULT 1440 CHECK (interval_minutes > 0),
  last_fetched_at      INTEGER,
  last_attempted_at    INTEGER,
  etag                 TEXT NOT NULL DEFAULT '',
  last_modified        TEXT NOT NULL DEFAULT '',
  last_cursor          TEXT NOT NULL DEFAULT '',
  last_error           TEXT NOT NULL DEFAULT '',
  error_kind           TEXT NOT NULL DEFAULT '',
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  revision             INTEGER NOT NULL DEFAULT 1,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL
);
CREATE TRIGGER subscriptions_revision_bump AFTER UPDATE ON subscriptions
  WHEN NEW.revision = OLD.revision
BEGIN
  UPDATE subscriptions SET revision = OLD.revision + 1 WHERE id = NEW.id;
END;

CREATE TABLE feed_entries (
  id              TEXT NOT NULL PRIMARY KEY,
  subscription_id TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
  external_id     TEXT NOT NULL,
  title           TEXT NOT NULL DEFAULT '',
  abstract        TEXT NOT NULL DEFAULT '',
  authors         TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(authors)),
  year            INTEGER,
  published_at    INTEGER,
  venue           TEXT NOT NULL DEFAULT '',
  doi             TEXT NOT NULL DEFAULT '',
  arxiv_id        TEXT NOT NULL DEFAULT '',
  url             TEXT NOT NULL DEFAULT '',
  pdf_url         TEXT NOT NULL DEFAULT '',
  source          TEXT NOT NULL DEFAULT '',
  raw_json        TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(raw_json)),
  read_at         INTEGER,
  paper_id        TEXT REFERENCES papers(id) ON DELETE SET NULL,
  fetched_at      INTEGER NOT NULL,
  UNIQUE (subscription_id, external_id)
);
CREATE INDEX feed_entries_sub_fetched ON feed_entries(subscription_id, fetched_at DESC, id DESC);
CREATE INDEX feed_entries_unread ON feed_entries(subscription_id, read_at) WHERE read_at IS NULL;

-- 本地引用图谱缓存（M-P-27）：外部扩展缓存的节点、边与扩展记录；图谱读操作只读本地库与本缓存
CREATE TABLE graph_nodes (
  id             TEXT NOT NULL PRIMARY KEY,         -- 规范键：doi:...、arxiv:...、openalex:...、s2:...
  title          TEXT NOT NULL DEFAULT '',
  authors        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(authors)),
  year           INTEGER,
  venue          TEXT NOT NULL DEFAULT '',
  doi            TEXT,
  arxiv_id       TEXT,
  openalex_id    TEXT,
  s2_id          TEXT,
  url            TEXT NOT NULL DEFAULT '',
  citation_count INTEGER,
  updated_at     INTEGER NOT NULL
);
CREATE INDEX graph_nodes_doi      ON graph_nodes(doi)         WHERE doi IS NOT NULL;
CREATE INDEX graph_nodes_arxiv    ON graph_nodes(arxiv_id)    WHERE arxiv_id IS NOT NULL;
CREATE INDEX graph_nodes_openalex ON graph_nodes(openalex_id) WHERE openalex_id IS NOT NULL;
CREATE INDEX graph_nodes_s2       ON graph_nodes(s2_id)       WHERE s2_id IS NOT NULL;

CREATE TABLE graph_edges (
  id             TEXT NOT NULL PRIMARY KEY,
  citing_node_id TEXT NOT NULL REFERENCES graph_nodes(id) ON DELETE CASCADE,
  cited_node_id  TEXT NOT NULL REFERENCES graph_nodes(id) ON DELETE CASCADE,
  source         TEXT NOT NULL CHECK (source IN ('openalex','semanticscholar')),
  contexts       TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(contexts)),
  intents        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(intents)),
  is_influential INTEGER NOT NULL DEFAULT 0 CHECK (is_influential IN (0,1)),
  fetched_at     INTEGER NOT NULL,
  UNIQUE (citing_node_id, cited_node_id, source)
);
CREATE INDEX graph_edges_citing ON graph_edges(citing_node_id);
CREATE INDEX graph_edges_cited  ON graph_edges(cited_node_id);

CREATE TABLE graph_expansions (
  seed_key    TEXT NOT NULL,
  provider    TEXT NOT NULL CHECK (provider IN ('openalex','semanticscholar')),
  direction   TEXT NOT NULL CHECK (direction IN ('citations','references','both')),
  fetched_at  INTEGER NOT NULL,
  node_count  INTEGER NOT NULL DEFAULT 0,
  edge_count  INTEGER NOT NULL DEFAULT 0,
  last_error  TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (seed_key, provider, direction)
);

-- 每周预印本重查水位（M-P-12）：独立于 papers.updated_at/revision，避免无变更重查扰动修订号
CREATE TABLE preprint_rechecks (
  paper_id   TEXT NOT NULL PRIMARY KEY REFERENCES papers(id) ON DELETE CASCADE,
  checked_at INTEGER NOT NULL
);

-- 撤稿与更正复查水位（P1-13）：撤稿、关注声明、更正的结果记在 papers.extra.retraction（无结果即“无”），只在变化时写；
-- 水位单独存放，避免每次复查都扰动修订号和同步
CREATE TABLE retraction_checks (
  paper_id   TEXT NOT NULL PRIMARY KEY REFERENCES papers(id) ON DELETE CASCADE,
  doi        TEXT NOT NULL,                       -- 检查时的归一化 DOI；DOI 变了水位即失效
  checked_at INTEGER NOT NULL
);

-- 云端解析的远端任务 ID：PDF 上传成功后立即记下，退出、取消或隐私暂停后重试时继续轮询同一个任务，不再重复上传和计费；
-- 结果取回（或终态失败）后删除。键是引擎+文件内容哈希，与具体附件行无关
CREATE TABLE cloud_parse_jobs (
  engine      TEXT NOT NULL,                      -- 如 mineru-cloud:vlm、paddleocr-cloud:PaddleOCR-VL-1.5
  file_sha256 TEXT NOT NULL,
  remote_id   TEXT NOT NULL,
  created_at  INTEGER NOT NULL,                   -- Unix 毫秒
  PRIMARY KEY (engine, file_sha256)
);
