package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
)

// FeatureRemoteSync is the registered feature flag gating remote sync UI entry
// points until two real devices pass dual-device acceptance (M-A-24, M-S-06).
const FeatureRemoteSync = "remote_sync"

// SyncBackend abstracts remote sync configuration, execution, conflict resolution,
// and on-demand PDF downloads (spec.md §19). *armsync.Engine implements this interface.
type SyncBackend interface {
	AddRemoteTx(ctx context.Context, tx *sql.Tx, r armsync.Remote) (armsync.Remote, error)
	GetRemote(ctx context.Context, id string) (armsync.Remote, error)
	ListRemotes(ctx context.Context) ([]armsync.Remote, error)
	UpdateRemoteTx(ctx context.Context, tx *sql.Tx, remoteID string, patch armsync.RemoteUpdatePatch, expectedRevision *int64) (armsync.Remote, error)
	// LockRemote takes the remote's operation lock (shared with Sync and
	// DownloadAttachment) and returns its unlock function.
	LockRemote(remoteID string) (unlock func())
	// RemoveRemoteState deletes the machine-local state of a deleted remote;
	// callers hold LockRemote(remoteID).
	RemoveRemoteState(remoteID string)
	// ReplayRemoteJournal replays only remoteID's pending materialization
	// journal; callers hold LockRemote(remoteID).
	ReplayRemoteJournal(ctx context.Context, remoteID string) error
	DeleteRemoteTx(ctx context.Context, tx *sql.Tx, remoteID string) error
	DeleteRemoteSecret(remoteID string)
	SetRemoteToken(remoteID, token string) error
	ClearRemoteToken(remoteID string) error
	RemoteTokenStatus(remoteID string) (string, error)
	CheckRemoteVisibility(ctx context.Context, remoteID, rawURL, tokenOverride string) (armsync.Visibility, error)
	StorageStats(ctx context.Context) (armsync.StorageStats, error)
	CountUnresolvedConflicts(ctx context.Context, remoteID string) (int, error)
	ListConflictsPage(ctx context.Context, opts armsync.ConflictListOptions) ([]armsync.SyncConflict, int64, bool, error)
	ListConflicts(ctx context.Context, remoteID string, includeResolved bool) ([]armsync.SyncConflict, error)
	ResolveConflictTx(ctx context.Context, tx *sql.Tx, conflictID int64, choice string) ([]string, error)
	CleanupResolvedConflictFiles(relPaths []string)
	DownloadAttachment(ctx context.Context, remoteID, attachmentID string) error
	DownloadCollectionAttachments(ctx context.Context, remoteID, collectionID string, recursive bool) (armsync.CollectionDownloadResult, error)
}

var _ SyncBackend = (*armsync.Engine)(nil)

// SyncApprovalStore checks per-library outbound approvals for sync origins in device.db (M-C-04, M-C-20).
type SyncApprovalStore interface {
	IsOutboundApproved(ctx context.Context, libraryID, purpose, rawURL string) (bool, error)
}

// SyncPoolController coordinates sync network calls through the shared "sync" ProviderPool.
type SyncPoolController interface {
	Acquire(ctx context.Context, priority int) (release func(), err error)
	PauseOn429(err error)
}

// SyncDeps holds dependencies for sync.*, sync-remote.*, and sync-conflict.* operations.
type SyncDeps struct {
	CommonDeps
	Engine         SyncBackend
	GetEngine      func(context.Context) (SyncBackend, error)
	Jobs           JobBackend
	Approvals      SyncApprovalStore
	LibraryID      string
	Pool           SyncPoolController
	ShortWait      time.Duration
	ProbeTools     func(ctx context.Context) armsync.ToolStatus
	FeatureEnabled func() bool
}

func (d SyncDeps) resolveSyncBackend(ctx context.Context) (SyncBackend, error) {
	if d.GetEngine != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		eng, err := d.GetEngine(ctx)
		if err != nil {
			return nil, mapSyncErr(err)
		}
		if eng != nil {
			return eng, nil
		}
	}
	if d.Engine != nil {
		return d.Engine, nil
	}
	return nil, errs.New(errs.CodeUnavailable, "sync engine is not configured")
}

// publishSyncPaperChange announces a paper change made by a sync operation for
// the named papers. Private papers classify away from remote callers on the
// bus. With no known paper the event stays local-only: an ID-less public event
// for what may be a private-only change would be a side channel (M-R-09), and
// remote viewers pick up public changes through the polled public watermark.
func (d SyncDeps) publishSyncPaperChange(paperIDs ...string) {
	if d.Events == nil {
		return
	}
	var ids []string
	for _, id := range paperIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		d.Events.PublishPrivate(event.DomainPaper)
		return
	}
	d.Events.Publish(event.DomainPaper, ids...)
}

// publishAttachmentPapers publishes a paper change for the papers owning the
// given attachments (see publishSyncPaperChange). The lookup runs in chunks to
// stay under SQLite's variable limit.
func (d SyncDeps) publishAttachmentPapers(ctx context.Context, attachmentIDs []string) {
	var papers []string
	if d.DB != nil && d.DB.Reader() != nil {
		const chunk = 400
		for start := 0; start < len(attachmentIDs); start += chunk {
			part := attachmentIDs[start:min(start+chunk, len(attachmentIDs))]
			args := make([]any, len(part))
			for i, id := range part {
				args[i] = id
			}
			rows, err := d.DB.Reader().QueryContext(ctx,
				`SELECT DISTINCT paper_id FROM attachments WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`, args...)
			if err != nil {
				continue
			}
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					papers = append(papers, id)
				}
			}
			_ = rows.Close()
		}
	}
	d.publishSyncPaperChange(papers...)
}

// conflictPaperID returns the paper a sync conflict is about (directly, or via
// its note or attachment), or "" for other entities or when it cannot be read.
func (d SyncDeps) conflictPaperID(ctx context.Context, conflictID int64) string {
	if d.DB == nil || d.DB.Reader() == nil {
		return ""
	}
	var entity, entityID string
	if err := d.DB.Reader().QueryRowContext(ctx,
		`SELECT entity, entity_id FROM sync_conflicts WHERE id = ?`, conflictID).Scan(&entity, &entityID); err != nil {
		return ""
	}
	var q string
	switch entity {
	case "paper":
		return entityID
	case "note":
		q = `SELECT paper_id FROM notes WHERE id = ?`
	case "attachment":
		q = `SELECT paper_id FROM attachments WHERE id = ?`
	default:
		return ""
	}
	var paperID string
	_ = d.DB.Reader().QueryRowContext(ctx, q, entityID).Scan(&paperID)
	return paperID
}

