package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
)

// FileRefView represents an attachment file reference in operation responses.
// Path is populated only when Caller.CanExposePaths() is true (M-A-08, M-R-10).
type FileRefView struct {
	AttachmentID string `json:"attachmentId"`
	Path         string `json:"path,omitzero"`
	SHA256       string `json:"sha256,omitzero"`
	LinkMode     string `json:"linkMode,omitzero"`
	State        string `json:"state,omitzero"`
	Size         int64  `json:"size,omitzero"`
	PageCount    *int   `json:"pageCount,omitzero"`
}

// LocatorView represents a PDF location in operation responses (1-based page per spec.md §5.6, M-I-22).
type LocatorView struct {
	AttachmentID string       `json:"attachmentId"`
	SHA256       string       `json:"sha256,omitzero"`
	Page         int          `json:"page"`
	PageLabel    string       `json:"pageLabel,omitzero"`
	Rects        []model.Rect `json:"rects,omitzero"`
	Quote        string       `json:"quote,omitzero"`
}

func receiptStoreFor(txDB *store.DB, override op.ReceiptStore) op.ReceiptStore {
	if override != nil {
		return override
	}
	if txDB != nil {
		return op.NewSQLiteReceiptStore(txDB)
	}
	return nil
}

type memReceiptStore struct {
	mu sync.Mutex
	m  map[op.ReceiptKey]op.Receipt
}

func newMemReceiptStore() *memReceiptStore {
	return &memReceiptStore{m: make(map[op.ReceiptKey]op.Receipt)}
}

func (s *memReceiptStore) lookup(key op.ReceiptKey, nowMs int64) (*op.Receipt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[key]
	if !ok || r.ExpiresAt <= nowMs {
		if ok {
			delete(s.m, key)
		}
		return nil, false
	}
	return &r, true
}

func (s *memReceiptStore) save(r op.Receipt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[r.Key] = r
}

