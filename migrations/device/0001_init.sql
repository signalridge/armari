-- armari device-local state database (device.db).
-- Pre-1.0 single-file schema; edit this file directly instead of adding
-- incremental migrations. Not included in library backups.

CREATE TABLE meta (
  key   TEXT NOT NULL PRIMARY KEY,
  value TEXT NOT NULL
);

-- Registered libraries on this device (M-C-08, M-C-13).
CREATE TABLE library_bindings (
  id             TEXT NOT NULL PRIMARY KEY,
  name           TEXT NOT NULL UNIQUE,
  library_uuid   TEXT NOT NULL DEFAULT '',
  db_path        TEXT NOT NULL UNIQUE,
  attachment_dir TEXT NOT NULL,
  network_mode   TEXT NOT NULL DEFAULT 'offline'
                 CHECK (network_mode IN ('offline','no_upstream','identifiers_only','identifiers_and_title')),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);
CREATE INDEX library_bindings_uuid ON library_bindings(library_uuid) WHERE library_uuid <> '';

-- Per-library, per-purpose, per-normalized-origin outbound service approvals (M-C-20).
CREATE TABLE outbound_approvals (
  id                TEXT NOT NULL PRIMARY KEY,
  library_id        TEXT NOT NULL REFERENCES library_bindings(id) ON DELETE CASCADE,
  purpose           TEXT NOT NULL CHECK (length(trim(purpose)) > 0),
  normalized_origin TEXT NOT NULL CHECK (length(trim(normalized_origin)) > 0),
  created_at        INTEGER NOT NULL,
  revoked_at        INTEGER
);
CREATE UNIQUE INDEX outbound_approvals_active
  ON outbound_approvals(library_id, purpose, normalized_origin)
  WHERE revoked_at IS NULL;
CREATE INDEX outbound_approvals_library
  ON outbound_approvals(library_id, purpose)
  WHERE revoked_at IS NULL;

-- Token hashes for PAT and OAuth tokens (M-R-14, M-R-17, M-R-19).
-- Never stores plaintext tokens.
CREATE TABLE tokens (
  id             TEXT NOT NULL PRIMARY KEY,
  kind           TEXT NOT NULL CHECK (kind IN ('pat','oauth_access','oauth_refresh')),
  library_id     TEXT NOT NULL REFERENCES library_bindings(id) ON DELETE CASCADE,
  library_uuid   TEXT NOT NULL DEFAULT '',
  label          TEXT NOT NULL DEFAULT '',
  token_hash     TEXT NOT NULL UNIQUE,
  scopes         TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(scopes)),
  tool_allowlist TEXT CHECK (tool_allowlist IS NULL OR json_valid(tool_allowlist)),
  client_id      TEXT NOT NULL DEFAULT '',
  resource       TEXT NOT NULL DEFAULT '',
  family_id      TEXT NOT NULL DEFAULT '',
  family_started_at INTEGER NOT NULL DEFAULT 0,
  parent_id      TEXT REFERENCES tokens(id) ON DELETE CASCADE,
  created_at     INTEGER NOT NULL,
  expires_at     INTEGER NOT NULL,
  last_used_at   INTEGER,
  revoked_at     INTEGER,
  revoke_reason  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX tokens_library ON tokens(library_id, kind) WHERE revoked_at IS NULL;
CREATE INDEX tokens_family  ON tokens(family_id) WHERE family_id <> '';
CREATE INDEX tokens_expires ON tokens(expires_at) WHERE revoked_at IS NULL;

-- Cross-library, per-(provider, account_ref) quota counters & cooldowns (M-C-26).
CREATE TABLE quota_counters (
  provider        TEXT NOT NULL,
  account_ref     TEXT NOT NULL DEFAULT '',
  window_date     TEXT NOT NULL DEFAULT '',
  request_count   INTEGER NOT NULL DEFAULT 0 CHECK (request_count >= 0),
  token_count     INTEGER NOT NULL DEFAULT 0 CHECK (token_count >= 0),
  cooldown_until  INTEGER NOT NULL DEFAULT 0,
  last_request_at INTEGER NOT NULL DEFAULT 0,
  updated_at      INTEGER NOT NULL,
  PRIMARY KEY (provider, account_ref)
);