func (d SyncDeps) checkOutbound(ctx context.Context, caller op.Caller, meta privacy.RequestMeta, remoteKind, rawURL string) error {
	if d.Privacy == nil {
		return errs.New(errs.CodePolicyDenied, "sync privacy policy is not configured")
	}
	trimmed := strings.TrimSpace(rawURL)
	var target *url.URL
	if trimmed != "" {
		u, err := armsync.ParseURLSafe(trimmed)
		if err != nil {
			return mapSyncErr(err)
		}
		target = u
		if strings.EqualFold(u.Scheme, "file") {
			if strings.EqualFold(strings.TrimSpace(remoteKind), armsync.KindWebDAV) {
				return errs.New(errs.CodeInvalidArgument, "webdav remote URL must use https or http (file:// is not allowed)")
			}
			// Validated file:// local Git repositories perform local filesystem
			// I/O only (zero outbound network traffic; docs/subsystems/sync.md).
			if _, vErr := armsync.ValidateRemoteURLForKind(remoteKind, trimmed); vErr != nil {
				return mapSyncErr(vErr)
			}
			return nil
		}
	}
	if err := d.Privacy.Check(meta, target); err != nil {
		return redactSecretFromErr(errs.Wrap(errs.CodePolicyDenied, err.Error(), err), "")
	}
	if target != nil {
		scheme := strings.ToLower(target.Scheme)
		if scheme == "http" || scheme == "https" {
			libID := strings.TrimSpace(d.LibraryID)
			if libID == "" {
				libID = strings.TrimSpace(caller.LibraryID)
			}
			if d.Approvals == nil || libID == "" {
				return errs.New(errs.CodePolicyDenied, "device outbound approval store is not configured")
			}
			approved, err := d.Approvals.IsOutboundApproved(ctx, libID, device.PurposeSync, trimmed)
			if err != nil {
				return errs.Wrap(errs.CodePolicyDenied, "check outbound sync approval", err)
			}
			if !approved {
				return errs.New(errs.CodePolicyDenied, fmt.Sprintf("sync remote origin %s requires device outbound approval (purpose=%s)", armsync.RedactURLCredentials(trimmed), device.PurposeSync))
			}
		}
	}
	return nil
}

// SyncToolsView reports git and git-lfs binary availability (spec.md §19.4, §19.8).
type SyncToolsView struct {
	GitAvailable bool   `json:"gitAvailable"`
	GitVersion   string `json:"gitVersion,omitzero"`
	LFSAvailable bool   `json:"lfsAvailable"`
	LFSVersion   string `json:"lfsVersion,omitzero"`
}

// SyncRemoteView describes one configured sync remote without exposing credentials.
type SyncRemoteView struct {
	ID                      string `json:"id"`
	Kind                    string `json:"kind"`
	Name                    string `json:"name"`
	URL                     string `json:"url"`
	Branch                  string `json:"branch"`
	Enabled                 bool   `json:"enabled"`
	Revision                int64  `json:"revision"`
	Visibility              string `json:"visibility"`
	IsHuggingFace           bool   `json:"isHuggingFace"`
	OnDemandPDF             bool   `json:"onDemandPdf"`
	IncludePrivate          bool   `json:"includePrivate"`
	ConvertLinkedToManaged  bool   `json:"convertLinkedToManaged"`
	AllowPublicMetadataOnly bool   `json:"allowPublicMetadataOnly"`
	ConfirmedNotPublic      bool   `json:"confirmedNotPublic"`
	AutoSyncIntervalMinutes int    `json:"autoSyncIntervalMinutes"`
	Username                string `json:"username,omitzero"`
	CommitterName           string `json:"committerName,omitzero"`
	CommitterEmail          string `json:"committerEmail,omitzero"`
	TokenStatus             string `json:"tokenStatus"`
	LastSyncAt              *int64 `json:"lastSyncAt,omitzero"`
	LastSyncRev             string `json:"lastSyncRev,omitzero"`
	CreatedAt               int64  `json:"createdAt"`
}

// SyncConflictView describes one recorded sync conflict awaiting or after review.
type SyncConflictView struct {
	ID            int64  `json:"id"`
	RemoteID      string `json:"remoteId"`
	Entity        string `json:"entity"`
	EntityID      string `json:"entityId"`
	EntityTitle   string `json:"entityTitle,omitzero"`
	Field         string `json:"field"`
	Kept          string `json:"kept,omitzero"`
	Discarded     string `json:"discarded,omitzero"`
	DiscardedFrom string `json:"discardedFrom"`
	CreatedAt     int64  `json:"createdAt"`
	ResolvedAt    *int64 `json:"resolvedAt,omitzero"`
}

// SyncGetIn is the input for sync.get.
type SyncGetIn struct {
	ProbeTools       bool `json:"probeTools,omitzero" jsonschema:"When true, probe local git and git-lfs binaries (must remain false when sync UI is hidden)"`
	IncludeConflicts bool `json:"includeConflicts,omitzero" jsonschema:"When true, include the first bounded page of unresolved conflicts (default false for lightweight status polling)"`
	ConflictLimit    int  `json:"conflictLimit,omitzero" jsonschema:"Max unresolved conflicts to include when includeConflicts is true (default 50, max 200)"`
}

// SyncGetOut is the output for sync.get.
type SyncGetOut struct {
	Tools               *SyncToolsView        `json:"tools,omitzero"`
	Remotes             []SyncRemoteView      `json:"remotes"`
	Conflicts           []SyncConflictView    `json:"conflicts"`
	UnresolvedConflicts int                   `json:"unresolvedConflicts"`
	HasMoreConflicts    bool                  `json:"hasMoreConflicts,omitzero"`
	NextConflictCursor  string                `json:"nextConflictCursor,omitzero"`
	Storage             *armsync.StorageStats `json:"storage,omitzero"`
	LastSyncAt          *int64                `json:"lastSyncAt,omitzero"`
	ActiveJob           *SyncActiveJobView    `json:"activeJob,omitzero"`
}

// SyncRunIn is the input for sync.run.
type SyncRunIn struct {
	RequestID string `json:"requestId,omitzero" jsonschema:"Optional caller request correlation ID"`
	RemoteID  string `json:"remoteId,omitzero" jsonschema:"Optional remote ID to sync (omit to sync all enabled remotes)"`
}

// GetRequestID implements requestIDProvider for op.Registry.
func (in SyncRunIn) GetRequestID() string { return in.RequestID }

// SetRequestID implements requestIDSetter for op.Registry.
func (in *SyncRunIn) SetRequestID(id string) { in.RequestID = id }

// SyncRunOut is the output for sync.run when completed within the short-wait window.
type SyncRunOut struct {
	JobID    string `json:"jobId"`
	RemoteID string `json:"remoteId,omitzero"`
	Status   string `json:"status"`
}

// SyncDownloadIn is the input for sync.download.
type SyncDownloadIn struct {
	RequestID    string `json:"requestId,omitzero" jsonschema:"Optional caller request correlation ID"`
	RemoteID     string `json:"remoteId,omitzero" jsonschema:"Optional remote ID (defaults to first enabled remote)"`
	AttachmentID string `json:"attachmentId,omitzero" jsonschema:"Single remote attachment ID to download"`
	CollectionID string `json:"collectionId,omitzero" jsonschema:"Collection ID whose remote attachments should be downloaded"`
	Recursive    bool   `json:"recursive,omitzero" jsonschema:"Include descendant collections when collectionId is specified"`
}

