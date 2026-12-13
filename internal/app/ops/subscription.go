package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// SubscriptionBackend defines the persistence and refresh operations needed by subscription/feed ops.
type SubscriptionBackend interface {
	CreateTx(ctx context.Context, tx *sql.Tx, in subscription.CreateInput) (subscription.Subscription, error)
	Get(ctx context.Context, id string) (subscription.Subscription, error)
	List(ctx context.Context) ([]subscription.Subscription, error)
	UpdateTx(ctx context.Context, tx *sql.Tx, id string, in subscription.UpdateInput) (subscription.Subscription, error)
	DeleteTx(ctx context.Context, tx *sql.Tx, id string) error
	GetEntry(ctx context.Context, entryID string) (subscription.FeedEntry, error)
	MarkEntriesReadTx(ctx context.Context, tx *sql.Tx, ids []string, subscriptionID string, read bool) (int, error)
	AddEntryToLibraryVisibleTx(ctx context.Context, tx *sql.Tx, entryID string, adder subscription.PaperAdder, includePrivate, includeTrash bool) (paperID string, alreadyInLibrary bool, err error)
}

// SubscriptionDeps holds dependencies for subscription.* and feed.* operations.
type SubscriptionDeps struct {
	Subscriptions SubscriptionBackend
	Jobs          JobBackend
	PaperAdder    subscription.PaperAdder
	DB            *store.DB
	Receipts      op.ReceiptStore
	Bus           *event.Bus
	ShortWait     time.Duration
}

// SubscriptionListIn is the input for subscription.list.
type SubscriptionListIn struct{}

// SubscriptionListOut is the output for subscription.list.
type SubscriptionListOut struct {
	Items []subscription.Subscription `json:"items"`
}

// SubscriptionGetIn is the input for subscription.get.
type SubscriptionGetIn struct {
	ID string `json:"id" jsonschema:"Subscription ID"`
}

// SubscriptionCreateIn is the input for subscription.create.
type SubscriptionCreateIn struct {
	op.WriteMeta
	ID              string   `json:"id,omitzero" jsonschema:"Optional caller-provided UUID"`
	Name            string   `json:"name" jsonschema:"Display name for the subscription"`
	Kind            string   `json:"kind" jsonschema:"Subscription kind: query or rss"`
	Query           string   `json:"query,omitzero" jsonschema:"Discovery query (when kind is query)"`
	Sources         []string `json:"sources,omitzero" jsonschema:"Discovery source IDs"`
	FeedURL         string   `json:"feedUrl,omitzero" jsonschema:"RSS or Atom feed URL (when kind is rss)"`
	Enabled         *bool    `json:"enabled,omitzero" jsonschema:"Whether scheduled refresh is enabled (default true)"`
	IntervalMinutes int      `json:"intervalMinutes,omitzero" jsonschema:"Refresh interval in minutes (default 1440)"`
}

// SubscriptionUpdateIn is the input for subscription.update.
type SubscriptionUpdateIn struct {
	op.WriteMeta
	ID              string                  `json:"id" jsonschema:"Subscription ID"`
	Name            op.PatchField[string]   `json:"name,omitzero" jsonschema:"Updated name"`
	Query           op.PatchField[string]   `json:"query,omitzero" jsonschema:"Updated discovery query"`
	Sources         op.PatchField[[]string] `json:"sources,omitzero" jsonschema:"Updated discovery sources"`
	FeedURL         op.PatchField[string]   `json:"feedUrl,omitzero" jsonschema:"Updated RSS/Atom feed URL"`
	Enabled         op.PatchField[bool]     `json:"enabled,omitzero" jsonschema:"Enable or pause scheduled refresh"`
	IntervalMinutes op.PatchField[int]      `json:"intervalMinutes,omitzero" jsonschema:"Updated refresh interval in minutes"`
}

// SubscriptionDeleteIn is the input for subscription.delete.
type SubscriptionDeleteIn struct {
	op.WriteMeta
	ID string `json:"id" jsonschema:"Subscription ID"`
}

