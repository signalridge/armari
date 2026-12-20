package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

// TxEnqueueRequest describes a background job inserted inside an active SQLite
// transaction.
type TxEnqueueRequest struct {
	Kind      string
	PaperID   string
	Payload   []byte
	DedupeKey string
	Priority  int
}

// JobEnqueuer inserts background jobs inside the caller's active SQLite write
// transaction (E-05/A-06). Wire implements this interface against R1d River and
// existing pipeline paths without exposing scheduler internals to ops.
type JobEnqueuer interface {
	EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, paperID string) (model.Job, bool, error)
	EnqueueRematchRefsTx(ctx context.Context, tx *sql.Tx) (model.Job, error)
	ClearPaperCancelTx(ctx context.Context, tx *sql.Tx, paperID string) error
	EnqueueTx(ctx context.Context, tx *sql.Tx, req TxEnqueueRequest) (model.Job, error)
}

// TxEnqueuer is an alias for JobEnqueuer.
type TxEnqueuer = JobEnqueuer

// PrivacyChecker checks outbound network/privacy policy gates (M-A-08).
type PrivacyChecker interface {
	Check(meta privacy.RequestMeta, targetURL *url.URL) error
}

// HostShell integrates with local OS shell actions for attachment.reveal and attachment.open.
type HostShell interface {
	RevealFile(ctx context.Context, absPath string) error
	OpenExternal(ctx context.Context, absPath string) error
}

// ClipboardReader reads plain text from the host OS clipboard for import.clipboard.
type ClipboardReader interface {
	ReadText(ctx context.Context) (string, error)
}

// ClipboardContent carries optional text and/or local file paths from the host clipboard.
type ClipboardContent struct {
	Text  string
	Files []string
}

// ClipboardFilesReader is an optional extension of ClipboardReader that can return
// both clipboard text and file paths/URLs (e.g. Finder copy of PDF/BibTeX files).
type ClipboardFilesReader interface {
	ClipboardReader
	ReadClipboard(ctx context.Context) (ClipboardContent, error)
}

// LibraryBindingLookup resolves a library selector (canonical ID, name, or UUID)
// against device.db for strict caller library-binding enforcement.
type LibraryBindingLookup interface {
	GetLibrary(ctx context.Context, idOrName string) (device.LibraryBinding, error)
}

// CommonDeps bundles cross-cutting runtime dependencies shared by operation groups.
type CommonDeps struct {
	DB               *store.DB
	DataDir          string
	LibraryDir       string
	LibraryDirFn     func(context.Context) string
	BoundLibraryID   string
	LibraryLookup    LibraryBindingLookup
	Queue            TxEnqueuer
	Events           *event.Bus
	Privacy          PrivacyChecker
	Receipts         op.ReceiptStore
	DeleteVectors    func(chunkIDs []int64)
	Now              func() time.Time
	txRunnerOverride op.TxRunner
}

func (c CommonDeps) dataDir() string {
	return strings.TrimSpace(c.DataDir)
}