// SyncDownloadOut is the output for sync.download.
type SyncDownloadOut struct {
	RemoteID      string   `json:"remoteId,omitzero"`
	CollectionID  string   `json:"collectionId,omitzero"`
	AttachmentIDs []string `json:"attachmentIds"`
	Downloaded    int      `json:"downloaded"`
	Skipped       int      `json:"skipped"`
	Failed        int      `json:"failed"`
	Errors        []string `json:"errors,omitzero"`
}

// SyncRemoteListIn is the input for sync-remote.list.
type SyncRemoteListIn struct{}

// SyncRemoteListOut is the output for sync-remote.list.
type SyncRemoteListOut struct {
	Items []SyncRemoteView `json:"items"`
}

// SyncRemoteCreateIn is the input for sync-remote.create.
type SyncRemoteCreateIn struct {
	IdempotentMeta
	Kind                    string `json:"kind" jsonschema:"Remote kind: git, huggingface, or webdav"`
	URL                     string `json:"url,omitzero" jsonschema:"Remote HTTPS URL (or omit with huggingFaceUser + huggingFaceRepo for Hugging Face datasets)"`
	HuggingFaceUser         string `json:"huggingFaceUser,omitzero" jsonschema:"Hugging Face username or organization namespace"`
	HuggingFaceRepo         string `json:"huggingFaceRepo,omitzero" jsonschema:"Hugging Face dataset repository name"`
	Branch                  string `json:"branch,omitzero" jsonschema:"Git branch name (default main)"`
	Enabled                 *bool  `json:"enabled,omitzero" jsonschema:"Whether remote is enabled (default true)"`
	OnDemandPDF             bool   `json:"onDemandPdf,omitzero" jsonschema:"Sync metadata only and download PDFs on demand"`
	IncludePrivate          bool   `json:"includePrivate,omitzero" jsonschema:"Include papers marked private in sync"`
	ConvertLinkedToManaged  bool   `json:"convertLinkedToManaged,omitzero" jsonschema:"Convert linked attachments to managed files when exporting"`
	AllowPublicMetadataOnly bool   `json:"allowPublicMetadataOnly,omitzero" jsonschema:"Allow pushing metadata without PDFs to a public repository"`
	ConfirmedNotPublic      bool   `json:"confirmedNotPublic,omitzero" jsonschema:"User confirmation that an unknown/self-hosted git repo is not public"`
	AutoSyncIntervalMinutes int    `json:"autoSyncIntervalMinutes,omitzero" jsonschema:"Automatic background sync interval in minutes (0 = manual only)"`
	Username                string `json:"username,omitzero" jsonschema:"Username for HTTP basic auth or git askpass"`
	CommitterName           string `json:"committerName,omitzero" jsonschema:"Git commit author/committer display name"`
	CommitterEmail          string `json:"committerEmail,omitzero" jsonschema:"Git commit author/committer email"`
	Token                   string `json:"token,omitzero" jsonschema:"Access token stored in platform secret store (write-only, never echoed)"`
}

// SyncRemoteUpdateIn is the input for sync-remote.update.
type SyncRemoteUpdateIn struct {
	op.WriteMeta
	ID                      string                `json:"id" jsonschema:"Sync remote ID"`
	Branch                  op.PatchField[string] `json:"branch,omitzero" jsonschema:"Updated git branch name"`
	Enabled                 op.PatchField[bool]   `json:"enabled,omitzero" jsonschema:"Enable or disable remote"`
	OnDemandPDF             op.PatchField[bool]   `json:"onDemandPdf,omitzero" jsonschema:"Toggle on-demand PDF mode"`
	IncludePrivate          op.PatchField[bool]   `json:"includePrivate,omitzero" jsonschema:"Toggle syncing private papers"`
	ConvertLinkedToManaged  op.PatchField[bool]   `json:"convertLinkedToManaged,omitzero" jsonschema:"Toggle converting linked attachments to managed"`
	AllowPublicMetadataOnly op.PatchField[bool]   `json:"allowPublicMetadataOnly,omitzero" jsonschema:"Toggle metadata-only push to public repos"`
	ConfirmedNotPublic      op.PatchField[bool]   `json:"confirmedNotPublic,omitzero" jsonschema:"Confirm unknown/self-hosted repo is not public"`
	AutoSyncIntervalMinutes op.PatchField[int]    `json:"autoSyncIntervalMinutes,omitzero" jsonschema:"Updated automatic sync interval in minutes (0 = manual only)"`
	Username                op.PatchField[string] `json:"username,omitzero" jsonschema:"Updated authentication username"`
	CommitterName           op.PatchField[string] `json:"committerName,omitzero" jsonschema:"Updated git committer name"`
	CommitterEmail          op.PatchField[string] `json:"committerEmail,omitzero" jsonschema:"Updated git committer email"`
	Token                   op.PatchField[string] `json:"token,omitzero" jsonschema:"Set a new access token or null to clear stored token (write-only)"`
}