-- Device-local window geometry & display state (M-C-11).
CREATE TABLE window_states (
  state_key    TEXT NOT NULL PRIMARY KEY,
  x            INTEGER NOT NULL DEFAULT 0,
  y            INTEGER NOT NULL DEFAULT 0,
  width        INTEGER NOT NULL DEFAULT 0,
  height       INTEGER NOT NULL DEFAULT 0,
  maximized    INTEGER NOT NULL DEFAULT 0 CHECK (maximized IN (0,1)),
  full_screen  INTEGER NOT NULL DEFAULT 0 CHECK (full_screen IN (0,1)),
  pixel_x      INTEGER NOT NULL DEFAULT 0,
  pixel_y      INTEGER NOT NULL DEFAULT 0,
  pixel_width  INTEGER NOT NULL DEFAULT 0,
  pixel_height INTEGER NOT NULL DEFAULT 0,
  updated_at   INTEGER NOT NULL
);

-- Security & access audit log (M-R-24).
-- Never stores queries, titles, body text, paper IDs, machine paths, or tokens.
-- Retained 90 days; auth-failure source_addr retained 7 days.
CREATE TABLE audit_logs (
  id           TEXT NOT NULL PRIMARY KEY,
  created_at   INTEGER NOT NULL,
  library_id   TEXT NOT NULL DEFAULT '',
  subject      TEXT NOT NULL DEFAULT '',
  token_id     TEXT NOT NULL DEFAULT '',
  client_id    TEXT NOT NULL DEFAULT '',
  op_name      TEXT NOT NULL DEFAULT '',
  outcome_code TEXT NOT NULL DEFAULT '',
  duration_ms  INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
  request_id   TEXT NOT NULL DEFAULT '',
  auth_failed  INTEGER NOT NULL DEFAULT 0 CHECK (auth_failed IN (0,1)),
  source_addr  TEXT
);
CREATE INDEX audit_logs_created ON audit_logs(created_at);
CREATE INDEX audit_logs_source_addr ON audit_logs(created_at) WHERE source_addr IS NOT NULL;

-- Per-library, per-collection automatic .bib file export bindings (spec.md §6.4, §20.3, M-P-25).
-- Stored in device.db so local target paths are never included in library backups.
CREATE TABLE collection_bib_exports (
  id               TEXT NOT NULL PRIMARY KEY,
  library_id       TEXT NOT NULL REFERENCES library_bindings(id) ON DELETE CASCADE,
  collection_id    TEXT NOT NULL,
  target_path      TEXT NOT NULL,
  include_private  INTEGER NOT NULL DEFAULT 0 CHECK (include_private IN (0,1)),
  last_sha256      TEXT NOT NULL DEFAULT '',
  last_exported_at INTEGER,
  paused           INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0,1)),
  pause_reason     TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL,
  UNIQUE (library_id, collection_id),
  UNIQUE (target_path)
);
CREATE INDEX collection_bib_exports_lib ON collection_bib_exports(library_id);

-- Owner WebAuthn passkeys bound to owner credential hash (M-R-21).
-- Not included in library backups or sync.
CREATE TABLE passkeys (
  id              TEXT NOT NULL PRIMARY KEY,
  credential_id   TEXT NOT NULL UNIQUE,
  owner_cred_hash TEXT NOT NULL,
  label           TEXT NOT NULL DEFAULT '',
  credential_json TEXT NOT NULL CHECK (json_valid(credential_json)),
  created_at      INTEGER NOT NULL,
  last_used_at    INTEGER,
  revoked_at      INTEGER
);
CREATE INDEX passkeys_active ON passkeys(owner_cred_hash) WHERE revoked_at IS NULL;

