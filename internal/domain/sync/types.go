// Package sync implements remote synchronization of user library data and PDFs
// over Git (+ Git LFS) and WebDAV (spec.md §19).
package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

const (
	// SyncFormatVersion is written to armari.json at the root of the sync directory.
	SyncFormatVersion = 1

	// KindGit identifies a Git + Git LFS remote.
	KindGit = "git"
	// KindWebDAV identifies a WebDAV remote.
	KindWebDAV = "webdav"

	// DefaultBranch is the default git branch used when none is configured.
	DefaultBranch = "main"

	// MaxPushRetries is the maximum number of fetch-merge-push retries when a push is rejected.
	MaxPushRetries = 3

	// MaxSyncSnapshots is the number of pre-sync database snapshots retained (spec.md §19.6).
	MaxSyncSnapshots = 3

	// DefaultTombstoneRetentionDays is how long soft-deleted papers keep their
	// deleted_at tombstone before any syncing device purges them (spec.md §19.3).
	DefaultTombstoneRetentionDays = 30

	// RecommendedMaxFiles is the Hugging Face recommended repository file count limit (spec.md §19.4).
	RecommendedMaxFiles = 100000

	// NearFileLimitThreshold triggers a warning to split or archive when approaching RecommendedMaxFiles.
	NearFileLimitThreshold = 80000

	// HuggingFaceFreeQuotaBytes is the free private dataset storage quota on Hugging Face (100 GB, spec.md §19.4).
	HuggingFaceFreeQuotaBytes int64 = 100 * 1024 * 1024 * 1024

	// MaxAutoSyncIntervalMinutes bounds automatic sync intervals to 30 days so
	// time.Duration(minutes) * time.Minute can never overflow.
	MaxAutoSyncIntervalMinutes = 43200
)

// ValidateAutoSyncInterval validates autoSyncIntervalMinutes is within [0, MaxAutoSyncIntervalMinutes].
func ValidateAutoSyncInterval(minutes int) error {
	if minutes < 0 {
		return fmt.Errorf("%w: auto_sync_interval_minutes cannot be negative", ErrInvalidInput)
	}
	if minutes > MaxAutoSyncIntervalMinutes {
		return fmt.Errorf("%w: auto_sync_interval_minutes must be at most %d", ErrInvalidInput, MaxAutoSyncIntervalMinutes)
	}
	return nil
}