// SyncRemoteWriteOut is returned by sync-remote.create and sync-remote.update.
type SyncRemoteWriteOut struct {
	Remote  *SyncRemoteView   `json:"remote,omitzero"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

// SyncRemoteDeleteIn is the input for sync-remote.delete.
type SyncRemoteDeleteIn struct {
	IdempotentMeta
	ID string `json:"id" jsonschema:"Sync remote ID to delete"`
}

// SyncRemoteDeleteOut is the output for sync-remote.delete.
type SyncRemoteDeleteOut struct {
	ID      string            `json:"id"`
	Deleted bool              `json:"deleted"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

// SyncRemoteCheckIn is the input for sync-remote.check.
type SyncRemoteCheckIn struct {
	ID              string `json:"id,omitzero" jsonschema:"Configured remote ID to check visibility for"`
	URL             string `json:"url,omitzero" jsonschema:"Ad-hoc repository URL to check visibility for"`
	HuggingFaceUser string `json:"huggingFaceUser,omitzero" jsonschema:"Optional Hugging Face username when checking a dataset"`
	HuggingFaceRepo string `json:"huggingFaceRepo,omitzero" jsonschema:"Optional Hugging Face dataset repo name"`
	Token           string `json:"token,omitzero" jsonschema:"Optional write-only access token override for visibility check (never echoed)"`
}

// SyncRemoteCheckOut is the output for sync-remote.check.
type SyncRemoteCheckOut struct {
	URL                  string `json:"url"`
	Visibility           string `json:"visibility"`
	IsHuggingFace        bool   `json:"isHuggingFace"`
	RequiresConfirmation bool   `json:"requiresConfirmation"`
	PublicPDFBlocked     bool   `json:"publicPdfBlocked"`
}

// SyncConflictListIn is the input for sync-conflict.list.
type SyncConflictListIn struct {
	RemoteID        string `json:"remoteId,omitzero" jsonschema:"Optional remote ID filter (omit for all remotes)"`
	IncludeResolved bool   `json:"includeResolved,omitzero" jsonschema:"Include already-resolved conflicts"`
	Cursor          string `json:"cursor,omitzero" jsonschema:"Opaque keyset pagination cursor returned by a previous call"`
	Limit           int    `json:"limit,omitzero" jsonschema:"Page size (default 50, max 200)"`
}

// SyncConflictListOut is the output for sync-conflict.list.
type SyncConflictListOut struct {
	Items      []SyncConflictView `json:"items"`
	Total      int                `json:"total,omitzero"`
	NextCursor string             `json:"nextCursor,omitzero"`
	HasMore    bool               `json:"hasMore,omitzero"`
	// Warnings is the spec 11.3 envelope slot; the list is cursor paged and never budget truncated.
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// SyncConflictResolveIn is the input for sync-conflict.resolve.
type SyncConflictResolveIn struct {
	IdempotentMeta
	ID     int64  `json:"id" jsonschema:"Sync conflict numeric ID"`
	Choice string `json:"choice" jsonschema:"Resolution choice: kept (keep current value) or discarded (restore discarded value)"`
}

// SyncConflictResolveOut is the output for sync-conflict.resolve.
type SyncConflictResolveOut struct {
	ID       int64             `json:"id"`
	Choice   string            `json:"choice"`
	Resolved bool              `json:"resolved"`
	DryRun   bool              `json:"dryRun,omitzero"`
	Changes  []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterSync registers sync.*, sync-remote.*, and sync-conflict.* operations on r.
func RegisterSync(r *op.Registry, deps SyncDeps) error {
	if err := r.RegisterFeature(op.FeatureFlag{
		Name:             FeatureRemoteSync,
		Owner:            "sync",
		RemovalCondition: "two real devices pass dual-device acceptance",
		Enabled:          deps.isFeatureEnabled,
	}); err != nil {
		return err
	}

	syncSurfaces := op.Surfaces{
		Desktop: op.On(),
		CLI:     op.On(),
		MCP:     op.Off(op.ReasonSecurity),
		HTTP:    op.LocalOnly(),
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync.get",
		Description:    "Inspect configured sync remotes, unresolved conflicts, storage footprint, and (when requested) git/git-lfs tooling.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, _ op.Caller, in SyncGetIn) (SyncGetOut, error) {
		return handleSyncGet(ctx, deps, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	if err := op.Register(r, op.Spec{
		Name:           "sync.run",
		Description:    "Enqueue and run a remote library synchronization cycle via the resident scheduler.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
		LongRunning:    true,
		ShortWait:      shortWait,
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncRunIn) (op.AsyncOutcome[SyncRunOut], error) {
		return handleSyncRun(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync.download",
		Description:    "Download one remote-only PDF attachment or all remote PDFs in a collection with SHA-256 verification.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncDownloadIn) (SyncDownloadOut, error) {
		return handleSyncDownload(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync-remote.list",
		Description:    "List configured Git (+ LFS) and WebDAV sync remotes.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, _ op.Caller, _ SyncRemoteListIn) (SyncRemoteListOut, error) {
		eng, err := deps.resolveSyncBackend(ctx)
		if err != nil {
			return SyncRemoteListOut{}, err
		}
		remotes, err := eng.ListRemotes(ctx)
		if err != nil {
			return SyncRemoteListOut{}, mapSyncErr(err)
		}
		items := make([]SyncRemoteView, 0, len(remotes))
		for _, rem := range remotes {
			tokSt, tokErr := eng.RemoteTokenStatus(rem.ID)
			if tokErr != nil && tokSt == "" {
				tokSt = armsync.TokenStatusUnavailable
			}
			items = append(items, projectSyncRemote(rem, tokSt))
		}
		return SyncRemoteListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync-remote.create",
		Description:    "Add a Git (+ LFS, including Hugging Face datasets) or WebDAV sync remote.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncRemoteCreateIn) (SyncRemoteWriteOut, error) {
		return handleSyncRemoteCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:                    "sync-remote.update",
		Description:             "Update mutable options or credentials for a configured sync remote.",
		Surfaces:                syncSurfaces,
		Effect:                  op.EffectWrite,
		RequiredScopes:          []op.AuthScope{op.ScopeWrite},
		DryRun:                  true,
		RequiresDesktopRevision: true,
		Feature:                 FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncRemoteUpdateIn) (SyncRemoteWriteOut, error) {
		return handleSyncRemoteUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync-remote.delete",
		Description:    "Remove a configured sync remote and clear its stored access token.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncRemoteDeleteIn) (SyncRemoteDeleteOut, error) {
		return handleSyncRemoteDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync-remote.check",
		Description:    "Check repository public/private visibility on GitHub, Hugging Face, or self-hosted hosts.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncRemoteCheckIn) (SyncRemoteCheckOut, error) {
		return handleSyncRemoteCheck(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "sync-conflict.list",
		Description:    "List sync conflicts recorded during three-way merges.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, _ op.Caller, in SyncConflictListIn) (SyncConflictListOut, error) {
		return handleSyncConflictList(ctx, deps, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "sync-conflict.resolve",
		Description:    "Resolve a sync conflict by keeping the winning value or restoring the discarded value.",
		Surfaces:       syncSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Feature:        FeatureRemoteSync,
	}, func(ctx context.Context, caller op.Caller, in SyncConflictResolveIn) (SyncConflictResolveOut, error) {
		return handleSyncConflictResolve(ctx, deps, caller, in)
	})
}

func handleSyncGet(ctx context.Context, deps SyncDeps, in SyncGetIn) (SyncGetOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncGetOut{}, err
	}
	remotes, err := eng.ListRemotes(ctx)
	if err != nil {
		return SyncGetOut{}, mapSyncErr(err)
	}
	outRemotes := make([]SyncRemoteView, 0, len(remotes))
	var maxLastSyncAt *int64
	for _, rem := range remotes {
		tokSt, tokErr := eng.RemoteTokenStatus(rem.ID)
		if tokErr != nil && tokSt == "" {
			tokSt = armsync.TokenStatusUnavailable
		}
		outRemotes = append(outRemotes, projectSyncRemote(rem, tokSt))
		if rem.LastSyncAt != nil && (maxLastSyncAt == nil || *rem.LastSyncAt > *maxLastSyncAt) {
			v := *rem.LastSyncAt
			maxLastSyncAt = &v
		}
	}

	unresolvedCount, err := eng.CountUnresolvedConflicts(ctx, "")
	if err != nil {
		return SyncGetOut{}, mapSyncErr(err)
	}
	outConflicts := make([]SyncConflictView, 0)
	hasMoreConflicts := unresolvedCount > 0
	var nextConflictCursor string
	if in.IncludeConflicts || in.ConflictLimit > 0 {
		conflicts, nextAfter, more, cErr := eng.ListConflictsPage(ctx, armsync.ConflictListOptions{
			Limit: in.ConflictLimit,
		})
		if cErr != nil {
			return SyncGetOut{}, mapSyncErr(cErr)
		}
		for _, sc := range conflicts {
			outConflicts = append(outConflicts, projectSyncConflict(sc))
		}
		hasMoreConflicts = more
		nextConflictCursor = formatSyncConflictCursor(nextAfter)
	}

	out := SyncGetOut{
		Remotes:             outRemotes,
		Conflicts:           outConflicts,
		UnresolvedConflicts: unresolvedCount,
		HasMoreConflicts:    hasMoreConflicts,
		NextConflictCursor:  nextConflictCursor,
		LastSyncAt:          maxLastSyncAt,
		ActiveJob:           activeSyncJob(ctx, deps.Jobs),
	}
	if stats, err := eng.StorageStats(ctx); err == nil {
		out.Storage = &stats
	}
	if in.ProbeTools {
		probeFn := deps.ProbeTools
		if probeFn == nil {
			// No probe wired (tests): report the tools as unavailable.
			probeFn = func(context.Context) armsync.ToolStatus { return armsync.ToolStatus{} }
		}
		pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		st := probeFn(pCtx)
		cancel()
		out.Tools = &SyncToolsView{
			GitAvailable: st.GitAvailable,
			GitVersion:   st.GitVersion,
			LFSAvailable: st.LFSAvailable,
			LFSVersion:   st.LFSVersion,
		}
	}
	return out, nil
}

func handleSyncRun(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncRunIn) (op.AsyncOutcome[SyncRunOut], error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return op.AsyncOutcome[SyncRunOut]{}, err
	}
	if deps.Jobs == nil || deps.DB == nil || deps.DB.Writer() == nil {
		return op.AsyncOutcome[SyncRunOut]{}, errs.New(errs.CodeUnavailable, "job backend or database is not configured")
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		// M-I-18: auto-generate requestId when omitted on EffectNetwork operations.
		idObj, err := uuid.NewV7()
		if err != nil {
			return op.AsyncOutcome[SyncRunOut]{}, errs.Wrap(errs.CodeInternal, "generate request id", err)
		}
		reqID = idObj.String()
	}

	remoteID := strings.TrimSpace(in.RemoteID)
	if remoteID != "" {
		rem, err := eng.GetRemote(ctx, remoteID)
		if err != nil {
			return op.AsyncOutcome[SyncRunOut]{}, mapSyncErr(err)
		}
		if !rem.Enabled {
			return op.AsyncOutcome[SyncRunOut]{}, mapSyncErr(armsync.ErrRemoteDisabled)
		}
		if err := deps.checkOutbound(ctx, caller, privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, rem.Kind, rem.URL); err != nil {
			return op.AsyncOutcome[SyncRunOut]{}, err
		}
	} else {
		remotes, err := eng.ListRemotes(ctx)
		if err != nil {
			return op.AsyncOutcome[SyncRunOut]{}, mapSyncErr(err)
		}
		enabledCount := 0
		for _, rem := range remotes {
			if !rem.Enabled {
				continue
			}
			enabledCount++
			if err := deps.checkOutbound(ctx, caller, privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, rem.Kind, rem.URL); err != nil {
				return op.AsyncOutcome[SyncRunOut]{}, err
			}
		}
		if enabledCount == 0 {
			if err := deps.checkOutbound(ctx, caller, privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, "", ""); err != nil {
				return op.AsyncOutcome[SyncRunOut]{}, err
			}
		}
	}

	payload, err := json.Marshal(map[string]any{
		"remoteId": remoteID,
		"runTag":   reqID,
	})
	if err != nil {
		return op.AsyncOutcome[SyncRunOut]{}, errs.Wrap(errs.CodeInternal, "encode sync job payload", err)
	}
	inputHash, err := hashOpInput(struct{ RemoteID string }{remoteID})
	if err != nil {
		return op.AsyncOutcome[SyncRunOut]{}, err
	}
	dedupeKey := sched.DedupeKey(pipeline.KindSync, remoteID, reqID)

	var replayed bool
	job, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "sync.run", op.WriteMeta{RequestID: reqID}),
		inputHash,
		func(tx *sql.Tx) (model.Job, error) {
			j, err := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
				Kind:      pipeline.KindSync,
				Payload:   payload,
				DedupeKey: dedupeKey,
				Priority:  5,
			})
			if err != nil {
				return model.Job{}, mapPipelineErr(err)
			}
			return j, nil
		},
		func(_ context.Context, j model.Job, rep bool) (model.Job, error) {
			replayed = rep
			return j, nil
		},
	)
	if err != nil {
		return op.AsyncOutcome[SyncRunOut]{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Events, event.DomainJob, job.ID)
	}

	return awaitJobShort(ctx, deps.Jobs, deps.Events, deps.ShortWait, reqID, job, func(doneJob model.Job) (SyncRunOut, error) {
		switch doneJob.Status {
		case model.JobFailed:
			return SyncRunOut{}, errs.New(errs.CodeInternal, armsync.RedactURLCredentials(doneJob.Error))
		case model.JobCanceled:
			return SyncRunOut{}, errs.New(errs.CodeCanceled, "sync job canceled")
		case model.JobSkipped:
			return SyncRunOut{}, errs.New(errs.CodePolicyDenied, "sync job skipped: "+armsync.RedactURLCredentials(doneJob.Error))
		}
		return SyncRunOut{
			JobID:    doneJob.ID,
			RemoteID: remoteID,
			Status:   doneJob.Status,
		}, nil
	})
}

func handleSyncDownload(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncDownloadIn) (SyncDownloadOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncDownloadOut{}, err
	}
	if deps.Pool == nil {
		return SyncDownloadOut{}, errs.New(errs.CodeUnavailable, "sync rate-limiter pool is not configured")
	}
	attID := strings.TrimSpace(in.AttachmentID)
	colID := strings.TrimSpace(in.CollectionID)
	if (attID == "" && colID == "") || (attID != "" && colID != "") {
		return SyncDownloadOut{}, errs.New(errs.CodeInvalidArgument, "specify exactly one of attachmentId or collectionId")
	}

	remoteID := strings.TrimSpace(in.RemoteID)
	var targetKind, targetURL string
	if remoteID != "" {
		rem, err := eng.GetRemote(ctx, remoteID)
		if err != nil {
			return SyncDownloadOut{}, mapSyncErr(err)
		}
		targetKind = rem.Kind
		targetURL = rem.URL
	} else {
		remotes, err := eng.ListRemotes(ctx)
		if err != nil {
			return SyncDownloadOut{}, mapSyncErr(err)
		}
		for _, rem := range remotes {
			if rem.Enabled {
				remoteID = rem.ID
				targetKind = rem.Kind
				targetURL = rem.URL
				break
			}
		}
		if remoteID == "" {
			return SyncDownloadOut{}, errs.New(errs.CodeNotFound, "no enabled sync remote configured")
		}
	}

	if err := deps.checkOutbound(ctx, caller, privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync"}, targetKind, targetURL); err != nil {
		return SyncDownloadOut{}, err
	}

	release, err := deps.Pool.Acquire(ctx, sched.PriorityInteractive)
	if err != nil {
		var pausedErr *sched.PoolPausedError
		if errors.As(err, &pausedErr) {
			e := errs.Wrap(errs.CodeRateLimited, pausedErr.Error(), err).WithRetryable(true)
			if pausedErr.RetryAfter > 0 {
				e = e.WithDetail("retryAfterSeconds", int(pausedErr.RetryAfter.Seconds()))
			}
			return SyncDownloadOut{}, e
		}
		return SyncDownloadOut{}, errs.Wrap(errs.CodeUnavailable, "acquire sync pool", err)
	}
	defer release()

	if attID != "" {
		if err := eng.DownloadAttachment(ctx, remoteID, attID); err != nil {
			deps.Pool.PauseOn429(err)
			return SyncDownloadOut{}, mapSyncErr(err)
		}
		deps.publishAttachmentPapers(ctx, []string{attID})
		return SyncDownloadOut{
			RemoteID:      remoteID,
			AttachmentIDs: []string{attID},
			Downloaded:    1,
		}, nil
	}

	res, err := eng.DownloadCollectionAttachments(ctx, remoteID, colID, in.Recursive)
	if err != nil {
		deps.Pool.PauseOn429(err)
		return SyncDownloadOut{}, mapSyncErr(err)
	}
	if res.Downloaded > 0 {
		deps.publishAttachmentPapers(ctx, res.AttachmentIDs)
	}
	if res.Downloaded == 0 && res.Failed > 0 {
		msg := "all collection attachment downloads failed"
		if len(res.Errors) > 0 {
			msg = strings.Join(res.Errors, "; ")
		}
		return SyncDownloadOut{}, errs.New(errs.CodeInternal, msg).WithDetail("failed", res.Failed)
	}
	return SyncDownloadOut{
		RemoteID:      remoteID,
		CollectionID:  res.CollectionID,
		AttachmentIDs: res.AttachmentIDs,
		Downloaded:    res.Downloaded,
		Skipped:       res.Skipped,
		Failed:        res.Failed,
		Errors:        res.Errors,
	}, nil
}

func handleSyncRemoteCreate(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncRemoteCreateIn) (SyncRemoteWriteOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncRemoteWriteOut{}, err
	}
	if deps.DB == nil || deps.DB.Writer() == nil {
		return SyncRemoteWriteOut{}, errs.New(errs.CodeUnavailable, "database is not configured")
	}
	kind, resolvedURL, err := normalizeSyncRemoteCreate(in.Kind, in.URL, in.HuggingFaceUser, in.HuggingFaceRepo)
	if err != nil {
		return SyncRemoteWriteOut{}, mapSyncErr(err)
	}
	if err := armsync.ValidateAutoSyncInterval(in.AutoSyncIntervalMinutes); err != nil {
		return SyncRemoteWriteOut{}, mapSyncErr(err)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" && kind == armsync.KindGit {
		branch = armsync.DefaultBranch
	}
	if kind == armsync.KindGit {
		if err := armsync.ValidateGitBranchName(branch); err != nil {
			return SyncRemoteWriteOut{}, mapSyncErr(err)
		}
	}

	if in.DryRun {
		return SyncRemoteWriteOut{
			DryRun: true,
			Changes: []op.DryRunChange{{
				Kind:   "create",
				Target: resolvedURL,
				Detail: fmt.Sprintf("create %s sync remote", kind),
			}},
		}, nil
	}

	token := strings.TrimSpace(in.Token)
	// Never include plaintext token in receipt hash or receipt payload.
	inputHash, err := hashOpInput(struct {
		Kind                    string
		URL                     string
		Branch                  string
		Enabled                 bool
		OnDemandPDF             bool
		IncludePrivate          bool
		ConvertLinkedToManaged  bool
		AllowPublicMetadataOnly bool
		ConfirmedNotPublic      bool
		AutoSyncIntervalMinutes int
		Username                string
		CommitterName           string
		CommitterEmail          string
		HasToken                bool
	}{
		Kind:                    kind,
		URL:                     resolvedURL,
		Branch:                  branch,
		Enabled:                 enabled,
		OnDemandPDF:             in.OnDemandPDF,
		IncludePrivate:          in.IncludePrivate,
		ConvertLinkedToManaged:  in.ConvertLinkedToManaged,
		AllowPublicMetadataOnly: in.AllowPublicMetadataOnly,
		ConfirmedNotPublic:      in.ConfirmedNotPublic,
		AutoSyncIntervalMinutes: in.AutoSyncIntervalMinutes,
		Username:                strings.TrimSpace(in.Username),
		CommitterName:           strings.TrimSpace(in.CommitterName),
		CommitterEmail:          strings.TrimSpace(in.CommitterEmail),
		HasToken:                token != "",
	})
	if err != nil {
		return SyncRemoteWriteOut{}, err
	}

	var secretWrittenID string
	var replayed bool
	out, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newIdempotentReceiptKey(caller, "sync-remote.create", in.IdempotentMeta),
		inputHash,
		func(tx *sql.Tx) (SyncRemoteWriteOut, error) {
			created, err := eng.AddRemoteTx(ctx, tx, armsync.Remote{
				Kind:    kind,
				URL:     resolvedURL,
				Branch:  branch,
				Enabled: enabled,
				Options: armsync.RemoteOptions{
					OnDemandPDF:             in.OnDemandPDF,
					IncludePrivate:          in.IncludePrivate,
					ConvertLinkedToManaged:  in.ConvertLinkedToManaged,
					AllowPublicMetadataOnly: in.AllowPublicMetadataOnly,
					ConfirmedNotPublic:      in.ConfirmedNotPublic,
					AutoSyncIntervalMinutes: in.AutoSyncIntervalMinutes,
					Username:                strings.TrimSpace(in.Username),
					CommitterName:           strings.TrimSpace(in.CommitterName),
					CommitterEmail:          strings.TrimSpace(in.CommitterEmail),
				},
			})
			if err != nil {
				return SyncRemoteWriteOut{}, mapSyncErr(err)
			}
			if token != "" {
				if err := eng.SetRemoteToken(created.ID, token); err != nil {
					return SyncRemoteWriteOut{}, mapSyncErr(err)
				}
				secretWrittenID = created.ID
			}
			tokSt, _ := eng.RemoteTokenStatus(created.ID)
			view := projectSyncRemote(created, tokSt)
			return SyncRemoteWriteOut{Remote: &view}, nil
		},
		func(_ context.Context, stored SyncRemoteWriteOut, rep bool) (SyncRemoteWriteOut, error) {
			replayed = rep
			return stored, nil
		},
	)
	if err != nil {
		if secretWrittenID != "" {
			eng.DeleteRemoteSecret(secretWrittenID)
		}
		return SyncRemoteWriteOut{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Events, event.DomainConfig)
	}
	return out, nil
}