// enforceCallerLibraryBinding verifies that caller.LibraryID and any optional
// explicitLibraryID resolve to this registry's bound library (matching the
// device library ID isolation rules across all transports).
func (c CommonDeps) enforceCallerLibraryBinding(ctx context.Context, caller op.Caller, explicitLibraryID string) (string, error) {
	bound := strings.TrimSpace(c.BoundLibraryID)
	callerRaw := strings.TrimSpace(caller.LibraryID)
	explicitRaw := strings.TrimSpace(explicitLibraryID)

	if callerRaw == "" && caller.IsRemote() {
		return "", errs.New(errs.CodeUnauthenticated, "missing bound library for remote caller").WithCommitState(errs.CommitNotCommitted)
	}

	resolveSelector := func(raw string, missingCode errs.Code) (string, error) {
		if raw == "" {
			return "", nil
		}
		if c.LibraryLookup == nil {
			return raw, nil
		}
		lb, err := c.LibraryLookup.GetLibrary(ctx, raw)
		if err != nil {
			if errors.Is(err, device.ErrNotFound) {
				return "", errs.New(missingCode, fmt.Sprintf("library %q not found", raw)).WithCommitState(errs.CommitNotCommitted)
			}
			return "", mapDeviceErr(err)
		}
		return lb.ID, nil
	}

	callerCanonical := callerRaw
	if callerRaw != "" {
		if c.LibraryLookup != nil {
			lb, err := c.LibraryLookup.GetLibrary(ctx, callerRaw)
			if err == nil {
				callerCanonical = lb.ID
			} else if !errors.Is(err, device.ErrNotFound) {
				return "", mapDeviceErr(err)
			} else if bound != "" && callerRaw != bound {
				return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("caller library %q does not match active library", callerRaw)).WithCommitState(errs.CommitNotCommitted)
			} else if explicitRaw == "" && bound == "" {
				return "", errs.New(errs.CodeNotFound, fmt.Sprintf("library %q not found", callerRaw)).WithCommitState(errs.CommitNotCommitted)
			}
		}
	}

	if bound != "" && callerCanonical != "" && callerCanonical != bound {
		return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("caller library %q does not match active library", callerRaw)).WithCommitState(errs.CommitNotCommitted)
	}

	if explicitRaw != "" {
		explicitCanonical, err := resolveSelector(explicitRaw, errs.CodeNotFound)
		if err != nil {
			return "", err
		}
		if bound != "" && explicitCanonical != bound {
			return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match active library", explicitRaw)).WithCommitState(errs.CommitNotCommitted)
		}
		if callerCanonical != "" && explicitCanonical != callerCanonical {
			return "", errs.New(errs.CodePolicyDenied, fmt.Sprintf("libraryId %q does not match caller library", explicitRaw)).WithCommitState(errs.CommitNotCommitted)
		}
		return explicitCanonical, nil
	}

	if bound != "" {
		return bound, nil
	}
	return callerCanonical, nil
}

func (c CommonDeps) deleteVectors(paperSeqs []int64) {
	if c.DeleteVectors != nil && len(paperSeqs) > 0 {
		c.DeleteVectors(paperSeqs)
	}
}

func collectPaperSeqsWhereTx(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM papers WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		seqs = append(seqs, seq)
	}
	return seqs, rows.Err()
}

func (c CommonDeps) libraryDir(ctx context.Context) string {
	if c.LibraryDirFn != nil {
		if dir := strings.TrimSpace(c.LibraryDirFn(ctx)); dir != "" {
			return dir
		}
	}
	return strings.TrimSpace(c.LibraryDir)
}

func (c CommonDeps) nowFunc() func() time.Time {
	if c.Now != nil {
		return c.Now
	}
	return time.Now
}

func (c CommonDeps) nowMilli() int64 {
	return c.nowFunc()().UTC().UnixMilli()
}

func (c CommonDeps) txRunner() (op.TxRunner, error) {
	if c.txRunnerOverride != nil {
		if c.txRunnerOverride.Writer() == nil {
			return nil, errs.New(errs.CodeUnavailable, "library write database is not configured")
		}
		return c.txRunnerOverride, nil
	}
	if c.DB == nil {
		return nil, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	if c.DB.Writer() == nil {
		return nil, errs.New(errs.CodeUnavailable, "library write database is not configured")
	}
	return c.DB, nil
}

func (c CommonDeps) receiptStore(runner op.TxRunner) op.ReceiptStore {
	if c.Receipts != nil {
		return c.Receipts
	}
	return op.NewSQLiteReceiptStore(runner)
}

func (c CommonDeps) storeDB() *store.DB {
	return c.DB
}

func (c CommonDeps) enqueueTx(ctx context.Context, tx *sql.Tx, req TxEnqueueRequest) (model.Job, bool, error) {
	if c.Queue == nil {
		return model.Job{}, false, errs.New(errs.CodeUnavailable, fmt.Sprintf("background job queue is unavailable for %s", req.Kind))
	}
	job, err := c.Queue.EnqueueTx(ctx, tx, req)
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return model.Job{}, false, coded
		}
		return model.Job{}, false, errs.Wrap(errs.CodeInternal, fmt.Sprintf("enqueue %s job", req.Kind), err)
	}
	return job, true, nil
}