// HTTPStatusError represents an HTTP error from a remote sync endpoint (WebDAV or
// hosting visibility API), including any Retry-After delay from HTTP 429 responses.
type HTTPStatusError struct {
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

// Error implements error.
func (e *HTTPStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("sync: HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("sync: HTTP %d", e.StatusCode)
}

// NormalizeHuggingFaceDatasetURL builds the canonical HTTPS dataset repository
// URL for a Hugging Face username/namespace and repository name (spec.md §19.4).
func NormalizeHuggingFaceDatasetURL(username, repo string) (string, error) {
	u := strings.Trim(strings.TrimSpace(username), "/")
	r := strings.Trim(strings.TrimSpace(repo), "/")
	r = strings.TrimSuffix(r, ".git")
	if u == "" || r == "" {
		return "", fmt.Errorf("%w: huggingface username and repository name are required", ErrInvalidInput)
	}
	if !isValidHuggingFaceSegment(u) || !isValidHuggingFaceSegment(r) {
		return "", fmt.Errorf("%w: huggingface username and repository must not contain slashes, traversal segments, query characters, or whitespace", ErrInvalidInput)
	}
	return fmt.Sprintf("https://huggingface.co/datasets/%s/%s", url.PathEscape(u), url.PathEscape(r)), nil
}

func isValidHuggingFaceSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, "/\\ \t\r\n?#@") {
		return false
	}
	for _, r := range seg {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if dec, err := url.PathUnescape(seg); err == nil {
		if dec == "." || dec == ".." || strings.ContainsAny(dec, "/\\?#@") {
			return false
		}
	}
	return true
}

// IsHuggingFaceURL reports whether rawURL targets Hugging Face Hub.
func IsHuggingFaceURL(rawURL string) bool {
	u, err := ParseURLSafe(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "huggingface.co", "www.huggingface.co", "hf.co":
		return true
	default:
		return false
	}
}

// IsHuggingFaceDatasetURL reports whether rawURL is a valid Hugging Face
// dataset repository URL of the form https://huggingface.co/datasets/<user>/<repo>.
func IsHuggingFaceDatasetURL(rawURL string) bool {
	u, err := ParseURLSafe(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	if !IsHuggingFaceURL(rawURL) {
		return false
	}
	trimmed := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[0] != "datasets" {
		return false
	}
	repo := strings.TrimSuffix(parts[2], ".git")
	return isValidHuggingFaceSegment(parts[1]) && isValidHuggingFaceSegment(repo)
}

// IsKnownVisibilityHost reports whether rawURL targets a hosting service with
// an automated repository visibility API (GitHub or Hugging Face).
func IsKnownVisibilityHost(rawURL string) bool {
	u, err := ParseURLSafe(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "github.com", "www.github.com", "huggingface.co", "www.huggingface.co", "hf.co":
		return true
	default:
		return false
	}
}

var (
	// ErrSyncInProgress is returned when a sync operation is already running on the Engine.
	ErrSyncInProgress = errors.New("sync: sync already in progress")
	// ErrRemoteNotFound is returned when the requested remote ID does not exist.
	ErrRemoteNotFound = errors.New("sync: remote not found")
	// ErrRemoteDisabled is returned when attempting to sync a disabled remote.
	ErrRemoteDisabled = errors.New("sync: remote is disabled")
	// ErrToolUnavailable is returned when required git or git-lfs binaries are missing.
	ErrToolUnavailable = errors.New("sync: git or git-lfs is unavailable")
	// ErrPublicRepoPDFRefused is returned when pushing PDFs to a public repository is blocked.
	ErrPublicRepoPDFRefused = errors.New("sync: refusing to push PDFs to a public repository")
	// ErrUnconfirmedVisibility is returned when repository visibility cannot be verified and user confirmation is missing.
	ErrUnconfirmedVisibility = errors.New("sync: repository visibility is unknown and requires user confirmation")
	// ErrPrivatePaperBlocked is returned when downloading or syncing a private paper is forbidden by include_private=false.
	ErrPrivatePaperBlocked = errors.New("sync: private paper cannot be downloaded when include_private is disabled")
	// ErrConflictNotFound is returned when resolving a non-existent sync conflict.
	ErrConflictNotFound = errors.New("sync: conflict not found")
	// ErrConflictAlreadyResolved is returned when resolving a conflict that is already resolved.
	ErrConflictAlreadyResolved = errors.New("sync: conflict already resolved")
	// ErrInvalidInput is returned when caller-provided remote configuration or parameters are invalid.
	ErrInvalidInput = errors.New("sync: invalid input")
	// ErrSecretLocked is returned when the OS keychain or secret store is locked or access was denied.
	ErrSecretLocked = errors.New("sync: secret store is locked")
	// ErrSecretUnavailable is returned when the secret store is missing or unavailable.
	ErrSecretUnavailable = errors.New("sync: secret store is unavailable")
	// ErrCollectionCycle is returned when resolving a hierarchy conflict would create a parent cycle.
	ErrCollectionCycle = errors.New("sync: parent cycle detected")
	// ErrRevisionConflict is returned when an optimistic-concurrency expectedRevision check fails.
	ErrRevisionConflict = errors.New("sync: revision conflict")
	// ErrPendingMaterializationJournal is returned when a remote deletion is attempted while an un-replayed materialization journal exists.
	ErrPendingMaterializationJournal = errors.New("sync: pending materialization journal must be replayed before deleting remote")
	// ErrWebDAVLocked is returned when a WebDAV remote currently holds a conflicting exclusive lock.
	ErrWebDAVLocked = errors.New("sync: webdav remote is locked by another operation")
	// ErrLibraryRootChanged is returned when the active library directory changed
	// while a sync download or materialization was in flight, so the caller should
	// refresh the engine for the new library root and retry.
	ErrLibraryRootChanged = errors.New("sync: library root directory changed")
)

// RevisionMismatchError reports an optimistic-concurrency revision conflict on a remote.
type RevisionMismatchError struct {
	Expected int64
	Actual   int64
}

// Error implements error.
func (e *RevisionMismatchError) Error() string {
	return fmt.Sprintf("sync: revision mismatch: expected %d, actual %d", e.Expected, e.Actual)
}

// Unwrap allows errors.Is(err, ErrRevisionConflict).
func (e *RevisionMismatchError) Unwrap() error { return ErrRevisionConflict }

const (
	// TokenStatusConfigured indicates a non-empty token is stored and readable.
	TokenStatusConfigured = "configured"
	// TokenStatusAbsent indicates no token is stored for the remote.
	TokenStatusAbsent = "absent"
	// TokenStatusLocked indicates the secret backend is locked or denied access.
	TokenStatusLocked = "locked"
	// TokenStatusUnavailable indicates no secret backend is available.
	TokenStatusUnavailable = "unavailable"
)

func hasPathTraversalSegment(rawPath, decodedPath string) bool {
	check := func(p string) bool {
		if strings.ContainsAny(p, "\\\x00") {
			return true
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == "." || seg == ".." {
				return true
			}
			if dec, err := url.PathUnescape(seg); err == nil {
				if dec == "." || dec == ".." || strings.ContainsAny(dec, "/\\\x00") {
					return true
				}
			}
		}
		return false
	}
	return check(rawPath) || check(decodedPath)
}

// ValidateRemoteURL validates a sync remote URL per spec.md §19.4 and M-C-23.
// It accepts http, https, and file URLs, rejects embedded userinfo credentials,
// path traversal segments, and query strings or fragments.
func ValidateRemoteURL(raw string) (string, error) {
	return ValidateRemoteURLForKind("", raw)
}

// ValidateRemoteURLForKind validates raw against remote-kind-specific URL rules: WebDAV allows only http/https (never file://); all kinds reject
// embedded userinfo, path traversal segments, query parameters, and fragments.
func ValidateRemoteURLForKind(kind, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: remote URL is required", ErrInvalidInput)
	}
	// Scheme-less input with '@' is either a pasted credential
	// ("TOKEN@host/path") or an SSH-style URL ("git@host:path").
	if !strings.Contains(trimmed, "://") && !strings.HasPrefix(trimmed, "//") && strings.Contains(trimmed, "@") {
		at := strings.LastIndexByte(trimmed, '@')
		if !strings.Contains(trimmed[:at], ":") && !strings.Contains(trimmed[:at], "/") && sshStyleTail(trimmed[at+1:]) {
			return "", fmt.Errorf("%w: SSH URLs are not supported; use an https URL", ErrInvalidInput)
		}
		return "", fmt.Errorf("%w: remote URL must not embed credentials; store tokens via the secret store", ErrInvalidInput)
	}
	u, err := ParseURLSafe(trimmed)
	if err != nil {
		return "", err
	}
	// Error messages below are static on purpose: never echo any part of the
	// user-supplied URL (scheme, query key, ...) because scheme-less
	// "TOKEN:x@host/path" input parses with the token as the "scheme".
	if u.RawQuery != "" || strings.Contains(trimmed, "?") {
		return "", fmt.Errorf("%w: remote URL must not include query parameters", ErrInvalidInput)
	}
	if u.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", fmt.Errorf("%w: remote URL must not include a URL fragment", ErrInvalidInput)
	}
	if rawSecretQueryRe.MatchString(u.EscapedPath()) || rawSecretQueryRe.MatchString(trimmed) {
		return "", fmt.Errorf("%w: remote URL must not include credential parameters", ErrInvalidInput)
	}
	if hasPathTraversalSegment(u.EscapedPath(), u.Path) {
		return "", fmt.Errorf("%w: remote URL path must not contain '.' or '..' traversal segments", ErrInvalidInput)
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "http":
		if u.Hostname() == "" {
			return "", fmt.Errorf("%w: remote URL must include a host", ErrInvalidInput)
		}
		u.Scheme = scheme
		return u.String(), nil
	case "file":
		if strings.EqualFold(strings.TrimSpace(kind), KindWebDAV) {
			return "", fmt.Errorf("%w: webdav remote URL must use https or http (file:// is not allowed)", ErrInvalidInput)
		}
		if u.Path == "" {
			return "", fmt.Errorf("%w: file URL path is required", ErrInvalidInput)
		}
		u.Scheme = scheme
		return u.String(), nil
	default:
		// Static messages only (never echo input). Pasted tokens and
		// "scheme:opaque" credential-looking input get the credentials hint;
		// SSH schemes get an https hint.
		if u.Opaque != "" || (u.Scheme == "" && !strings.ContainsAny(trimmed, "/.:")) {
			return "", fmt.Errorf("%w: remote URL must not embed credentials; store tokens via the secret store", ErrInvalidInput)
		}
		if scheme == "ssh" || strings.HasSuffix(scheme, "+ssh") {
			return "", fmt.Errorf("%w: SSH URLs are not supported; use an https URL", ErrInvalidInput)
		}
		if strings.EqualFold(strings.TrimSpace(kind), KindWebDAV) {
			return "", fmt.Errorf("%w: unsupported webdav remote URL scheme (expected https or http)", ErrInvalidInput)
		}
		return "", fmt.Errorf("%w: unsupported remote URL scheme (expected https, http, or file)", ErrInvalidInput)
	}
}