// SubscriptionDeleteOut is the output for subscription.delete.
type SubscriptionDeleteOut struct {
	Deleted bool              `json:"deleted"`
	ID      string            `json:"id"`
	DryRun  bool              `json:"dryRun,omitzero"`
	Changes []op.DryRunChange `json:"changes,omitzero"`
}

// SubscriptionWriteOut wraps a subscription write result or dry-run preview.
type SubscriptionWriteOut struct {
	Subscription *subscription.Subscription `json:"subscription,omitzero"`
	DryRun       bool                       `json:"dryRun,omitzero"`
	Changes      []op.DryRunChange          `json:"changes,omitzero"`
}

// SubscriptionRefreshIn is the input for subscription.refresh.
type SubscriptionRefreshIn struct {
	RequestID       string `json:"requestId,omitzero" jsonschema:"Optional caller request correlation ID"`
	ID              string `json:"id,omitzero" jsonschema:"Specific subscription ID (omit to refresh all)"`
	IncludeDisabled bool   `json:"includeDisabled,omitzero" jsonschema:"Also refresh disabled subscriptions when refreshing all"`
}

// GetRequestID implements requestIDProvider for op.Registry.
func (in SubscriptionRefreshIn) GetRequestID() string { return in.RequestID }

// SetRequestID implements requestIDSetter for op.Registry.
func (in *SubscriptionRefreshIn) SetRequestID(id string) { in.RequestID = id }

// SubscriptionRefreshOut is the output for subscription.refresh.
type SubscriptionRefreshOut struct {
	JobID     string                        `json:"jobId,omitzero"`
	Summaries []subscription.RefreshSummary `json:"summaries"`
}