func (c CommonDeps) enqueueEmbedTx(ctx context.Context, tx *sql.Tx, paperID string) (model.Job, bool, error) {
	if c.Queue == nil {
		return model.Job{}, false, errs.New(errs.CodeUnavailable, fmt.Sprintf("background job queue is unavailable for %s", model.JobEmbed))
	}
	job, enqueued, err := c.Queue.EnqueueEmbedTx(ctx, tx, paperID)
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return model.Job{}, false, coded
		}
		return model.Job{}, false, errs.Wrap(errs.CodeInternal, "enqueue embed job", err)
	}
	return job, enqueued, nil
}

func (c CommonDeps) enqueueRematchRefsTxJob(ctx context.Context, tx *sql.Tx) (model.Job, error) {
	if c.Queue == nil {
		return model.Job{}, errs.New(errs.CodeUnavailable, fmt.Sprintf("background job queue is unavailable for %s", model.JobRematchRefs))
	}
	job, err := c.Queue.EnqueueRematchRefsTx(ctx, tx)
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return model.Job{}, coded
		}
		return model.Job{}, errs.Wrap(errs.CodeInternal, "enqueue rematch_refs job", err)
	}
	return job, nil
}

func (c CommonDeps) enqueueRematchRefsTx(ctx context.Context, tx *sql.Tx) error {
	_, err := c.enqueueRematchRefsTxJob(ctx, tx)
	return err
}

func (c CommonDeps) clearPaperCancelTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	if c.Queue == nil {
		return nil
	}
	err := c.Queue.ClearPaperCancelTx(ctx, tx, paperID)
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return coded
		}
		return errs.Wrap(errs.CodeInternal, "clear paper cancel marker", err)
	}
	return nil
}

func (c CommonDeps) checkPrivacy(meta privacy.RequestMeta, target *url.URL) error {
	if c.Privacy == nil {
		return nil
	}
	if err := c.Privacy.Check(meta, target); err != nil {
		return errs.New(errs.CodePolicyDenied, err.Error())
	}
	return nil
}

func (c CommonDeps) publishPaper(ids ...string) {
	if c.Events != nil {
		c.Events.Publish(event.DomainPaper, ids...)
	}
}

// publishPaperHint publishes an ID-less paper event that stays public. A paper
// that just turned private (or a public paper that was purged) classifies as
// private afterwards, so its own event never reaches remote viewers; this hint
// lets them refresh. It reveals only what their next refresh shows anyway.
// Call it only for such transitions: a hint for an ordinary private edit would
// leak that edit.
func (c CommonDeps) publishPaperHint() {
	if c.Events != nil {
		c.Events.Publish(event.DomainPaper)
	}
}

func (c CommonDeps) publishJob(ids ...string) {
	if c.Events != nil {
		c.Events.Publish(event.DomainJob, ids...)
	}
}

func (c CommonDeps) flushPendingDeletes(ctx context.Context) error {
	libDir := c.libraryDir(ctx)
	if libDir == "" {
		return nil
	}
	sdb := c.storeDB()
	if sdb == nil {
		return nil
	}
	return files.FlushPendingDeletes(ctx, sdb, libDir)
}

// WriteOpts carries idempotency, dry-run, and plan verification metadata for
// write operations that do not carry expectedRevision.
type WriteOpts struct {
	RequestID string `json:"requestId,omitzero" jsonschema:"Idempotency key scoped to principal and operation"`
	DryRun    bool   `json:"dryRun,omitzero" jsonschema:"Validate and preview without persisting changes"`
	PlanToken string `json:"planToken,omitzero" jsonschema:"Plan fingerprint returned by dryRun to verify target state before committing"`
}

func (w WriteOpts) GetRequestID() string    { return w.RequestID }
func (w *WriteOpts) SetRequestID(id string) { w.RequestID = id }
func (w WriteOpts) IsDryRun() bool          { return w.DryRun }