// sshStyleTail reports whether the text after '@' looks like scp-style
// "host:path" (a colon followed by a non-numeric path).
func sshStyleTail(rest string) bool {
	i := strings.IndexByte(rest, ':')
	if i <= 0 || strings.Contains(rest[:i], "/") {
		return false
	}
	p := rest[i+1:]
	return p != "" && strings.Trim(p, "0123456789") != ""
}

// ValidateGitBranchName validates a Git branch name against git check-ref-format rules
// and rejects flag-like names starting with '-'.
func ValidateGitBranchName(branch string) error {
	if branch == "" {
		return fmt.Errorf("%w: git branch name is required", ErrInvalidInput)
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.Contains(branch, "@{") ||
		branch == "@" {
		return fmt.Errorf("%w: invalid git branch name %q", ErrInvalidInput, branch)
	}
	for _, r := range branch {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("%w: git branch name %q contains whitespace or control characters", ErrInvalidInput, branch)
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("%w: git branch name %q contains forbidden character %q", ErrInvalidInput, branch, r)
		}
	}
	for _, seg := range strings.Split(branch, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("%w: invalid git branch path segment in %q", ErrInvalidInput, branch)
		}
	}
	return nil
}

// SecretStore stores and retrieves remote access tokens in the OS keychain.
type SecretStore interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
}