// keyedLocks serializes work per receipt key and drops unused entries.
type keyedLocks struct {
	mu sync.Mutex
	m  map[op.ReceiptKey]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

var externalOpLocks = keyedLocks{m: make(map[op.ReceiptKey]*keyedLock)}

// lock acquires key's lock and returns the function that releases it.
func (l *keyedLocks) lock(key op.ReceiptKey) func() {
	l.mu.Lock()
	k := l.m[key]
	if k == nil {
		k = &keyedLock{}
		l.m[key] = k
	}
	k.refs++
	l.mu.Unlock()
	k.mu.Lock()
	return func() {
		k.mu.Unlock()
		l.mu.Lock()
		k.refs--
		if k.refs == 0 {
			delete(l.m, key)
		}
		l.mu.Unlock()
	}
}

func runExternalIdempotent[Out any](
	ctx context.Context,
	txDB *store.DB,
	override op.ReceiptStore,
	mem *memReceiptStore,
	key op.ReceiptKey,
	inputHash string,
	fn func() (Out, Out, error),
) (Out, bool, error) {
	var zero Out
	if key.RequestID == "" {
		res, _, err := fn()
		return res, false, err
	}

	// Lookup, side effect and save are separate steps, so concurrent calls with
	// the same requestId must run one after another to execute fn only once.
	defer externalOpLocks.lock(key)()

	nowMs := time.Now().UnixMilli()
	store := receiptStoreFor(txDB, override)
	if store != nil && txDB != nil {
		var existing *op.Receipt
		err := txDB.WithTx(ctx, func(tx *sql.Tx) error {
			r, err := store.LookupTx(ctx, tx, key)
			if err != nil {
				return err
			}
			existing = r
			return nil
		})
		if err != nil {
			return zero, false, err
		}
		if existing != nil && existing.ExpiresAt > nowMs {
			if existing.InputHash != inputHash {
				return zero, false, errs.New(errs.CodeRequestIDConflict, "requestId already used with different input").
					WithRequestID(key.RequestID).
					WithCommitState(errs.CommitNotCommitted)
			}
			var replayed Out
			if err := op.Unmarshal(existing.ResultJSON, &replayed); err != nil {
				return zero, false, errs.Wrap(errs.CodeInternal, "decode idempotency receipt", err)
			}
			return replayed, true, nil
		}
	} else if mem != nil {
		if existing, ok := mem.lookup(key, nowMs); ok {
			if existing.InputHash != inputHash {
				return zero, false, errs.New(errs.CodeRequestIDConflict, "requestId already used with different input").
					WithRequestID(key.RequestID).
					WithCommitState(errs.CommitNotCommitted)
			}
			var replayed Out
			if err := op.Unmarshal(existing.ResultJSON, &replayed); err != nil {
				return zero, false, errs.Wrap(errs.CodeInternal, "decode idempotency receipt", err)
			}
			return replayed, true, nil
		}
	}

	res, receiptVal, err := fn()
	if err != nil {
		return zero, false, err
	}

	raw, merr := op.Marshal(receiptVal)
	if merr != nil {
		return zero, false, errs.Wrap(errs.CodeInternal, "encode idempotency receipt", merr)
	}
	rec := op.Receipt{
		Key:        key,
		InputHash:  inputHash,
		ResultJSON: raw,
		CreatedAt:  nowMs,
		ExpiresAt:  nowMs + op.DefaultReceiptTTL.Milliseconds(),
	}
	if store != nil && txDB != nil {
		if err := txDB.WithTx(ctx, func(tx *sql.Tx) error {
			return store.SaveTx(ctx, tx, rec)
		}); err != nil {
			return zero, false, errs.Wrap(errs.CodeInternal, "save idempotency receipt", err).
				WithCommitState(errs.CommitCommitted)
		}
	} else if mem != nil {
		mem.save(rec)
	}
	return res, false, nil
}

func sanitizeFileRefView(ref *model.FileRef, caller op.Caller) *FileRefView {
	if ref == nil {
		return nil
	}
	out := &FileRefView{
		AttachmentID: ref.AttachmentID,
		SHA256:       ref.SHA256,
		LinkMode:     ref.LinkMode,
		State:        ref.State,
		Size:         ref.Size,
		PageCount:    ref.PageCount,
	}
	if caller.CanExposePaths() {
		out.Path = ref.Path
	}
	return out
}

func toLocatorView(loc *model.Locator) *LocatorView {
	if loc == nil {
		return nil
	}
	page := loc.PageIndex + 1
	if page < 1 {
		page = 1
	}
	return &LocatorView{
		AttachmentID: loc.AttachmentID,
		SHA256:       loc.SHA256,
		Page:         page,
		PageLabel:    loc.PageLabel,
		Rects:        loc.Rects,
		Quote:        loc.Quote,
	}
}

func buildOpenURL(caller op.Caller, loc *model.Locator) string {
	if caller.IsRemote() || loc == nil || strings.TrimSpace(loc.AttachmentID) == "" {
		return ""
	}
	q := url.Values{}
	q.Set("attachment_id", loc.AttachmentID)
	q.Set("page", strconv.Itoa(loc.PageIndex))
	if loc.SHA256 != "" {
		q.Set("sha256", loc.SHA256)
	}
	if len(loc.Rects) > 0 {
		if raw, err := json.Marshal(loc.Rects); err == nil {
			q.Set("rects", string(raw))
		}
	}
	if quote := truncateRunes(strings.TrimSpace(loc.Quote), 240); quote != "" {
		q.Set("quote", quote)
	}
	return "armari://open?" + q.Encode()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func emitDomainEvent(bus *event.Bus, domain event.Domain, ids ...string) {
	if bus == nil {
		return
	}
	bus.Publish(domain, ids...)
}

func isPaperVisibleToCaller(ctx context.Context, db *sql.DB, paperID string, caller op.Caller) bool {
	if db == nil || strings.TrimSpace(paperID) == "" {
		return false
	}
	var priv int
	var deleted sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT private, deleted_at FROM papers WHERE id = ?`, paperID).Scan(&priv, &deleted); err != nil {
		return false
	}
	if priv != 0 && !caller.CanSeePrivate() {
		return false
	}
	if deleted.Valid && !caller.CanSeeTrash() {
		return false
	}
	return true
}

func resolveSingleVisiblePaperID(ctx context.Context, db *store.DB, caller op.Caller, sel op.Selector, allowTrash bool) (string, error) {
	if db == nil || db.Reader() == nil {
		return "", errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	kind, val, err := sel.Validate()
	if err != nil {
		return "", err
	}
	return withReadTx(ctx, db.Reader(), func(tx *sql.Tx) (string, error) {
		return resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), allowTrash && caller.CanSeeTrash())
	})
}

// resolveVisibleScopePaperIDs resolves scope into visible paper IDs respecting caller permissions (M-A-08).
// When requireExplicit is true, a zero Scope fails with errs.CodeInvalidArgument (spec.md §11.3).
// Returns (nil, true, nil) when the scope explicitly targets an empty set (e.g. {"ids": []}).
func resolveVisibleScopePaperIDs(
	ctx context.Context,
	db *store.DB,
	caller op.Caller,
	scope op.Scope,
	allowTrash bool,
	requireExplicit bool,
	limit int,
) ([]string, bool, error) {
	return resolveVisibleScopePaperIDsWithQueries(ctx, db, caller, scope, allowTrash, requireExplicit, limit)
}

func resolveVisibleScopePaperIDsWithQueries(
	ctx context.Context,
	db *store.DB,
	caller op.Caller,
	scope op.Scope,
	allowTrash bool,
	requireExplicit bool,
	limit int,
	extraQueries ...string,
) ([]string, bool, error) {
	if db == nil || db.Reader() == nil {
		return nil, false, errs.New(errs.CodeUnavailable, "library database is not configured")
	}
	compiled, err := compilePaperScopeWithExtraQueries(scope, extraQueries, requireExplicit, caller.CanSeePrivate(), allowTrash && caller.CanSeeTrash(), false)
	if err != nil {
		return nil, false, err
	}
	if compiled.forceEmpty {
		return nil, true, nil
	}

	q := compiled.cteSQL + `SELECT papers.id FROM papers ` + compiled.joinSQL
	if len(compiled.whereParts) > 0 {
		q += ` WHERE ` + strings.Join(compiled.whereParts, ` AND `)
	}
	q += ` ORDER BY papers.added_at DESC, papers.id DESC`
	args := append([]any(nil), compiled.args...)
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}

	ids, err := withReadTx(ctx, db.Reader(), func(tx *sql.Tx) ([]string, error) {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("resolve scope papers: %w", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("scan scope paper id: %w", err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate scope paper ids: %w", err)
		}
		return out, nil
	})
	if err != nil {
		return nil, false, err
	}
	return ids, len(ids) == 0, nil
}

func requireTxDB(db *store.DB) error {
	if db == nil || db.Writer() == nil {
		return errs.New(errs.CodeUnavailable, "library write database is not configured")
	}
	return nil
}

func hashOpInput(v any) (string, error) {
	h, err := op.CanonicalHash(v)
	if err != nil {
		return "", errs.Wrap(errs.CodeInternal, "hash operation input", err)
	}
	return h, nil
}

func newReceiptKey(caller op.Caller, opName string, meta op.WriteMeta) op.ReceiptKey {
	return op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    opName,
		Principal: caller.Principal,
		RequestID: meta.RequestID,
	}
}

// IdempotentMeta carries requestId and dryRun for write operations on targets
// without per-row revision optimistic locking.
type IdempotentMeta struct {
	RequestID string `json:"requestId,omitzero" jsonschema:"Idempotency request identifier"`
	DryRun    bool   `json:"dryRun,omitzero" jsonschema:"Preview changes without writing"`
}

// GetRequestID implements requestIDProvider for op.Registry.
func (m IdempotentMeta) GetRequestID() string { return m.RequestID }

// SetRequestID implements requestIDSetter for op.Registry.
func (m *IdempotentMeta) SetRequestID(id string) { m.RequestID = id }

// IsDryRun implements dryRunProvider for op.Registry.
func (m IdempotentMeta) IsDryRun() bool { return m.DryRun }

func newIdempotentReceiptKey(caller op.Caller, opName string, meta IdempotentMeta) op.ReceiptKey {
	return op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    opName,
		Principal: caller.Principal,
		RequestID: meta.RequestID,
	}
}

// deviceReceiptKey builds a receipt key for operations on the device's library
// registry. It leaves out the caller's active library, which library.delete
// itself can change, so a retry still finds its receipt.
func deviceReceiptKey(caller op.Caller, opName string, meta IdempotentMeta) op.ReceiptKey {
	key := newIdempotentReceiptKey(caller, opName, meta)
	key.LibraryID = ""
	return key
}

func decodeOffsetCursor(raw, expectedOp, fp, sortName string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	cur, err := op.DecodeCursor(raw, expectedOp, fp, sortName)
	if err != nil {
		return 0, err
	}
	if len(cur.Values) != 1 {
		return 0, errs.New(errs.CodeInvalidArgument, "invalid offset cursor")
	}
	v, ok := asInt64(cur.Values[0])
	if !ok || v < 0 {
		return 0, errs.New(errs.CodeInvalidArgument, "cursor offset cannot be negative")
	}
	return int(v), nil
}

func encodeOffsetCursor(opName, fp, sortName string, offset int) (string, error) {
	return op.EncodeCursor(op.Cursor{
		Op:          opName,
		Fingerprint: fp,
		Sort:        sortName,
		Values:      []any{offset},
	})
}

func normDOIString(raw string) string {
	v, ok := ident.NormalizeDOI(raw)
	if !ok {
		return ""
	}
	return v
}

func normArXivString(raw string) string {
	id, _, ok := ident.NormalizeArXiv(raw)
	if !ok {
		return ""
	}
	return id
}

// awaitJobShort waits on a real enqueued job ID via event.Bus + polling inside op.WaitShort.
func awaitJobShort[Out any](
	ctx context.Context,
	jobs JobBackend,
	bus *event.Bus,
	shortWait time.Duration,
	requestID string,
	job model.Job,
	onDone func(doneJob model.Job) (Out, error),
) (op.AsyncOutcome[Out], error) {
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	if isTerminalStatus(job.Status) {
		val, err := onDone(job)
		if err != nil {
			return op.AsyncOutcome[Out]{}, err
		}
		return op.AsyncOutcome[Out]{Result: val}, nil
	}

	waitCtx, cancelWait := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancelWait()
		wg.Wait()
	}()

	return op.WaitShort(ctx, shortWait, requestID, func() (string, string, <-chan op.AsyncResult[Out], error) {
		ch := make(chan op.AsyncResult[Out], 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var sub *event.Subscription
			if bus != nil {
				sub = bus.Subscribe(8)
				defer sub.Close()
			}
			ticker := time.NewTicker(15 * time.Millisecond)
			defer ticker.Stop()

			for {
				latest, err := jobs.GetJob(waitCtx, job.ID, false, false)
				if err == nil && isTerminalStatus(latest.Status) {
					val, dErr := onDone(latest)
					ch <- op.AsyncResult[Out]{Value: val, Err: dErr}
					return
				}
				select {
				case <-waitCtx.Done():
					return
				case <-ticker.C:
				case _, ok := <-eventChan(sub):
					if !ok {
						sub = nil
					}
				}
			}
		}()
		return job.ID, job.Status, ch, nil
	})
}