// callerOrigin derives a durable provenance label from the authenticated caller.
func callerOrigin(caller op.Caller) string {
	principal := strings.TrimSpace(caller.Principal)
	clientID := strings.TrimSpace(caller.ClientID)
	switch caller.Transport {
	case op.TransportMCPStdio, op.TransportMCPHTTP:
		if principal != "" {
			return "mcp:" + principal
		}
		if clientID != "" {
			return "mcp:" + clientID
		}
		return "mcp"
	case op.TransportHTTP:
		if principal != "" {
			return "http:" + principal
		}
		return "http"
	case op.TransportCLI:
		if principal != "" && principal != "local" {
			return "cli:" + principal
		}
		return "user"
	default:
		return "user"
	}
}

// computePlanToken builds a deterministic JCS-canonicalized SHA-256 fingerprint
// binding a dry-run preview's targets, revisions, and parameters.
func computePlanToken(opName string, plan any) (string, error) {
	h, err := op.CanonicalHash(struct {
		Op   string `json:"op"`
		Plan any    `json:"plan"`
	}{Op: opName, Plan: plan})
	if err != nil {
		return "", errs.Wrap(errs.CodeInternal, "compute plan token", err)
	}
	return h, nil
}

// verifyPlanToken verifies a caller-supplied planToken against the current
// transactional plan snapshot, returning errs.CodePlanChanged on mismatch.
func verifyPlanToken(opName, provided string, plan any) error {
	return verifyPlanTokenMode(opName, provided, plan, false)
}

// verifyPlanTokenMode behaves like verifyPlanToken and, when required is true,
// rejects empty tokens so filter/all scoped commits must submit a dry-run token.
func verifyPlanTokenMode(opName, provided string, plan any, required bool) error {
	provided = strings.TrimSpace(provided)
	if provided == "" {
		if required {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("planToken is required for %s (run with dryRun first)", opName)).
				WithCommitState(errs.CommitNotCommitted)
		}
		return nil
	}
	actual, err := computePlanToken(opName, plan)
	if err != nil {
		return err
	}
	if actual != provided {
		return errs.New(errs.CodePlanChanged, "planned targets or parameters changed since dryRun").
			WithCommitState(errs.CommitNotCommitted)
	}
	return nil
}

func isExplicitIDsScope(s op.Scope) bool {
	return len(s.IDs) > 0 && !s.All && s.Collection == nil && strings.TrimSpace(s.Filter) == ""
}

// runProjectedWrite executes a transactional idempotent mutation and projects
// both fresh commits and replays under caller permissions.
func runProjectedWrite[Ref, Out any](
	ctx context.Context,
	common CommonDeps,
	caller op.Caller,
	opName string,
	requestID string,
	hashInput any,
	mutate func(tx *sql.Tx) (Ref, error),
	project func(ctx context.Context, ref Ref, replayed bool) (Out, error),
) (Out, error) {
	var zero Out
	runner, err := common.txRunner()
	if err != nil {
		return zero, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	inputHash, err := op.CanonicalHash(hashInput)
	if err != nil {
		return zero, errs.Wrap(errs.CodeInternal, "hash request input", err).WithCommitState(errs.CommitNotCommitted)
	}
	key := op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    opName,
		Principal: caller.Principal,
		RequestID: strings.TrimSpace(requestID),
	}
	return op.RunIdempotentProjected(
		ctx,
		runner,
		common.receiptStore(runner),
		op.DefaultReceiptTTL,
		common.nowFunc(),
		key,
		inputHash,
		mutate,
		project,
	)
}