// FeedListIn is the input for feed.list.
type FeedListIn struct {
	SubscriptionID string    `json:"subscriptionId,omitzero" jsonschema:"Filter entries by subscription ID"`
	UnreadOnly     bool      `json:"unreadOnly,omitzero" jsonschema:"Only return unread feed entries"`
	Page           op.Page   `json:"page,omitzero" jsonschema:"Pagination controls"`
	Budget         op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// FeedListOut is the output for feed.list.
type FeedListOut struct {
	Data       []subscription.FeedEntry `json:"data"`
	NextCursor string                   `json:"nextCursor,omitzero"`
	Warnings   []errs.Warning           `json:"warnings,omitzero"`
}

// FeedUpdateIn is the input for feed.update (mark feed entries read or unread).
type FeedUpdateIn struct {
	IdempotentMeta
	IDs            []string `json:"ids,omitzero" jsonschema:"Feed entry IDs to mark read or unread"`
	SubscriptionID string   `json:"subscriptionId,omitzero" jsonschema:"Optional subscription ID to mark all entries when ids is omitted"`
	Read           bool     `json:"read" jsonschema:"True to mark as read, false to mark as unread"`
}

// FeedUpdateOut is the output for feed.update.
type FeedUpdateOut struct {
	Updated int  `json:"updated"`
	Read    bool `json:"read"`
}

// FeedAddIn is the input for feed.add (import one feed entry into the library).
type FeedAddIn struct {
	op.WriteMeta
	EntryID string `json:"entryId" jsonschema:"Feed entry ID to import as a library paper"`
}

// FeedAddOut is the output for feed.add.
type FeedAddOut struct {
	EntryID          string            `json:"entryId"`
	PaperID          string            `json:"paperId,omitzero"`
	AlreadyInLibrary bool              `json:"alreadyInLibrary,omitzero"`
	DryRun           bool              `json:"dryRun,omitzero"`
	Changes          []op.DryRunChange `json:"changes,omitzero"`
}

// RegisterSubscription registers subscription.* and feed.* operations on r.
func RegisterSubscription(r *op.Registry, deps SubscriptionDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "subscription.list",
		Description:    "List configured saved-query and RSS/Atom feed subscriptions.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_subscriptions",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, _ SubscriptionListIn) (SubscriptionListOut, error) {
		if deps.Subscriptions == nil {
			return SubscriptionListOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
		}
		items, err := deps.Subscriptions.List(ctx)
		if err != nil {
			return SubscriptionListOut{}, mapSubscriptionErr(err)
		}
		if items == nil {
			items = []subscription.Subscription{}
		}
		return SubscriptionListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "subscription.get",
		Description:    "Get one subscription by ID with unread entry count.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_subscription",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, in SubscriptionGetIn) (subscription.Subscription, error) {
		if deps.Subscriptions == nil {
			return subscription.Subscription{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
		}
		if strings.TrimSpace(in.ID) == "" {
			return subscription.Subscription{}, errs.New(errs.CodeInvalidArgument, "id is required")
		}
		sub, err := deps.Subscriptions.Get(ctx, in.ID)
		if err != nil {
			return subscription.Subscription{}, mapSubscriptionErr(err)
		}
		return sub, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "subscription.create",
		Description:    "Create a saved-query or RSS/Atom feed subscription.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "create_subscription",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in SubscriptionCreateIn) (SubscriptionWriteOut, error) {
		return handleSubscriptionCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "subscription.update",
		Description:    "Update subscription settings such as name, query, feedUrl, enabled, or refresh interval.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "update_subscription",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in SubscriptionUpdateIn) (SubscriptionWriteOut, error) {
		return handleSubscriptionUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "subscription.delete",
		Description:    "Delete a subscription and its cached feed entries.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "delete_subscription",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in SubscriptionDeleteIn) (SubscriptionDeleteOut, error) {
		return handleSubscriptionDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	if err := op.Register(r, op.Spec{
		Name:           "subscription.refresh",
		Description:    "Fetch latest items for one or all subscriptions.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "refresh_subscription",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in SubscriptionRefreshIn) (op.AsyncOutcome[SubscriptionRefreshOut], error) {
		return handleSubscriptionRefresh(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "feed.list",
		Description:    "List feed entries from subscriptions with keyset cursor pagination.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_feed",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in FeedListIn) (FeedListOut, error) {
		return handleFeedList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "feed.update",
		Description:    "Mark feed entries or a subscription feed as read or unread.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "update_feed",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in FeedUpdateIn) (FeedUpdateOut, error) {
		return handleFeedUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "feed.add",
		Description:    "Import a feed entry into the library as a paper.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "add_feed_entry",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in FeedAddIn) (FeedAddOut, error) {
		return handleFeedAdd(ctx, deps, caller, in)
	})
}

// publishSubscriptionsChanged tells open desktop windows that subscriptions or their feed entries
// changed (for example from the CLI). The Subscriptions page reloads on job-domain events.
func publishSubscriptionsChanged(deps SubscriptionDeps, replayed bool) {
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainJob)
	}
}

func handleSubscriptionCreate(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in SubscriptionCreateIn) (SubscriptionWriteOut, error) {
	if deps.Subscriptions == nil {
		return SubscriptionWriteOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return SubscriptionWriteOut{}, err
	}
	kind := subscription.Kind(strings.TrimSpace(in.Kind))
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "name is required")
	}
	if kind != subscription.KindQuery && kind != subscription.KindRSS {
		return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported subscription kind %q", in.Kind))
	}
	if kind == subscription.KindQuery && strings.TrimSpace(in.Query) == "" {
		return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "query is required for query subscriptions")
	}
	if kind == subscription.KindRSS && strings.TrimSpace(in.FeedURL) == "" {
		return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "feedUrl is required for rss subscriptions")
	}
	if err := validateSubscriptionSources(in.Sources); err != nil {
		return SubscriptionWriteOut{}, err
	}

	if in.DryRun {
		return SubscriptionWriteOut{
			DryRun: true,
			Changes: []op.DryRunChange{{
				Kind:   "create",
				Target: name,
				Detail: fmt.Sprintf("create %s subscription", kind),
			}},
		}, nil
	}

	subID := strings.TrimSpace(in.ID)
	if subID == "" {
		uid, err := uuid.NewV7()
		if err != nil {
			return SubscriptionWriteOut{}, errs.Wrap(errs.CodeInternal, "generate subscription id", err)
		}
		subID = uid.String()
	}

	inputHash, err := hashOpInput(struct {
		Name            string
		Kind            string
		Query           string
		Sources         []string
		FeedURL         string
		Enabled         *bool
		IntervalMinutes int
	}{name, string(kind), in.Query, in.Sources, in.FeedURL, in.Enabled, in.IntervalMinutes})
	if err != nil {
		return SubscriptionWriteOut{}, err
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "subscription.create", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (subscription.Subscription, error) {
			created, err := deps.Subscriptions.CreateTx(ctx, tx, subscription.CreateInput{
				ID:              subID,
				Name:            name,
				Kind:            kind,
				Query:           in.Query,
				Sources:         in.Sources,
				FeedURL:         in.FeedURL,
				Enabled:         in.Enabled,
				IntervalMinutes: in.IntervalMinutes,
			})
			if err != nil {
				return subscription.Subscription{}, mapSubscriptionErr(err)
			}
			return created, nil
		},
		func(_ context.Context, saved subscription.Subscription, replayed bool) (SubscriptionWriteOut, error) {
			publishSubscriptionsChanged(deps, replayed)
			copySaved := saved
			return SubscriptionWriteOut{Subscription: &copySaved}, nil
		},
	)
}