func handleSyncRemoteUpdate(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncRemoteUpdateIn) (SyncRemoteWriteOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncRemoteWriteOut{}, err
	}
	if deps.DB == nil || deps.DB.Writer() == nil {
		return SyncRemoteWriteOut{}, errs.New(errs.CodeUnavailable, "database is not configured")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}

	var patch armsync.RemoteUpdatePatch
	if in.Branch.Set {
		if in.Branch.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "branch cannot be null")
		}
		v := in.Branch.Value
		patch.Branch = &v
	}
	if in.Enabled.Set {
		if in.Enabled.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "enabled cannot be null")
		}
		v := in.Enabled.Value
		patch.Enabled = &v
	}
	if in.OnDemandPDF.Set {
		if in.OnDemandPDF.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "onDemandPdf cannot be null")
		}
		v := in.OnDemandPDF.Value
		patch.OnDemandPDF = &v
	}
	if in.IncludePrivate.Set {
		if in.IncludePrivate.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "includePrivate cannot be null")
		}
		v := in.IncludePrivate.Value
		patch.IncludePrivate = &v
	}
	if in.ConvertLinkedToManaged.Set {
		if in.ConvertLinkedToManaged.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "convertLinkedToManaged cannot be null")
		}
		v := in.ConvertLinkedToManaged.Value
		patch.ConvertLinkedToManaged = &v
	}
	if in.AllowPublicMetadataOnly.Set {
		if in.AllowPublicMetadataOnly.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "allowPublicMetadataOnly cannot be null")
		}
		v := in.AllowPublicMetadataOnly.Value
		patch.AllowPublicMetadataOnly = &v
	}
	if in.ConfirmedNotPublic.Set {
		if in.ConfirmedNotPublic.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "confirmedNotPublic cannot be null")
		}
		v := in.ConfirmedNotPublic.Value
		patch.ConfirmedNotPublic = &v
	}
	if in.AutoSyncIntervalMinutes.Set {
		if in.AutoSyncIntervalMinutes.Clear {
			return SyncRemoteWriteOut{}, errs.New(errs.CodeInvalidArgument, "autoSyncIntervalMinutes cannot be null")
		}
		if err := armsync.ValidateAutoSyncInterval(in.AutoSyncIntervalMinutes.Value); err != nil {
			return SyncRemoteWriteOut{}, mapSyncErr(err)
		}
		v := in.AutoSyncIntervalMinutes.Value
		patch.AutoSyncIntervalMinutes = &v
	}
	if in.Username.Set {
		v := ""
		if !in.Username.Clear {
			v = in.Username.Value
		}
		patch.Username = &v
	}
	if in.CommitterName.Set {
		v := ""
		if !in.CommitterName.Clear {
			v = in.CommitterName.Value
		}
		patch.CommitterName = &v
	}
	if in.CommitterEmail.Set {
		v := ""
		if !in.CommitterEmail.Clear {
			v = in.CommitterEmail.Value
		}
		patch.CommitterEmail = &v
	}

	if in.DryRun {
		cur, err := eng.GetRemote(ctx, id)
		if err != nil {
			return SyncRemoteWriteOut{}, mapSyncErr(err)
		}
		if err := op.CheckRevision(in.ExpectedRevision, cur.Revision); err != nil {
			return SyncRemoteWriteOut{}, err
		}
		tokSt, _ := eng.RemoteTokenStatus(cur.ID)
		view := projectSyncRemote(cur, tokSt)
		return SyncRemoteWriteOut{
			Remote: &view,
			DryRun: true,
			Changes: []op.DryRunChange{{
				Kind:   "update",
				Target: id,
				Detail: "update sync remote configuration",
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		ID               string
		Patch            armsync.RemoteUpdatePatch
		ExpectedRevision *int64
		TokenSet         bool
		TokenClear       bool
	}{
		ID:               id,
		Patch:            patch,
		ExpectedRevision: in.ExpectedRevision,
		TokenSet:         in.Token.Set && !in.Token.Clear,
		TokenClear:       in.Token.Set && in.Token.Clear,
	})
	if err != nil {
		return SyncRemoteWriteOut{}, err
	}

	// Serialize with any in-flight sync of this remote so a finishing sync
	// cannot rewrite the sync cursor that a branch change just cleared.
	unlock := eng.LockRemote(id)
	defer unlock()

	var replayed bool
	out, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "sync-remote.update", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (SyncRemoteWriteOut, error) {
			updated, err := eng.UpdateRemoteTx(ctx, tx, id, patch, in.ExpectedRevision)
			if err != nil {
				return SyncRemoteWriteOut{}, mapSyncErr(err)
			}
			if in.Token.Set {
				if in.Token.Clear {
					if err := eng.ClearRemoteToken(id); err != nil {
						return SyncRemoteWriteOut{}, mapSyncErr(err)
					}
				} else {
					if err := eng.SetRemoteToken(id, in.Token.Value); err != nil {
						return SyncRemoteWriteOut{}, mapSyncErr(err)
					}
				}
			}
			tokSt, _ := eng.RemoteTokenStatus(updated.ID)
			view := projectSyncRemote(updated, tokSt)
			return SyncRemoteWriteOut{Remote: &view}, nil
		},
		func(_ context.Context, stored SyncRemoteWriteOut, rep bool) (SyncRemoteWriteOut, error) {
			replayed = rep
			return stored, nil
		},
	)
	if err != nil {
		return SyncRemoteWriteOut{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Events, event.DomainConfig)
	}
	return out, nil
}