// mapDomainError translates domain sentinel errors into structured errs.Error
// values while preserving already-typed errs.Error instances.
func mapDomainError(err error) error {
	if err == nil {
		return nil
	}
	var coded *errs.Error
	if errors.As(err, &coded) {
		return coded
	}
	var qe *query.SyntaxError
	if errors.As(err, &qe) {
		return errs.New(errs.CodeInvalidArgument, err.Error())
	}
	var mce *library.MergeConflictError
	if errors.As(err, &mce) {
		return errs.New(errs.CodeConflict, mce.Error()).WithDetails(map[string]any{
			"conflicts": mce.Conflicts,
		})
	}
	switch {
	case errors.Is(err, library.ErrRevisionConflict):
		return errs.New(errs.CodeRevisionConflict, err.Error())
	case errors.Is(err, library.ErrNotFound), errors.Is(err, files.ErrNotFound):
		return errs.New(errs.CodeNotFound, err.Error())
	case errors.Is(err, library.ErrAlreadyExists), errors.Is(err, library.ErrDuplicateCitationKey):
		return errs.New(errs.CodeAlreadyExists, err.Error())
	case errors.Is(err, library.ErrCollectionCycle), errors.Is(err, library.ErrSmartFilterCycle):
		return errs.New(errs.CodeConflict, err.Error())
	case errors.Is(err, library.ErrInvalidInput),
		errors.Is(err, files.ErrInvalidPaperID),
		errors.Is(err, files.ErrInvalidAttachment),
		errors.Is(err, files.ErrNotPDF):
		return errs.New(errs.CodeInvalidArgument, err.Error())
	default:
		return errs.Wrap(errs.CodeInternal, "library operation failed", err)
	}
}

type paperScopeSQL struct {
	cteSQL     string
	joinSQL    string
	whereParts []string
	args       []any
	forceEmpty bool
	kind       op.ScopeKind
}

func compilePaperScope(scope op.Scope, requireNonEmpty, allowPrivate, allowTrash, onlyDeleted bool) (paperScopeSQL, error) {
	return compilePaperScopeWithExtraQueries(scope, nil, requireNonEmpty, allowPrivate, allowTrash, onlyDeleted)
}

