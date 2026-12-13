package ops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/errs"
)

// EnvFeatureRemoteSync is the temporary process-level developer/QA toggle that
// enables the hidden remote_sync feature and UI entry points for spec.md §19.9
// dual-device acceptance testing (M-A-24, M-S-06). It is off by default and
// never written to config.toml or exposed as a user setting.
const EnvFeatureRemoteSync = "ARMARI_FEATURE_REMOTE_SYNC"

// RemoteSyncFeatureEnabled reports whether the remote_sync feature flag is
// enabled for the current process via EnvFeatureRemoteSync.
func RemoteSyncFeatureEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(EnvFeatureRemoteSync)))
	return v == "1" || v == "true"
}

func (d SyncDeps) isFeatureEnabled() bool {
	if d.FeatureEnabled != nil {
		return d.FeatureEnabled()
	}
	return RemoteSyncFeatureEnabled()
}

// SyncActiveJobView summarizes an active or queued sync job for the status surface (spec.md §19.8).
type SyncActiveJobView struct {
	JobID     string             `json:"jobId"`
	Status    string             `json:"status"`
	Progress  *model.JobProgress `json:"progress,omitzero"`
	CreatedAt int64              `json:"createdAt"`
	StartedAt *int64             `json:"startedAt,omitzero"`
}

func activeSyncJob(ctx context.Context, jobs JobBackend) *SyncActiveJobView {
	if jobs == nil {
		return nil
	}
	list, _, err := jobs.ListJobs(ctx, JobListFilter{
		Kinds:    []string{pipeline.KindSync},
		Statuses: []string{model.JobRunning, model.JobQueued},
		Limit:    5,
	})
	if err != nil || len(list) == 0 {
		return nil
	}
	chosen := list[0]
	for _, j := range list {
		if j.Status == model.JobRunning {
			chosen = j
			break
		}
	}
	return &SyncActiveJobView{
		JobID:     chosen.ID,
		Status:    chosen.Status,
		Progress:  chosen.Progress,
		CreatedAt: chosen.CreatedAt,
		StartedAt: chosen.StartedAt,
	}
}

// KindHuggingFace is the accepted API shorthand for creating a Hugging Face
// dataset Git (+ LFS) remote; it normalizes to armsync.KindGit in SQLite.
const KindHuggingFace = "huggingface"

func normalizeSyncRemoteCreate(kind, rawURL, hfUser, hfRepo string) (storedKind, resolvedURL string, err error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case armsync.KindGit:
		u, err := resolveSyncRemoteURL(armsync.KindGit, rawURL, hfUser, hfRepo)
		if err != nil {
			return "", "", err
		}
		return armsync.KindGit, u, nil
	case KindHuggingFace:
		u, err := resolveSyncRemoteURL(armsync.KindGit, rawURL, hfUser, hfRepo)
		if err != nil {
			return "", "", err
		}
		if !armsync.IsHuggingFaceDatasetURL(u) {
			return "", "", errs.New(errs.CodeInvalidArgument, "huggingface remote requires a https://huggingface.co/datasets/<user>/<repo> URL or huggingFaceUser + huggingFaceRepo")
		}
		return armsync.KindGit, u, nil
	case armsync.KindWebDAV:
		u, err := resolveSyncRemoteURL(armsync.KindWebDAV, rawURL, "", "")
		if err != nil {
			return "", "", err
		}
		return armsync.KindWebDAV, u, nil
	default:
		return "", "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported remote kind %q (want git, huggingface, or webdav)", kind))
	}
}

func resolveSyncRemoteURL(kind, rawURL, hfUser, hfRepo string) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u != "" {
		return armsync.ValidateRemoteURLForKind(kind, u)
	}
	if kind == armsync.KindGit && (strings.TrimSpace(hfUser) != "" || strings.TrimSpace(hfRepo) != "") {
		return armsync.NormalizeHuggingFaceDatasetURL(hfUser, hfRepo)
	}
	return "", errs.New(errs.CodeInvalidArgument, "url (or huggingFaceUser + huggingFaceRepo for git/huggingface) is required")
}

func parseSyncConflictCursor(cursor string) (int64, error) {
	raw := strings.TrimSpace(cursor)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errs.New(errs.CodeInvalidArgument, "invalid conflict pagination cursor")
	}
	return n, nil
}

func formatSyncConflictCursor(afterID int64) string {
	if afterID <= 0 {
		return ""
	}
	return strconv.FormatInt(afterID, 10)
}

func redactSecretFromErr(err error, secret string) error {
	if err == nil {
		return nil
	}
	apiErr := errs.FromError(err)
	if apiErr == nil {
		return armsync.SanitizeError(err, secret)
	}
	msg := armsync.RedactURLCredentials(apiErr.Message)
	if secret != "" && strings.Contains(msg, secret) {
		msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
	}
	sanitizedCause := armsync.SanitizeError(apiErr.Cause, secret)
	if msg != apiErr.Message || sanitizedCause != apiErr.Cause {
		cloned := *apiErr
		cloned.Message = msg
		cloned.Cause = sanitizedCause
		return &cloned
	}
	return apiErr
}