func handleSyncRemoteDelete(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncRemoteDeleteIn) (SyncRemoteDeleteOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncRemoteDeleteOut{}, err
	}
	if deps.DB == nil || deps.DB.Writer() == nil {
		return SyncRemoteDeleteOut{}, errs.New(errs.CodeUnavailable, "database is not configured")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return SyncRemoteDeleteOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}

	if in.DryRun {
		cur, err := eng.GetRemote(ctx, id)
		if err != nil {
			return SyncRemoteDeleteOut{}, mapSyncErr(err)
		}
		return SyncRemoteDeleteOut{
			ID:      cur.ID,
			Deleted: false,
			DryRun:  true,
			Changes: []op.DryRunChange{{
				Kind:   "delete",
				Target: cur.ID,
				Detail: fmt.Sprintf("delete %s sync remote %s", cur.Kind, cur.URL),
			}},
		}, nil
	}

	// Serialize with any in-flight sync or download of this remote so its
	// push and journal replay never race the delete.
	unlock := eng.LockRemote(id)
	defer unlock()
	if err := eng.ReplayRemoteJournal(ctx, id); err != nil {
		return SyncRemoteDeleteOut{}, mapSyncErr(err)
	}
	inputHash, err := hashOpInput(struct{ ID string }{id})
	if err != nil {
		return SyncRemoteDeleteOut{}, err
	}
	var replayed bool
	out, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newIdempotentReceiptKey(caller, "sync-remote.delete", in.IdempotentMeta),
		inputHash,
		func(tx *sql.Tx) (SyncRemoteDeleteOut, error) {
			if err := eng.DeleteRemoteTx(ctx, tx, id); err != nil {
				return SyncRemoteDeleteOut{}, mapSyncErr(err)
			}
			return SyncRemoteDeleteOut{ID: id, Deleted: true}, nil
		},
		func(_ context.Context, stored SyncRemoteDeleteOut, rep bool) (SyncRemoteDeleteOut, error) {
			replayed = rep
			return stored, nil
		},
	)
	if err != nil {
		return SyncRemoteDeleteOut{}, err
	}
	if !replayed {
		eng.DeleteRemoteSecret(id)
		eng.RemoveRemoteState(id)
		emitDomainEvent(deps.Events, event.DomainConfig)
	}
	return out, nil
}