func handleSubscriptionUpdate(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in SubscriptionUpdateIn) (SubscriptionWriteOut, error) {
	if deps.Subscriptions == nil {
		return SubscriptionWriteOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return SubscriptionWriteOut{}, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}

	var upd subscription.UpdateInput
	upd.ExpectedRevision = in.ExpectedRevision
	if in.Name.Set {
		if in.Name.Clear {
			return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "name cannot be null")
		}
		v := in.Name.Value
		upd.Name = &v
	}
	if in.Query.Set {
		v := ""
		if !in.Query.Clear {
			v = in.Query.Value
		}
		upd.Query = &v
	}
	if in.Sources.Set {
		var v []string
		if !in.Sources.Clear {
			if err := validateSubscriptionSources(in.Sources.Value); err != nil {
				return SubscriptionWriteOut{}, err
			}
			v = in.Sources.Value
		}
		upd.Sources = &v
	}
	if in.FeedURL.Set {
		v := ""
		if !in.FeedURL.Clear {
			v = in.FeedURL.Value
		}
		upd.FeedURL = &v
	}
	if in.Enabled.Set {
		if in.Enabled.Clear {
			return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "enabled cannot be null")
		}
		v := in.Enabled.Value
		upd.Enabled = &v
	}
	if in.IntervalMinutes.Set {
		if in.IntervalMinutes.Clear {
			return SubscriptionWriteOut{}, errs.New(errs.CodeInvalidArgument, "intervalMinutes cannot be null")
		}
		v := in.IntervalMinutes.Value
		upd.IntervalMinutes = &v
	}

	if in.DryRun {
		cur, err := deps.Subscriptions.Get(ctx, id)
		if err != nil {
			return SubscriptionWriteOut{}, mapSubscriptionErr(err)
		}
		if err := op.CheckRevision(in.ExpectedRevision, cur.Revision); err != nil {
			return SubscriptionWriteOut{}, err
		}
		return SubscriptionWriteOut{
			Subscription: &cur,
			DryRun:       true,
			Changes: []op.DryRunChange{{
				Kind:   "update",
				Target: id,
				Detail: "update subscription settings",
			}},
		}, nil
	}

	inputHash, err := hashOpInput(in)
	if err != nil {
		return SubscriptionWriteOut{}, err
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "subscription.update", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (subscription.Subscription, error) {
			saved, err := deps.Subscriptions.UpdateTx(ctx, tx, id, upd)
			if err != nil {
				return subscription.Subscription{}, mapSubscriptionErr(err)
			}
			return saved, nil
		},
		func(_ context.Context, saved subscription.Subscription, replayed bool) (SubscriptionWriteOut, error) {
			publishSubscriptionsChanged(deps, replayed)
			copySaved := saved
			return SubscriptionWriteOut{Subscription: &copySaved}, nil
		},
	)
}