// PipelineEnqueuer enqueues newly imported or downloaded attachments for processing.
type PipelineEnqueuer interface {
	EnqueueAttachment(ctx context.Context, tx *sql.Tx, paperID, attachmentID string) error
}

// Credentials holds authentication credentials passed out-of-band (never persisted in DB or .git/config).
type Credentials struct {
	Username string
	Token    string
}

// Remote represents a configured synchronization remote (remotes table).
type Remote struct {
	ID          string        `json:"id"`
	Kind        string        `json:"kind"`
	URL         string        `json:"url"`
	Branch      string        `json:"branch"`
	Options     RemoteOptions `json:"options"`
	Enabled     bool          `json:"enabled"`
	Revision    int64         `json:"revision"`
	LastSyncAt  *int64        `json:"lastSyncAt,omitempty"`
	LastSyncRev string        `json:"lastSyncRev,omitempty"`
	CreatedAt   int64         `json:"createdAt"`
}

// RemoteOptions configures sync behavior for a remote (stored as JSON in remotes.options).
type RemoteOptions struct {
	OnDemandPDF             bool   `json:"on_demand_pdf,omitempty"`
	IncludePrivate          bool   `json:"include_private,omitempty"`
	ConvertLinkedToManaged  bool   `json:"convert_linked_to_managed,omitempty"`
	AllowPublicMetadataOnly bool   `json:"allow_public_metadata_only,omitempty"`
	ConfirmedNotPublic      bool   `json:"confirmed_not_public,omitempty"`
	AutoSyncIntervalMinutes int    `json:"auto_sync_interval_minutes,omitempty"`
	CommitterName           string `json:"committer_name,omitempty"`
	CommitterEmail          string `json:"committer_email,omitempty"`
	Username                string `json:"username,omitempty"`
}