func handleSyncRemoteCheck(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncRemoteCheckIn) (SyncRemoteCheckOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncRemoteCheckOut{}, err
	}
	id := strings.TrimSpace(in.ID)
	rawURL := strings.TrimSpace(in.URL)
	if id == "" && rawURL == "" && (strings.TrimSpace(in.HuggingFaceUser) != "" || strings.TrimSpace(in.HuggingFaceRepo) != "") {
		var err error
		rawURL, err = armsync.NormalizeHuggingFaceDatasetURL(in.HuggingFaceUser, in.HuggingFaceRepo)
		if err != nil {
			return SyncRemoteCheckOut{}, mapSyncErr(err)
		}
	}
	if id == "" && rawURL == "" {
		return SyncRemoteCheckOut{}, errs.New(errs.CodeInvalidArgument, "id, url, or (huggingFaceUser + huggingFaceRepo) is required")
	}

	resolvedURL := rawURL
	remoteKind := armsync.KindGit
	if id != "" {
		rem, err := eng.GetRemote(ctx, id)
		if err != nil {
			return SyncRemoteCheckOut{}, mapSyncErr(err)
		}
		resolvedURL = rem.URL
		remoteKind = rem.Kind
	} else {
		var err error
		resolvedURL, err = armsync.ValidateRemoteURL(rawURL)
		if err != nil {
			return SyncRemoteCheckOut{}, mapSyncErr(err)
		}
	}
	if err := deps.checkOutbound(ctx, caller, privacy.RequestMeta{Kind: privacy.KindSync, Source: "sync_visibility"}, remoteKind, resolvedURL); err != nil {
		return SyncRemoteCheckOut{}, err
	}

	tokenOverride := strings.TrimSpace(in.Token)
	vis, err := eng.CheckRemoteVisibility(ctx, id, rawURL, tokenOverride)
	if err != nil {
		return SyncRemoteCheckOut{}, redactSecretFromErr(mapSyncErr(err), tokenOverride)
	}
	return SyncRemoteCheckOut{
		URL:                  resolvedURL,
		Visibility:           vis.String(),
		IsHuggingFace:        armsync.IsHuggingFaceURL(resolvedURL),
		RequiresConfirmation: vis == armsync.VisibilityUnknown && !strings.HasPrefix(resolvedURL, "file://") && !armsync.IsKnownVisibilityHost(resolvedURL),
		PublicPDFBlocked:     vis == armsync.VisibilityPublic,
	}, nil
}