func handleSubscriptionDelete(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in SubscriptionDeleteIn) (SubscriptionDeleteOut, error) {
	if deps.Subscriptions == nil {
		return SubscriptionDeleteOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return SubscriptionDeleteOut{}, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return SubscriptionDeleteOut{}, errs.New(errs.CodeInvalidArgument, "id is required")
	}

	if in.DryRun {
		cur, err := deps.Subscriptions.Get(ctx, id)
		if err != nil {
			return SubscriptionDeleteOut{}, mapSubscriptionErr(err)
		}
		return SubscriptionDeleteOut{
			Deleted: false,
			ID:      cur.ID,
			DryRun:  true,
			Changes: []op.DryRunChange{{
				Kind:   "delete",
				Target: cur.ID,
				Detail: fmt.Sprintf("delete subscription %q", cur.Name),
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct{ ID string }{id})
	if err != nil {
		return SubscriptionDeleteOut{}, err
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "subscription.delete", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (string, error) {
			if err := deps.Subscriptions.DeleteTx(ctx, tx, id); err != nil {
				return "", mapSubscriptionErr(err)
			}
			return id, nil
		},
		func(_ context.Context, deletedID string, replayed bool) (SubscriptionDeleteOut, error) {
			publishSubscriptionsChanged(deps, replayed)
			return SubscriptionDeleteOut{Deleted: true, ID: deletedID}, nil
		},
	)
}

func handleSubscriptionRefresh(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in SubscriptionRefreshIn) (op.AsyncOutcome[SubscriptionRefreshOut], error) {
	if deps.Subscriptions == nil {
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if deps.Jobs == nil || deps.DB == nil || deps.DB.Writer() == nil {
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, errs.New(errs.CodeUnavailable, "job backend or database is not configured")
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, errs.New(errs.CodeInvalidArgument, "requestId is required")
	}
	id := strings.TrimSpace(in.ID)
	if id != "" {
		if _, err := deps.Subscriptions.Get(ctx, id); err != nil {
			return op.AsyncOutcome[SubscriptionRefreshOut]{}, mapSubscriptionErr(err)
		}
	}

	payload, err := json.Marshal(map[string]any{
		"id":              id,
		"includeDisabled": in.IncludeDisabled,
	})
	if err != nil {
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, errs.Wrap(errs.CodeInternal, "encode refresh job payload", err)
	}
	inputHash, err := hashOpInput(struct {
		ID              string
		IncludeDisabled bool
	}{id, in.IncludeDisabled})
	if err != nil {
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, err
	}
	dedupeKey := sched.DedupeKey("subscription_refresh", "req", reqID)

	var replayed bool
	job, err := op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "subscription.refresh", op.WriteMeta{RequestID: reqID}),
		inputHash,
		func(tx *sql.Tx) (model.Job, error) {
			j, err := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
				Kind:      "subscription_refresh",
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
		return op.AsyncOutcome[SubscriptionRefreshOut]{}, err
	}
	if !replayed {
		emitDomainEvent(deps.Bus, event.DomainJob, job.ID)
	}

	return awaitJobShort(ctx, deps.Jobs, deps.Bus, deps.ShortWait, reqID, job, func(doneJob model.Job) (SubscriptionRefreshOut, error) {
		switch doneJob.Status {
		case model.JobFailed:
			return SubscriptionRefreshOut{}, errs.New(errs.CodeInternal, doneJob.Error)
		case model.JobCanceled:
			return SubscriptionRefreshOut{}, errs.New(errs.CodeCanceled, "subscription refresh job canceled")
		case model.JobSkipped:
			code := errs.CodeUnavailable
			if strings.Contains(strings.ToLower(doneJob.Error), "outbound") || strings.Contains(strings.ToLower(doneJob.Error), "privacy") || strings.Contains(strings.ToLower(doneJob.Error), "offline") {
				code = errs.CodePolicyDenied
			}
			return SubscriptionRefreshOut{}, errs.New(code, "subscription refresh job skipped: "+doneJob.Error)
		}
		summaries := make([]subscription.RefreshSummary, 0)
		if id != "" {
			if sub, gErr := deps.Subscriptions.Get(ctx, id); gErr == nil {
				summaries = append(summaries, subscription.RefreshSummary{
					SubscriptionID: sub.ID,
					Error:          sub.LastError,
				})
			}
		} else if subs, lErr := deps.Subscriptions.List(ctx); lErr == nil {
			for _, sub := range subs {
				if !in.IncludeDisabled && !sub.Enabled {
					continue
				}
				summaries = append(summaries, subscription.RefreshSummary{
					SubscriptionID: sub.ID,
					Error:          sub.LastError,
				})
			}
		}
		return SubscriptionRefreshOut{
			JobID:     doneJob.ID,
			Summaries: summaries,
		}, nil
	})
}

func handleFeedList(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in FeedListIn) (FeedListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return FeedListOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return FeedListOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return FeedListOut{}, err
	}

	subID := strings.TrimSpace(in.SubscriptionID)
	fp, err := hashOpInput(struct {
		SubscriptionID string
		UnreadOnly     bool
	}{subID, in.UnreadOnly})
	if err != nil {
		return FeedListOut{}, err
	}

	var curFetched int64
	var curID string
	hasCursor := false
	if in.Page.Cursor != "" {
		cur, err := op.DecodeCursor(in.Page.Cursor, "feed.list", fp, "fetchedDesc")
		if err != nil {
			return FeedListOut{}, err
		}
		if len(cur.Values) != 2 {
			return FeedListOut{}, errs.New(errs.CodeInvalidArgument, "invalid feed cursor")
		}
		f, ok := asInt64(cur.Values[0])
		idVal, ok2 := cur.Values[1].(string)
		if !ok || !ok2 {
			return FeedListOut{}, errs.New(errs.CodeInvalidArgument, "invalid feed cursor payload")
		}
		curFetched, curID = f, idVal
		hasCursor = true
	}

	items, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) ([]subscription.FeedEntry, error) {
		var where []string
		var args []any
		if subID != "" {
			where = append(where, `fe.subscription_id = ?`)
			args = append(args, subID)
		}
		if in.UnreadOnly {
			where = append(where, `fe.read_at IS NULL`)
		}
		if hasCursor {
			where = append(where, `(fe.fetched_at < ? OR (fe.fetched_at = ? AND fe.id < ?))`)
			args = append(args, curFetched, curFetched, curID)
		}

		q := `
			SELECT fe.id, fe.subscription_id, fe.external_id, fe.title, fe.abstract,
			       fe.authors, fe.year, fe.published_at, fe.venue, fe.doi, fe.arxiv_id,
			       fe.url, fe.pdf_url, fe.source, fe.read_at,
			       CASE
			         WHEN p.id IS NULL THEN ''
			         WHEN ? = 0 AND p.deleted_at IS NOT NULL THEN ''
			         WHEN ? = 0 AND p.private = 1 THEN ''
			         ELSE p.id
			       END AS visible_paper_id,
			       fe.fetched_at
			FROM feed_entries fe
			LEFT JOIN papers p ON p.id = fe.paper_id`
		trashFlag, privFlag := 0, 0
		if caller.CanSeeTrash() {
			trashFlag = 1
		}
		if caller.CanSeePrivate() {
			privFlag = 1
		}
		fullArgs := append([]any{trashFlag, privFlag}, args...)
		if len(where) > 0 {
			q += ` WHERE ` + strings.Join(where, ` AND `)
		}
		q += ` ORDER BY fe.fetched_at DESC, fe.id DESC LIMIT ?`
		fullArgs = append(fullArgs, limit+1)

		rows, err := tx.QueryContext(ctx, q, fullArgs...)
		if err != nil {
			return nil, fmt.Errorf("list feed entries: %w", err)
		}
		defer rows.Close()

		var out []subscription.FeedEntry
		for rows.Next() {
			var e subscription.FeedEntry
			var authorsJSON string
			var year, pubAt, readAt sql.NullInt64
			if err := rows.Scan(
				&e.ID, &e.SubscriptionID, &e.ExternalID, &e.Title, &e.Abstract,
				&authorsJSON, &year, &pubAt, &e.Venue, &e.DOI, &e.ArXivID,
				&e.URL, &e.PDFURL, &e.Source, &readAt, &e.PaperID, &e.FetchedAt,
			); err != nil {
				return nil, fmt.Errorf("scan feed entry: %w", err)
			}
			if year.Valid {
				y := int(year.Int64)
				e.Year = &y
			}
			if pubAt.Valid {
				v := pubAt.Int64
				e.PublishedAt = &v
			}
			if readAt.Valid {
				v := readAt.Int64
				e.ReadAt = &v
			}
			_ = json.Unmarshal([]byte(authorsJSON), &e.Authors)
			if e.Authors == nil {
				e.Authors = []string{}
			}
			out = append(out, e)
		}
		return out, rows.Err()
	})
	if err != nil {
		return FeedListOut{}, err
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}

	encodeFeedCursor := func(prefix []subscription.FeedEntry) (string, error) {
		if len(prefix) == 0 {
			return "", nil
		}
		last := prefix[len(prefix)-1]
		return op.EncodeCursor(op.Cursor{
			Op:          "feed.list",
			Fingerprint: fp,
			Sort:        "fetchedDesc",
			Values:      []any{last.FetchedAt, last.ID},
		})
	}

	var packed []subscription.FeedEntry
	var truncated bool
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(items, in.Budget.MaxBytes, func(prefix []subscription.FeedEntry, trunc bool) (any, error) {
			var nc string
			if hasMore || (trunc && len(prefix) < len(items)) {
				var cErr error
				nc, cErr = encodeFeedCursor(prefix)
				if cErr != nil {
					return nil, cErr
				}
			}
			return FeedListOut{
				Data:       prefix,
				NextCursor: nc,
				Warnings:   appendTruncated(nil, trunc),
			}, nil
		})
		if err != nil {
			return FeedListOut{}, err
		}
		if truncated && len(packed) < len(items) {
			hasMore = true
		}
	} else {
		packed = items
	}
	if packed == nil {
		packed = []subscription.FeedEntry{}
	}

	var nextCursor string
	if hasMore && len(packed) > 0 {
		nextCursor, err = encodeFeedCursor(packed)
		if err != nil {
			return FeedListOut{}, err
		}
	}

	return FeedListOut{
		Data:       packed,
		NextCursor: nextCursor,
		Warnings:   appendTruncated(nil, truncated),
	}, nil
}