// SyncConflict records a conflict resolved automatically by rule awaiting user review (sync_conflicts table).
type SyncConflict struct {
	ID            int64  `json:"id"`
	RemoteID      string `json:"remoteId"`
	Entity        string `json:"entity"`
	EntityID      string `json:"entityId"`
	EntityTitle   string `json:"entityTitle,omitempty"`
	Field         string `json:"field"`
	Kept          string `json:"kept,omitempty"`
	Discarded     string `json:"discarded,omitempty"`
	DiscardedFrom string `json:"discardedFrom"`
	CreatedAt     int64  `json:"createdAt"`
	ResolvedAt    *int64 `json:"resolvedAt,omitempty"`
}

// ToolStatus reports whether git and git-lfs are installed and usable.
type ToolStatus struct {
	GitAvailable bool   `json:"gitAvailable"`
	GitVersion   string `json:"gitVersion,omitempty"`
	GitPath      string `json:"gitPath,omitempty"`
	LFSAvailable bool   `json:"lfsAvailable"`
	LFSVersion   string `json:"lfsVersion,omitempty"`
	LFSPath      string `json:"lfsPath,omitempty"`
}

// SyncResult summarizes one completed sync run.
type SyncResult struct {
	RemoteID       string `json:"remoteId"`
	Revision       string `json:"revision"`
	ExportedPapers int    `json:"exportedPapers"`
	ImportedPapers int    `json:"importedPapers"`
	// ChangedPaperIDs lists the papers the import wrote; not part of the wire
	// result, used by hosts to publish per-paper events.
	ChangedPaperIDs   []string `json:"-"`
	PurgedTombstones  int      `json:"purgedTombstones,omitempty"`
	Merged            bool     `json:"merged"`
	Pushed            bool     `json:"pushed"`
	ConflictsRecorded int      `json:"conflictsRecorded"`
	Retries           int      `json:"retries"`
	FileCount         int      `json:"fileCount,omitempty"`
	NearFileLimit     bool     `json:"nearFileLimit,omitempty"`
}

// RemoteUpdatePatch describes mutable fields updated via Engine.UpdateRemote.
type RemoteUpdatePatch struct {
	Branch                  *string
	Enabled                 *bool
	OnDemandPDF             *bool
	IncludePrivate          *bool
	ConvertLinkedToManaged  *bool
	AllowPublicMetadataOnly *bool
	ConfirmedNotPublic      *bool
	AutoSyncIntervalMinutes *int
	Username                *string
	CommitterName           *string
	CommitterEmail          *string
}