func compilePaperScopeWithExtraQueries(scope op.Scope, extraQueries []string, requireNonEmpty, allowPrivate, allowTrash, onlyDeleted bool) (paperScopeSQL, error) {
	kind, err := scope.Validate(requireNonEmpty)
	if err != nil {
		return paperScopeSQL{}, err
	}
	out := paperScopeSQL{
		kind:       kind,
		forceEmpty: kind == op.ScopeEmpty,
	}
	if onlyDeleted {
		out.whereParts = append(out.whereParts, `papers.deleted_at IS NOT NULL`)
	} else if !allowTrash {
		out.whereParts = append(out.whereParts, `papers.deleted_at IS NULL`)
	}
	if !allowPrivate {
		out.whereParts = append(out.whereParts, `papers.private = 0`)
	}

	var combinedQueryAST query.Expr
	appendQueryStr := func(qStr string) error {
		if strings.TrimSpace(qStr) == "" {
			return nil
		}
		ast, err := query.Parse(qStr)
		if err != nil {
			return errs.New(errs.CodeInvalidArgument, err.Error())
		}
		if ast == nil {
			return nil
		}
		if combinedQueryAST == nil {
			combinedQueryAST = ast
		} else {
			combinedQueryAST = query.AndExpr{Pos: ast.SpanPos(), Left: combinedQueryAST, Right: ast}
		}
		return nil
	}

	switch kind {
	case op.ScopeAll, op.ScopeEmpty:
	case op.ScopeIDs:
		if len(scope.IDs) > 500 {
			rawIDs, err := json.Marshal(scope.IDs)
			if err != nil {
				return paperScopeSQL{}, errs.Wrap(errs.CodeInternal, "encode scope ids", err)
			}
			out.whereParts = append(out.whereParts, `papers.id IN (SELECT value FROM json_each(?))`)
			out.args = append(out.args, string(rawIDs))
		} else {
			ph, idArgs := library.InPlaceholders(scope.IDs)
			out.whereParts = append(out.whereParts, `papers.id IN (`+ph+`)`)
			out.args = append(out.args, idArgs...)
		}
	case op.ScopeCollection:
		if scope.Recursive {
			out.cteSQL = `WITH RECURSIVE subcols(id) AS (SELECT id FROM collections WHERE id = ? UNION ALL SELECT c.id FROM collections c JOIN subcols s ON c.parent_id = s.id) `
			out.args = append(out.args, scope.Collection.ID)
			out.whereParts = append(out.whereParts, `papers.id IN (SELECT cp.paper_id FROM collection_papers cp WHERE cp.collection_id IN (SELECT id FROM subcols))`)
		} else {
			out.whereParts = append(out.whereParts, `papers.id IN (SELECT cp.paper_id FROM collection_papers cp WHERE cp.collection_id = ?)`)
			out.args = append(out.args, scope.Collection.ID)
		}
	case op.ScopeFilter:
		if err := appendQueryStr(scope.Filter); err != nil {
			return paperScopeSQL{}, err
		}
	}

	if kind != op.ScopeEmpty {
		for _, eq := range extraQueries {
			if err := appendQueryStr(eq); err != nil {
				return paperScopeSQL{}, err
			}
		}
	}

	if combinedQueryAST != nil {
		filter, text, err := query.Split(combinedQueryAST)
		if err != nil {
			return paperScopeSQL{}, errs.New(errs.CodeInvalidArgument, err.Error())
		}
		if !filter.Empty() {
			filterSQL, filterArgs, err := query.CompileFilter(filter)
			if err != nil {
				return paperScopeSQL{}, errs.New(errs.CodeInvalidArgument, err.Error())
			}
			if filterSQL != "" {
				out.whereParts = append(out.whereParts, "("+filterSQL+")")
				out.args = append(out.args, filterArgs...)
			}
		}
		if !text.Empty() {
			ftsExpr := query.ToFTSExpr(text.Expr)
			matchStr, matchErr := ftsindex.TryMatchExpr(ftsExpr)
			if matchErr == nil {
				if matchStr != "" {
					out.joinSQL = `JOIN paper_fts ON paper_fts.rowid = papers.seq`
					out.whereParts = append(out.whereParts, `paper_fts MATCH ?`)
					out.args = append(out.args, matchStr)
				} else {
					out.forceEmpty = true
				}
			} else {
				ftsSQL, ftsArgs, err := ftsindex.CompileSQL(ftsExpr, "paper_fts", "papers.seq")
				if err != nil {
					return paperScopeSQL{}, errs.New(errs.CodeInvalidArgument, err.Error())
				}
				if ftsSQL == "" {
					out.forceEmpty = true
				} else {
					out.whereParts = append(out.whereParts, "("+ftsSQL+")")
					out.args = append(out.args, ftsArgs...)
				}
			}
		}
	}
	return out, nil
}

func resolveVisibleScopePaperIDsTx(
	ctx context.Context,
	q rowQueryer,
	scope op.Scope,
	requireNonEmpty bool,
	allowPrivate bool,
	allowTrash bool,
	onlyDeleted bool,
) ([]string, error) {
	compiled, err := compilePaperScope(scope, requireNonEmpty, allowPrivate, allowTrash, onlyDeleted)
	if err != nil {
		return nil, err
	}
	if compiled.forceEmpty {
		return []string{}, nil
	}
	querySQL := compiled.cteSQL + `SELECT papers.id FROM papers ` + compiled.joinSQL +
		` WHERE ` + strings.Join(compiled.whereParts, " AND ") +
		` ORDER BY papers.added_at ASC, papers.seq ASC`
	rows, err := q.QueryContext(ctx, querySQL, compiled.args...)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "resolve paper scope", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan scoped paper id", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate scoped paper ids", err)
	}
	return ids, nil
}

func ensureVisiblePaperID(ctx context.Context, q rowQueryer, paperID string, allowPrivate, allowTrash bool) error {
	if strings.TrimSpace(paperID) == "" {
		return errs.New(errs.CodeInvalidArgument, "paperId is required")
	}
	_, err := resolveVisiblePaperSelector(ctx, q, op.SelectorID, paperID, allowPrivate, allowTrash)
	return err
}