func handleFeedUpdate(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in FeedUpdateIn) (FeedUpdateOut, error) {
	if deps.Subscriptions == nil {
		return FeedUpdateOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return FeedUpdateOut{}, err
	}
	if len(in.IDs) == 0 && strings.TrimSpace(in.SubscriptionID) == "" {
		return FeedUpdateOut{}, errs.New(errs.CodeInvalidArgument, "either ids or subscriptionId is required")
	}
	inputHash, err := hashOpInput(struct {
		IDs            []string
		SubscriptionID string
		Read           bool
	}{in.IDs, strings.TrimSpace(in.SubscriptionID), in.Read})
	if err != nil {
		return FeedUpdateOut{}, err
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newIdempotentReceiptKey(caller, "feed.update", in.IdempotentMeta),
		inputHash,
		func(tx *sql.Tx) (int, error) {
			n, err := deps.Subscriptions.MarkEntriesReadTx(ctx, tx, in.IDs, strings.TrimSpace(in.SubscriptionID), in.Read)
			if err != nil {
				return 0, mapSubscriptionErr(err)
			}
			return n, nil
		},
		func(_ context.Context, n int, replayed bool) (FeedUpdateOut, error) {
			publishSubscriptionsChanged(deps, replayed)
			return FeedUpdateOut{Updated: n, Read: in.Read}, nil
		},
	)
}