// StorageStats summarizes synced library footprint against hosting guidelines (spec.md §19.4, §19.8).
type StorageStats struct {
	PaperCount          int   `json:"paperCount"`
	FileCount           int   `json:"fileCount"`
	UsedBytes           int64 `json:"usedBytes"`
	NearFileLimit       bool  `json:"nearFileLimit"`
	RecommendedMaxFiles int   `json:"recommendedMaxFiles"`
	HFQuotaBytes        int64 `json:"hfQuotaBytes"`
}

// CollectionDownloadResult summarizes a batch on-demand PDF download for a collection (spec.md §19.5).
type CollectionDownloadResult struct {
	CollectionID  string   `json:"collectionId"`
	Downloaded    int      `json:"downloaded"`
	Skipped       int      `json:"skipped"`
	Failed        int      `json:"failed"`
	AttachmentIDs []string `json:"attachmentIds"`
	Errors        []string `json:"errors,omitempty"`
}

// ArmariMeta is the root armari.json file in the sync directory.
type ArmariMeta struct {
	FormatVersion int    `json:"format_version"`
	LibraryID     string `json:"library_id"`
}

// SyncCollection is the deterministic JSON representation of a collection in collections.json.
type SyncCollection struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	Position int    `json:"position"`
}

// SyncTag is the deterministic JSON representation of a tag in tags.json.
type SyncTag struct {
	Color string `json:"color,omitempty"`
	ID    string `json:"id"`
	Name  string `json:"name"`
}

// SyncSmartFilter is the deterministic JSON representation of a smart filter in smart-filters.json.
type SyncSmartFilter struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	Query    string `json:"query"`
}

// SyncExtractionSchema is the deterministic JSON representation of a schema in extraction-schemas.json.
type SyncExtractionSchema struct {
	Builtin      bool   `json:"builtin"`
	ID           string `json:"id"`
	Instructions string `json:"instructions"`
	JSONSchema   string `json:"json_schema"`
	Name         string `json:"name"`
	Version      int    `json:"version"`
}

// SyncCreator is an author/editor/translator entry inside paper.json.
type SyncCreator struct {
	Family  string `json:"family"`
	Given   string `json:"given"`
	ID      string `json:"id"`
	Literal string `json:"literal,omitempty"`
	ORCID   string `json:"orcid,omitempty"`
	Role    string `json:"role"`
}

// SyncTagRef is a tag association inside paper.json.
type SyncTagRef struct {
	ID     string `json:"id"`
	Origin string `json:"origin,omitempty"`
	Source string `json:"source"`
}