func resolveVisiblePaperSelectorInput(ctx context.Context, q rowQueryer, sel op.Selector, allowPrivate, allowTrash bool) (string, error) {
	kind, val, err := sel.Validate()
	if err != nil {
		return "", err
	}
	return resolveVisiblePaperSelector(ctx, q, kind, val, allowPrivate, allowTrash)
}

func loadVisibleAttachmentInTx(ctx context.Context, q rowQueryer, attID string, allowPrivate, allowTrash bool) (model.Attachment, error) {
	if strings.TrimSpace(attID) == "" {
		return model.Attachment{}, errs.New(errs.CodeInvalidArgument, "attachmentId is required")
	}
	var (
		a         model.Attachment
		pageCount sql.NullInt64
		hasText   sql.NullInt64
		private   int
		deletedAt sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT a.id, a.paper_id, a.role, a.link_mode, a.path, a.content_type, a.sha256,
		       a.size, a.mtime, a.page_count, a.has_text_layer, a.state, a.added_at,
		       p.private, p.deleted_at
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.id = ?
	`, attID).Scan(
		&a.ID, &a.PaperID, &a.Role, &a.LinkMode, &a.Path, &a.ContentType,
		&a.SHA256, &a.Size, &a.MTime, &pageCount, &hasText, &a.State, &a.AddedAt,
		&private, &deletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Attachment{}, errs.New(errs.CodeNotFound, "attachment not found")
	}
	if err != nil {
		return model.Attachment{}, errs.Wrap(errs.CodeInternal, "load attachment", err)
	}
	if (private != 0 && !allowPrivate) || (deletedAt.Valid && !allowTrash) {
		return model.Attachment{}, errs.New(errs.CodeNotFound, "attachment not found")
	}
	if pageCount.Valid {
		pc := int(pageCount.Int64)
		a.PageCount = &pc
	}
	if hasText.Valid {
		ht := hasText.Int64 != 0
		a.HasTextLayer = &ht
	}
	return a, nil
}

func buildAnnotationOpenURL(attachmentID, sha256 string, pageIndex int, rects []model.Rect, quote string) string {
	if strings.TrimSpace(attachmentID) == "" {
		return ""
	}
	q := url.Values{}
	q.Set("attachment_id", attachmentID)
	q.Set("page", strconv.Itoa(pageIndex))
	if sha256 != "" {
		q.Set("sha256", sha256)
	}
	if len(rects) > 0 {
		if raw, err := json.Marshal(rects); err == nil {
			q.Set("rects", string(raw))
		}
	}
	if qt := truncateRunes(strings.TrimSpace(quote), 240); qt != "" {
		q.Set("quote", qt)
	}
	return "armari://open?" + q.Encode()
}

func checkLocalFileReadAllowed(caller op.Caller) error {
	if caller.IsRemote() || !caller.Host.ReadLocalFiles {
		return errs.New(errs.CodePolicyDenied, "reading local filesystem paths is not permitted for this caller")
	}
	return nil
}

// effectiveImportAllowlist returns (dirs, true) when caller is restricted to an
// allowlist of local import directories (empty dirs means deny all), or
// (nil, false) when caller has unrestricted local import access.
func effectiveImportAllowlist(caller op.Caller, allowedDirs []string) ([]string, bool) {
	if caller.Transport == op.TransportDesktop {
		return nil, false
	}
	if caller.IsLocalMCP() {
		// Local MCP callers are bound to the library's device.db policy; the
		// registry-level allowlist never widens it (fail closed when empty).
		return append([]string(nil), caller.MCPImportDirs...), true
	}
	if len(allowedDirs) == 0 && caller.Transport == op.TransportCLI {
		return nil, false
	}
	return append([]string(nil), allowedDirs...), true
}

func authorizeResolvedPathAgainstDirs(resolved string, allowedDirs []string) error {
	if len(allowedDirs) == 0 {
		return errs.New(errs.CodePolicyDenied, "local import directory allowlist is empty; path access denied")
	}
	for _, dir := range allowedDirs {
		dirAbs, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		dirResolved, err := filepath.EvalSymlinks(dirAbs)
		if err != nil {
			dirResolved = dirAbs
		}
		// Defence in depth: an allowed directory (or a symlink retargeted later)
		// that resolves to the filesystem root never authorizes anything.
		if filepath.Dir(dirResolved) == dirResolved {
			continue
		}
		rel, err := filepath.Rel(dirResolved, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return errs.New(errs.CodePolicyDenied, fmt.Sprintf("path %q is outside allowed import directories", resolved))
}

// resolveRegularPathWithinAllowedDirs validates that rawPath resolves (after
// symlink resolution) to a regular file under one of allowedDirs.
func resolveRegularPathWithinAllowedDirs(rawPath string, allowedDirs []string) (string, error) {
	cleanInput := strings.TrimSpace(rawPath)
	if cleanInput == "" {
		return "", errs.New(errs.CodeInvalidArgument, "path is required")
	}
	absPath, err := filepath.Abs(cleanInput)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid path %q: %v", rawPath, err))
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.New(errs.CodeNotFound, fmt.Sprintf("file %q not found", rawPath))
		}
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve path %q: %v", rawPath, err))
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat path %q: %v", rawPath, err))
	}
	if !info.Mode().IsRegular() {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("path %q is not a regular file", rawPath))
	}
	if err := authorizeResolvedPathAgainstDirs(resolved, allowedDirs); err != nil {
		return "", err
	}
	return resolved, nil
}

// authorizeResolvedImportTarget enforces the import directory policy: local MCP
// callers use the library's per-library allowlist (caller.MCPImportDirs); MCP and HTTP
// callers deny by default when allowedDirs is empty; non-Desktop callers with a
// configured allowlist must stay under one of its resolved roots.
func authorizeResolvedImportTarget(caller op.Caller, resolved string, allowedDirs []string) error {
	effective, restricted := effectiveImportAllowlist(caller, allowedDirs)
	if !restricted {
		return nil
	}
	return authorizeResolvedPathAgainstDirs(resolved, effective)
}

// resolveLocalImportPath validates and symlink-resolves rawPath against regular
// file status and AllowedImportDirs restrictions (M-A-08, M-R-10).
func resolveLocalImportPath(caller op.Caller, rawPath string, allowedDirs []string) (string, error) {
	if err := checkLocalFileReadAllowed(caller); err != nil {
		return "", err
	}
	cleanInput := strings.TrimSpace(rawPath)
	if cleanInput == "" {
		return "", errs.New(errs.CodeInvalidArgument, "path is required")
	}
	absPath, err := filepath.Abs(cleanInput)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid path %q: %v", rawPath, err))
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.New(errs.CodeNotFound, fmt.Sprintf("file %q not found", rawPath))
		}
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve path %q: %v", rawPath, err))
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat path %q: %v", rawPath, err))
	}
	if !info.Mode().IsRegular() {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("path %q is not a regular file", rawPath))
	}
	if err := authorizeResolvedImportTarget(caller, resolved, allowedDirs); err != nil {
		return "", err
	}
	return resolved, nil
}

// resolveLocalImportDir validates and authorizes a directory root before walking
// its entries so symlinked or unauthorized directories cannot be traversed.
func resolveLocalImportDir(caller op.Caller, rawDir string, allowedDirs []string) (string, error) {
	if err := checkLocalFileReadAllowed(caller); err != nil {
		return "", err
	}
	cleanInput := strings.TrimSpace(rawDir)
	if cleanInput == "" {
		return "", errs.New(errs.CodeInvalidArgument, "directory path is required")
	}
	absDir, err := filepath.Abs(cleanInput)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid path %q: %v", rawDir, err))
	}
	resolved, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.New(errs.CodeNotFound, fmt.Sprintf("directory %q not found", rawDir))
		}
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve directory %q: %v", rawDir, err))
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat directory %q: %v", rawDir, err))
	}
	if !info.IsDir() {
		return "", errs.New(errs.CodeInvalidArgument, fmt.Sprintf("path %q is not a directory", rawDir))
	}
	if err := authorizeResolvedImportTarget(caller, resolved, allowedDirs); err != nil {
		return "", err
	}
	return resolved, nil
}