func handleFeedAdd(ctx context.Context, deps SubscriptionDeps, caller op.Caller, in FeedAddIn) (FeedAddOut, error) {
	if deps.Subscriptions == nil {
		return FeedAddOut{}, errs.New(errs.CodeUnavailable, "subscription service is not configured")
	}
	if deps.PaperAdder == nil {
		return FeedAddOut{}, errs.New(errs.CodeUnavailable, "feed paper adder is not configured")
	}
	if err := requireTxDB(deps.DB); err != nil {
		return FeedAddOut{}, err
	}
	entryID := strings.TrimSpace(in.EntryID)
	if entryID == "" {
		return FeedAddOut{}, errs.New(errs.CodeInvalidArgument, "entryId is required")
	}

	if in.DryRun {
		entry, err := deps.Subscriptions.GetEntry(ctx, entryID)
		if err != nil {
			return FeedAddOut{}, mapSubscriptionErr(err)
		}
		paperID := entry.PaperID
		already := paperID != ""
		if paperID != "" && !isPaperVisibleToCaller(ctx, deps.DB.Reader(), paperID, caller) {
			paperID = ""
			already = false
		}
		return FeedAddOut{
			EntryID:          entry.ID,
			PaperID:          paperID,
			AlreadyInLibrary: already,
			DryRun:           true,
			Changes: []op.DryRunChange{{
				Kind:   "create",
				Target: entry.ID,
				Detail: fmt.Sprintf("import feed entry %q into library", entry.Title),
			}},
		}, nil
	}

	inputHash, err := hashOpInput(struct{ EntryID string }{entryID})
	if err != nil {
		return FeedAddOut{}, err
	}

	type addRef struct {
		EntryID          string `json:"entryId"`
		PaperID          string `json:"paperId"`
		AlreadyInLibrary bool   `json:"alreadyInLibrary,omitzero"`
	}

	return op.RunIdempotentProjected(
		ctx,
		deps.DB,
		receiptStoreFor(deps.DB, deps.Receipts),
		op.DefaultReceiptTTL,
		nil,
		newReceiptKey(caller, "feed.add", in.WriteMeta),
		inputHash,
		func(tx *sql.Tx) (addRef, error) {
			paperID, already, err := deps.Subscriptions.AddEntryToLibraryVisibleTx(ctx, tx, entryID, deps.PaperAdder, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return addRef{}, mapSubscriptionErr(err)
			}
			return addRef{
				EntryID:          entryID,
				PaperID:          paperID,
				AlreadyInLibrary: already,
			}, nil
		},
		func(ctx context.Context, ref addRef, replayed bool) (FeedAddOut, error) {
			paperID := ref.PaperID
			already := ref.AlreadyInLibrary
			if paperID != "" && !isPaperVisibleToCaller(ctx, deps.DB.Reader(), paperID, caller) {
				paperID = ""
				already = false
			}
			if !replayed && !already && paperID != "" {
				emitDomainEvent(deps.Bus, event.DomainPaper, paperID)
			}
			return FeedAddOut{
				EntryID:          ref.EntryID,
				PaperID:          paperID,
				AlreadyInLibrary: already,
			}, nil
		},
	)
}

func validateSubscriptionSources(sources []string) error {
	for _, raw := range sources {
		if !discover.IsValidSource(raw) {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown discover source %q", raw))
		}
		if strings.EqualFold(strings.TrimSpace(raw), model.DiscoverSourceAlphaXiv) {
			return errs.New(errs.CodeInvalidArgument, "alphaXiv uses account quota on every search and cannot be used for subscriptions")
		}
	}
	return nil
}

func mapSubscriptionErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, subscription.ErrNotFound), errors.Is(err, subscription.ErrEntryNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, subscription.ErrInvalidInput):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, subscription.ErrRevisionConflict):
		return errs.Wrap(errs.CodeRevisionConflict, err.Error(), err)
	case errors.Is(err, subscription.ErrOutboundDenied):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}