// SyncAttachment is an attachment entry inside paper.json.
type SyncAttachment struct {
	AddedAt      int64  `json:"added_at"`
	ContentType  string `json:"content_type"`
	HasTextLayer *bool  `json:"has_text_layer,omitempty"`
	ID           string `json:"id"`
	LinkMode     string `json:"link_mode"`
	PageCount    *int   `json:"page_count,omitempty"`
	Path         string `json:"path"`
	Role         string `json:"role"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
}

// SyncPaper is the deterministic JSON representation of a paper in paper.json.
// Local-only fields like seq and attachment runtime state are excluded.
type SyncPaper struct {
	Abstract          string            `json:"abstract"`
	AddedAt           int64             `json:"added_at"`
	ArXivID           string            `json:"arxiv_id,omitempty"`
	Attachments       []SyncAttachment  `json:"attachments"`
	CitationKey       string            `json:"citation_key,omitempty"`
	CollectionOrigins map[string]string `json:"collection_origins,omitempty"`
	Collections       []string          `json:"collections"`
	Creators          []SyncCreator     `json:"creators"`
	Date              string            `json:"date,omitempty"`
	DeletedAt         *int64            `json:"deleted_at,omitempty"`
	DOI               string            `json:"doi,omitempty"`
	Extra             map[string]any    `json:"extra,omitempty"`
	FieldSources      map[string]string `json:"field_sources,omitempty"`
	Flagged           bool              `json:"flagged"`
	ID                string            `json:"id"`
	Issue             string            `json:"issue,omitempty"`
	Language          string            `json:"language,omitempty"`
	Pages             string            `json:"pages,omitempty"`
	PMID              string            `json:"pmid,omitempty"`
	Private           bool              `json:"private"`
	Publisher         string            `json:"publisher,omitempty"`
	Rating            int               `json:"rating"`
	ReadStatus        string            `json:"read_status"`
	Status            string            `json:"status"`
	Tags              []SyncTagRef      `json:"tags"`
	Title             string            `json:"title"`
	Type              string            `json:"type"`
	UpdatedAt         int64             `json:"updated_at"`
	URL               string            `json:"url,omitempty"`
	Venue             string            `json:"venue"`
	VenueShort        string            `json:"venue_short"`
	Volume            string            `json:"volume,omitempty"`
	Year              *int              `json:"year,omitempty"`
}

// SyncAnnotation is the deterministic JSON representation of an annotation in annotations.json.
type SyncAnnotation struct {
	AttachmentID string       `json:"attachment_id"`
	Color        string       `json:"color,omitempty"`
	Comment      string       `json:"comment,omitempty"`
	CreatedAt    int64        `json:"created_at"`
	ID           string       `json:"id"`
	PageIndex    int          `json:"page_index"`
	PageLabel    string       `json:"page_label,omitempty"`
	Rects        []model.Rect `json:"rects"`
	SortIndex    string       `json:"sort_index"`
	Text         string       `json:"text,omitempty"`
	Type         string       `json:"type"`
	UpdatedAt    int64        `json:"updated_at"`
}

// SyncExtractionEdit is the deterministic JSON representation of an extraction edit in extraction-edits.json.
type SyncExtractionEdit struct {
	Locator       string `json:"locator,omitempty"`
	Op            string `json:"op"`
	SchemaVersion int    `json:"schema_version"`
	UpdatedAt     int64  `json:"updated_at"`
	Value         any    `json:"value,omitempty"`
}

// SyncNote represents one Markdown note file (notes/<note_id>.md).
type SyncNote struct {
	ID        string
	PaperID   string
	BodyMD    string
	Origin    string
	CreatedAt int64
	UpdatedAt int64
}

// SyncPaperBundle groups all synced files belonging to a single paper.
type SyncPaperBundle struct {
	Paper           SyncPaper
	Annotations     map[string]SyncAnnotation
	ExtractionEdits map[string]map[string]SyncExtractionEdit // schema_id -> path -> edit
	Notes           map[string]SyncNote                      // note_id -> note
}

// SyncDirSnapshot holds the parsed contents of a sync directory or git tree.
type SyncDirSnapshot struct {
	Meta              ArmariMeta
	Collections       []SyncCollection
	Tags              []SyncTag
	SmartFilters      []SyncSmartFilter
	ExtractionSchemas []SyncExtractionSchema
	Papers            map[string]*SyncPaperBundle
}

// ErrRemoteBaseMissing is returned when the remote's base folder does not exist
// on the server (WebDAV answers MKCOL with 409 Conflict when a parent is
// missing). It is permanent: retrying cannot create the folder.
var ErrRemoteBaseMissing = fmt.Errorf("sync: remote base folder is missing on the server: %w", ErrInvalidInput)

// RemoteBaseMissingError names the missing base folder. It unwraps to
// ErrRemoteBaseMissing.
type RemoteBaseMissingError struct {
	// Folder is the URL path of the base folder (no scheme, host or credentials).
	Folder string
}

// Error implements the error interface.
func (e *RemoteBaseMissingError) Error() string {
	return fmt.Sprintf("sync: remote base folder is missing on the server: %q; create it on the server or change the remote URL", e.Folder)
}

// Unwrap returns ErrRemoteBaseMissing.
func (e *RemoteBaseMissingError) Unwrap() error { return ErrRemoteBaseMissing }