-- Owner Web UI and OAuth consent sessions (M-R-25).
-- Stores only SHA-256 hash of the random session cookie value.
CREATE TABLE owner_sessions (
  id              TEXT NOT NULL PRIMARY KEY,
  session_hash    TEXT NOT NULL UNIQUE,
  owner_cred_hash TEXT NOT NULL,
  passkey_id      TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  expires_at      INTEGER NOT NULL,
  last_used_at    INTEGER,
  revoked_at      INTEGER
);
CREATE INDEX owner_sessions_expires ON owner_sessions(expires_at) WHERE revoked_at IS NULL;

-- Locally-issued one-time bootstrap links for initial owner login & passkey setup (M-R-21).
CREATE TABLE bootstrap_links (
  id              TEXT NOT NULL PRIMARY KEY,
  token_hash      TEXT NOT NULL UNIQUE,
  owner_cred_hash TEXT NOT NULL DEFAULT '',
  label           TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  expires_at      INTEGER NOT NULL,
  used_at         INTEGER
);

-- Built-in OAuth 2.1 client registrations: preregistered, cached CIMD, and optional DCR (M-R-20).
CREATE TABLE oauth_clients (
  client_id                  TEXT NOT NULL PRIMARY KEY,
  kind                       TEXT NOT NULL CHECK (kind IN ('preregistered','cimd','dcr')),
  name                       TEXT NOT NULL DEFAULT '',
  redirect_uris              TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(redirect_uris)),
  secret_hash                TEXT NOT NULL DEFAULT '',
  token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none',
  grant_types                TEXT NOT NULL DEFAULT '["authorization_code","refresh_token"]' CHECK (json_valid(grant_types)),
  response_types             TEXT NOT NULL DEFAULT '["code"]' CHECK (json_valid(response_types)),
  scopes                     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(scopes)),
  metadata_url               TEXT NOT NULL DEFAULT '',
  cached_until               INTEGER,
  created_at                 INTEGER NOT NULL,
  updated_at                 INTEGER NOT NULL,
  revoked_at                 INTEGER
);

-- Single-use OAuth 2.1 authorization codes with mandatory PKCE S256 and RFC 8707 resource binding (M-R-17).
CREATE TABLE oauth_auth_codes (
  code_hash             TEXT NOT NULL PRIMARY KEY,
  client_id             TEXT NOT NULL,
  library_id            TEXT NOT NULL REFERENCES library_bindings(id) ON DELETE CASCADE,
  redirect_uri          TEXT NOT NULL,
  resource              TEXT NOT NULL,
  scopes                TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(scopes)),
  want_refresh          INTEGER NOT NULL DEFAULT 0 CHECK (want_refresh IN (0,1)),
  code_challenge        TEXT NOT NULL,
  code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
  family_id             TEXT NOT NULL,
  created_at            INTEGER NOT NULL,
  expires_at            INTEGER NOT NULL,
  used_at               INTEGER
);
CREATE INDEX oauth_auth_codes_expires ON oauth_auth_codes(expires_at) WHERE used_at IS NULL;

-- Per-library local MCP policy on this device (spec.md §20, M-R-09): the
-- write-tool switch, the allowed local import directories, and whether private
-- items are visible to local MCP callers. A missing row means the defaults
-- (writes off, no import directories, private hidden). Never consulted for
-- remote access, which never sees private items. Not included in library backups.
CREATE TABLE library_mcp_policy (
  library_id      TEXT NOT NULL PRIMARY KEY REFERENCES library_bindings(id) ON DELETE CASCADE,
  write_enabled   INTEGER NOT NULL DEFAULT 0 CHECK (write_enabled IN (0,1)),
  private_visible INTEGER NOT NULL DEFAULT 0 CHECK (private_visible IN (0,1)),
  import_dirs     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(import_dirs) AND json_type(import_dirs) = 'array'),
  updated_at      INTEGER NOT NULL
);