func projectSyncRemote(r armsync.Remote, tokenStatus string) SyncRemoteView {
	if tokenStatus == "" {
		tokenStatus = armsync.TokenStatusUnavailable
	}
	safeURL := armsync.RedactURLCredentials(r.URL)
	vis := "unchecked"
	if r.Kind == armsync.KindWebDAV || (r.Options.ConfirmedNotPublic && !armsync.IsKnownVisibilityHost(safeURL)) {
		vis = "private"
	}
	name := deriveSyncRemoteName(safeURL, r.Kind)
	return SyncRemoteView{
		ID:                      r.ID,
		Kind:                    r.Kind,
		Name:                    name,
		URL:                     safeURL,
		Branch:                  r.Branch,
		Enabled:                 r.Enabled,
		Revision:                r.Revision,
		Visibility:              vis,
		IsHuggingFace:           armsync.IsHuggingFaceURL(safeURL),
		OnDemandPDF:             r.Options.OnDemandPDF,
		IncludePrivate:          r.Options.IncludePrivate,
		ConvertLinkedToManaged:  r.Options.ConvertLinkedToManaged,
		AllowPublicMetadataOnly: r.Options.AllowPublicMetadataOnly,
		ConfirmedNotPublic:      r.Options.ConfirmedNotPublic,
		AutoSyncIntervalMinutes: r.Options.AutoSyncIntervalMinutes,
		Username:                r.Options.Username,
		CommitterName:           r.Options.CommitterName,
		CommitterEmail:          r.Options.CommitterEmail,
		TokenStatus:             tokenStatus,
		LastSyncAt:              r.LastSyncAt,
		LastSyncRev:             r.LastSyncRev,
		CreatedAt:               r.CreatedAt,
	}
}

func deriveSyncRemoteName(rawURL, kind string) string {
	if u, err := armsync.ParseURLSafe(rawURL); err == nil && u.Hostname() != "" {
		p := strings.Trim(u.Path, "/")
		if p != "" {
			return u.Hostname() + "/" + p
		}
		return u.Hostname()
	}
	if kind == armsync.KindGit {
		return "Git Remote"
	}
	return "WebDAV Remote"
}

func projectSyncConflict(sc armsync.SyncConflict) SyncConflictView {
	title := sc.EntityTitle
	if title == "" {
		title = sc.EntityID
	}
	return SyncConflictView{
		ID:            sc.ID,
		RemoteID:      sc.RemoteID,
		Entity:        sc.Entity,
		EntityID:      sc.EntityID,
		EntityTitle:   title,
		Field:         sc.Field,
		Kept:          sc.Kept,
		Discarded:     sc.Discarded,
		DiscardedFrom: sc.DiscardedFrom,
		CreatedAt:     sc.CreatedAt,
		ResolvedAt:    sc.ResolvedAt,
	}
}

func mapSyncErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *errs.Error
	if errors.As(err, &apiErr) {
		return redactSecretFromErr(apiErr, "")
	}
	cleanErr := armsync.SanitizeError(err)
	redactedMsg := armsync.RedactURLCredentials(cleanErr.Error())
	var revErr *armsync.RevisionMismatchError
	if errors.As(cleanErr, &revErr) {
		return errs.Wrap(errs.CodeConflict, revErr.Error(), cleanErr).
			WithDetail("expectedRevision", revErr.Expected).
			WithDetail("actualRevision", revErr.Actual)
	}
	var httpErr *armsync.HTTPStatusError
	if errors.As(cleanErr, &httpErr) {
		httpMsg := armsync.RedactURLCredentials(httpErr.Error())
		switch httpErr.StatusCode {
		case http.StatusTooManyRequests:
			e := errs.Wrap(errs.CodeRateLimited, httpMsg, cleanErr).WithRetryable(true)
			if httpErr.RetryAfter > 0 {
				e = e.WithDetail("retryAfterSeconds", int(httpErr.RetryAfter.Seconds()))
			}
			return e
		case http.StatusUnauthorized:
			return errs.Wrap(errs.CodeUnauthenticated, httpMsg, cleanErr)
		case http.StatusForbidden:
			return errs.Wrap(errs.CodeForbidden, httpMsg, cleanErr)
		}
	}
	switch {
	case errors.Is(cleanErr, privacy.ErrDenied):
		return errs.Wrap(errs.CodePolicyDenied, redactedMsg, cleanErr)
	case errors.Is(cleanErr, armsync.ErrInvalidInput):
		return errs.Wrap(errs.CodeInvalidArgument, redactedMsg, cleanErr)
	case errors.Is(cleanErr, armsync.ErrRemoteNotFound), errors.Is(cleanErr, armsync.ErrConflictNotFound):
		return errs.Wrap(errs.CodeNotFound, redactedMsg, cleanErr)
	case errors.Is(cleanErr, armsync.ErrSyncInProgress),
		errors.Is(cleanErr, armsync.ErrWebDAVLocked),
		errors.Is(cleanErr, armsync.ErrPendingMaterializationJournal):
		return errs.Wrap(errs.CodeConflict, redactedMsg, cleanErr).WithRetryable(true)
	case errors.Is(cleanErr, armsync.ErrConflictAlreadyResolved),
		errors.Is(cleanErr, armsync.ErrCollectionCycle),
		errors.Is(cleanErr, armsync.ErrRevisionConflict):
		return errs.Wrap(errs.CodeConflict, redactedMsg, cleanErr)
	case errors.Is(cleanErr, armsync.ErrRemoteDisabled),
		errors.Is(cleanErr, armsync.ErrPublicRepoPDFRefused),
		errors.Is(cleanErr, armsync.ErrUnconfirmedVisibility),
		errors.Is(cleanErr, armsync.ErrPrivatePaperBlocked):
		return errs.Wrap(errs.CodePolicyDenied, redactedMsg, cleanErr)
	case errors.Is(cleanErr, armsync.ErrToolUnavailable),
		errors.Is(cleanErr, armsync.ErrSecretLocked),
		errors.Is(cleanErr, armsync.ErrSecretUnavailable):
		return errs.Wrap(errs.CodeUnavailable, redactedMsg, cleanErr)
	default:
		return errs.Wrap(errs.CodeInternal, redactedMsg, cleanErr)
	}
}