func handleSyncConflictList(ctx context.Context, deps SyncDeps, in SyncConflictListIn) (SyncConflictListOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncConflictListOut{}, err
	}
	remoteID := strings.TrimSpace(in.RemoteID)
	if remoteID != "" {
		if _, err := eng.GetRemote(ctx, remoteID); err != nil {
			return SyncConflictListOut{}, mapSyncErr(err)
		}
	}
	afterID, err := parseSyncConflictCursor(in.Cursor)
	if err != nil {
		return SyncConflictListOut{}, err
	}
	conflicts, nextAfter, hasMore, err := eng.ListConflictsPage(ctx, armsync.ConflictListOptions{
		RemoteID:        remoteID,
		IncludeResolved: in.IncludeResolved,
		AfterID:         afterID,
		Limit:           in.Limit,
	})
	if err != nil {
		return SyncConflictListOut{}, mapSyncErr(err)
	}
	items := make([]SyncConflictView, 0, len(conflicts))
	for _, sc := range conflicts {
		items = append(items, projectSyncConflict(sc))
	}
	var total int
	if !in.IncludeResolved {
		if cnt, cErr := eng.CountUnresolvedConflicts(ctx, remoteID); cErr == nil {
			total = cnt
		}
	}
	return SyncConflictListOut{
		Items:      items,
		Total:      total,
		NextCursor: formatSyncConflictCursor(nextAfter),
		HasMore:    hasMore,
	}, nil
}

func handleSyncConflictResolve(ctx context.Context, deps SyncDeps, caller op.Caller, in SyncConflictResolveIn) (SyncConflictResolveOut, error) {
	eng, err := deps.resolveSyncBackend(ctx)
	if err != nil {
		return SyncConflictResolveOut{}, err
	}
	if deps.DB == nil || deps.DB.Writer() == nil {
		return SyncConflictResolveOut{}, errs.New(errs.CodeUnavailable, "database is not configured")
	}
	if in.ID <= 0 {
		return SyncConflictResolveOut{}, errs.New(errs.CodeInvalidArgument, "id must be a positive conflict ID")
	}
	choice := strings.ToLower(strings.TrimSpace(in.Choice))
	if choice != "kept" && choice != "discarded" {
		return SyncConflictResolveOut{}, errs.New(errs.CodeInvalidArgument, "choice must be 'kept' or 'discarded'")
	}

	if in.DryRun {
		return SyncConflictResolveOut{
			ID:       in.ID,
			Choice:   choice,
			Resolved: false,
			DryRun:   true,
			Changes: []op.DryRunChange{{
				Kind:   "update",
				Target: fmt.Sprintf("conflict:%d", in.ID),
				Detail: fmt.Sprintf("resolve sync conflict with choice=%s", choice),
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		ID     int64
		Choice string
	}{in.ID, choice})
	if err != nil {
		return SyncConflictResolveOut{}, err
	}
	var cleanupFiles []string
	var replayed bool
	conflictPaperID := deps.conflictPaperID(ctx, in.ID)
	out, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newIdempotentReceiptKey(caller, "sync-conflict.resolve", in.IdempotentMeta),
		inputHash,
		func(tx *sql.Tx) (SyncConflictResolveOut, error) {
			files, err := eng.ResolveConflictTx(ctx, tx, in.ID, choice)
			if err != nil {
				return SyncConflictResolveOut{}, mapSyncErr(err)
			}
			cleanupFiles = files
			return SyncConflictResolveOut{
				ID:       in.ID,
				Choice:   choice,
				Resolved: true,
			}, nil
		},
		func(_ context.Context, stored SyncConflictResolveOut, rep bool) (SyncConflictResolveOut, error) {
			replayed = rep
			return stored, nil
		},
	)
	if err != nil {
		return SyncConflictResolveOut{}, err
	}
	if !replayed {
		eng.CleanupResolvedConflictFiles(cleanupFiles)
		if choice == "discarded" || len(cleanupFiles) > 0 {
			deps.publishSyncPaperChange(conflictPaperID)
		}
	}
	return out, nil
}
