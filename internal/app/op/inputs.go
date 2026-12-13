package op

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/signalridge/armari/internal/platform/errs"
)

// Pagination limits (M-I-13).
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 200
)

// DefaultShortWait is the short-wait window for long-running operations before
// returning {jobId, status} (M-I-27).
const DefaultShortWait = 2 * time.Second

var hexRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// Selector identifies a single paper using one typed field (M-I-08).
type Selector struct {
	ID          string `json:"id,omitzero" jsonschema:"Paper UUID"`
	DOI         string `json:"doi,omitzero" jsonschema:"Paper DOI"`
	ArXiv       string `json:"arxiv,omitzero" jsonschema:"Paper arXiv identifier"`
	CitationKey string `json:"citationKey,omitzero" jsonschema:"Paper BibTeX citation key"`
	SHA256      string `json:"sha256,omitzero" jsonschema:"Attachment SHA-256 hex digest or prefix (>= 8 hex chars)"`
}

// SelectorKind identifies which field of a Selector is populated.
type SelectorKind string

const (
	SelectorID          SelectorKind = "id"
	SelectorDOI         SelectorKind = "doi"
	SelectorArXiv       SelectorKind = "arxiv"
	SelectorCitationKey SelectorKind = "citationKey"
	SelectorSHA256      SelectorKind = "sha256"
)

// Validate checks that exactly one selector field is set and normalizes its value.
func (s *Selector) Validate() (SelectorKind, string, error) {
	if s == nil {
		return "", "", errs.New(errs.CodeInvalidArgument, "selector is required")
	}
	s.ID = strings.TrimSpace(s.ID)
	s.DOI = strings.TrimSpace(s.DOI)
	s.ArXiv = strings.TrimSpace(s.ArXiv)
	s.CitationKey = strings.TrimSpace(s.CitationKey)
	s.SHA256 = strings.ToLower(strings.TrimSpace(s.SHA256))

	var kind SelectorKind
	var val string
	count := 0
	if s.ID != "" {
		kind, val = SelectorID, s.ID
		count++
	}
	if s.DOI != "" {
		kind, val = SelectorDOI, s.DOI
		count++
	}
	if s.ArXiv != "" {
		kind, val = SelectorArXiv, s.ArXiv
		count++
	}
	if s.CitationKey != "" {
		kind, val = SelectorCitationKey, s.CitationKey
		count++
	}
	if s.SHA256 != "" {
		kind, val = SelectorSHA256, s.SHA256
		count++
	}
	if count == 0 {
		return "", "", errs.New(errs.CodeInvalidArgument, "selector must specify exactly one of id, doi, arxiv, citationKey, or sha256")
	}
	if count > 1 {
		return "", "", errs.New(errs.CodeInvalidArgument, "selector must specify only one field")
	}
	if kind == SelectorSHA256 && !hexRe.MatchString(val) {
		return "", "", errs.New(errs.CodeInvalidArgument, "sha256 selector must be 8 to 64 hexadecimal characters")
	}
	return kind, val, nil
}

// ParseSelectorCLI parses CLI shorthand prefixes (doi:, arxiv:, @key, sha256:, or bare ID)
// into a typed Selector (M-I-08).
func ParseSelectorCLI(raw string) (Selector, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Selector{}, errs.New(errs.CodeInvalidArgument, "empty selector")
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "doi:"):
		s := Selector{DOI: strings.TrimSpace(raw[4:])}
		if _, _, err := s.Validate(); err != nil {
			return Selector{}, err
		}
		return s, nil
	case strings.HasPrefix(lower, "arxiv:"):
		s := Selector{ArXiv: strings.TrimSpace(raw[6:])}
		if _, _, err := s.Validate(); err != nil {
			return Selector{}, err
		}
		return s, nil
	case strings.HasPrefix(lower, "sha256:"):
		s := Selector{SHA256: strings.TrimSpace(raw[7:])}
		if _, _, err := s.Validate(); err != nil {
			return Selector{}, err
		}
		return s, nil
	case strings.HasPrefix(raw, "@"):
		s := Selector{CitationKey: strings.TrimSpace(raw[1:])}
		if _, _, err := s.Validate(); err != nil {
			return Selector{}, err
		}
		return s, nil
	default:
		s := Selector{ID: raw}
		if _, _, err := s.Validate(); err != nil {
			return Selector{}, err
		}
		return s, nil
	}
}

// CollectionScope targets a collection by ID (M-I-10, spec.md §11.3).
type CollectionScope struct {
	ID string `json:"id" jsonschema:"Collection ID"`
}

// Scope selects a set of papers via exactly one mode per spec.md §11.3:
// {"all": true}, {"ids": [...]}, {"collection": {"id": ...}, "recursive": true}, or {"filter": "..."}.
type Scope struct {
	All        bool             `json:"all,omitzero" jsonschema:"Target all visible papers"`
	IDs        []string         `json:"ids,omitzero" jsonschema:"Explicit list of paper IDs ([] means empty set)"`
	Collection *CollectionScope `json:"collection,omitzero" jsonschema:"Collection scope"`
	Recursive  bool             `json:"recursive,omitzero" jsonschema:"Include descendant collections when collection scope is selected"`
	Filter     string           `json:"filter,omitzero" jsonschema:"Library query filter string"`

	present        bool
	explicitNull   bool
	allSet         bool
	idsSet         bool
	idsNull        bool
	collectionSet  bool
	collectionNull bool
	recursiveSet   bool
	filterSet      bool
	filterNull     bool
}

// IsZero reports whether Scope was completely omitted from input.
func (s Scope) IsZero() bool {
	return !s.present && !s.explicitNull && !s.All && s.IDs == nil && s.Collection == nil && !s.Recursive && s.Filter == ""
}

// UnmarshalJSONFrom decodes Scope while preserving key presence and rejecting unknown members.
func (s *Scope) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		*s = Scope{present: true, explicitNull: true}
		return nil
	}
	if dec.PeekKind() != '{' {
		return errs.New(errs.CodeInvalidArgument, "scope must be a JSON object")
	}

	var rawMap map[string]jsontext.Value
	if err := json.UnmarshalDecode(dec, &rawMap); err != nil {
		return err
	}

	out := Scope{present: true}
	for k, v := range rawMap {
		switch k {
		case "all":
			out.allSet = true
			if v.Kind() == 'n' {
				return errs.New(errs.CodeInvalidArgument, "scope.all must not be null")
			}
			if err := json.Unmarshal(v, &out.All); err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "invalid scope.all", err)
			}
		case "ids":
			out.idsSet = true
			if v.Kind() == 'n' {
				out.idsNull = true
				continue
			}
			if err := json.Unmarshal(v, &out.IDs); err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "invalid scope.ids", err)
			}
			if out.IDs == nil {
				out.IDs = []string{}
			}
		case "collection":
			out.collectionSet = true
			if v.Kind() == 'n' {
				out.collectionNull = true
				continue
			}
			var col CollectionScope
			if err := json.Unmarshal(v, &col, unmarshalStrictOpts); err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "invalid scope.collection", err)
			}
			out.Collection = &col
		case "recursive":
			out.recursiveSet = true
			if v.Kind() == 'n' {
				return errs.New(errs.CodeInvalidArgument, "scope.recursive must not be null")
			}
			if err := json.Unmarshal(v, &out.Recursive); err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "invalid scope.recursive", err)
			}
		case "filter":
			out.filterSet = true
			if v.Kind() == 'n' {
				out.filterNull = true
				continue
			}
			if err := json.Unmarshal(v, &out.Filter); err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "invalid scope.filter", err)
			}
		default:
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown scope field %q", k))
		}
	}
	*s = out
	return nil
}

// ScopeKind identifies the resolved mode of a Scope.
type ScopeKind string

const (
	ScopeAll        ScopeKind = "all"
	ScopeIDs        ScopeKind = "ids"
	ScopeEmpty      ScopeKind = "empty"
	ScopeCollection ScopeKind = "collection"
	ScopeFilter     ScopeKind = "filter"
)

// Validate checks Scope semantics (M-I-09, M-I-10, spec.md §11.3).
// If requireExplicit is true (batch writes / exports), an omitted Scope is rejected.
func (s *Scope) Validate(requireExplicit bool) (ScopeKind, error) {
	if s == nil || s.IsZero() {
		if requireExplicit {
			return "", errs.New(errs.CodeInvalidArgument, "explicit scope is required")
		}
		return ScopeAll, nil
	}
	if s.explicitNull {
		return "", errs.New(errs.CodeInvalidArgument, "scope must not be null")
	}
	if s.idsNull {
		return "", errs.New(errs.CodeInvalidArgument, "scope.ids must not be null")
	}
	if s.collectionNull {
		return "", errs.New(errs.CodeInvalidArgument, "scope.collection must not be null")
	}
	if s.filterNull {
		return "", errs.New(errs.CodeInvalidArgument, "scope.filter must not be null")
	}

	hasAll := s.allSet || s.All
	hasIDs := s.idsSet || s.IDs != nil
	hasCol := s.collectionSet || s.Collection != nil
	hasFilter := s.filterSet || strings.TrimSpace(s.Filter) != ""

	count := 0
	for _, b := range []bool{hasAll, hasIDs, hasCol, hasFilter} {
		if b {
			count++
		}
	}
	if count == 0 {
		return "", errs.New(errs.CodeInvalidArgument, "scope must specify one of all, ids, collection, or filter")
	}
	if count > 1 {
		return "", errs.New(errs.CodeInvalidArgument, "scope must specify only one of all, ids, collection, or filter")
	}
	if (s.recursiveSet || s.Recursive) && !hasCol {
		return "", errs.New(errs.CodeInvalidArgument, "scope.recursive is only valid with scope.collection")
	}

	if hasAll {
		if !s.All {
			return "", errs.New(errs.CodeInvalidArgument, "scope.all must be true when selected")
		}
		return ScopeAll, nil
	}
	if hasIDs {
		if len(s.IDs) == 0 {
			return ScopeEmpty, nil
		}
		for _, id := range s.IDs {
			if strings.TrimSpace(id) == "" {
				return "", errs.New(errs.CodeInvalidArgument, "scope.ids must not contain empty IDs")
			}
		}
		return ScopeIDs, nil
	}
	if hasCol {
		if s.Collection == nil || strings.TrimSpace(s.Collection.ID) == "" {
			return "", errs.New(errs.CodeInvalidArgument, "scope.collection.id is required")
		}
		return ScopeCollection, nil
	}
	if strings.TrimSpace(s.Filter) == "" {
		return "", errs.New(errs.CodeInvalidArgument, "scope.filter must not be empty")
	}
	return ScopeFilter, nil
}

// Page configures cursor-based pagination (M-I-13).
type Page struct {
	Limit  int    `json:"limit,omitzero" jsonschema:"Page size (default 50, max 200)"`
	Cursor string `json:"cursor,omitzero" jsonschema:"Opaque keyset pagination cursor"`
}

// Normalize validates Limit against [1, MaxPageLimit], defaulting 0 to DefaultPageLimit.
func (p Page) Normalize() (int, error) {
	if p.Limit == 0 {
		return DefaultPageLimit, nil
	}
	if p.Limit < 0 || p.Limit > MaxPageLimit {
		return 0, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("page.limit %d must be between 1 and %d", p.Limit, MaxPageLimit)).
			WithDetail("maxLimit", MaxPageLimit)
	}
	return p.Limit, nil
}

type preEncodedProvider interface {
	preEncodedJSON() ([]byte, bool)
}

// PageResult is the standard paginated list envelope (M-I-13, M-I-20).
type PageResult[T any] struct {
	Data       []T            `json:"data"`
	NextCursor string         `json:"nextCursor,omitzero"`
	Total      *int           `json:"total,omitzero"`
	Warnings   []errs.Warning `json:"warnings,omitzero"`
	encoded    []byte
}

// WithEncodedBytes attaches pre-serialized JSON bytes (e.g. from PackWithinBudget)
// so op.Registry.Invoke reuses them without double encoding.
func (p PageResult[T]) WithEncodedBytes(raw []byte) PageResult[T] {
	p.encoded = raw
	return p
}

func (p PageResult[T]) preEncodedJSON() ([]byte, bool) {
	if len(p.encoded) == 0 {
		return nil, false
	}
	return p.encoded, true
}

const currentCursorVersion = 1

// Cursor is an unsigned, structured keyset pagination token (M-I-14).
type Cursor struct {
	Version     int    `json:"v"`
	Op          string `json:"op"`
	Fingerprint string `json:"fp"`
	Sort        string `json:"sort"`
	Values      []any  `json:"vals"`
}

// EncodeCursor serializes a keyset Cursor to an opaque URL-safe string.
func EncodeCursor(c Cursor) (string, error) {
	c.Version = currentCursorVersion
	raw, err := Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeCursor decodes raw and validates that it matches expectedOp, expectedFingerprint,
// and expectedSort, returning errs.CodeStaleCursor on query/sort drift (M-I-14).
func DecodeCursor(raw, expectedOp, expectedFingerprint, expectedSort string) (Cursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return Cursor{}, errs.New(errs.CodeInvalidArgument, "invalid cursor encoding")
	}
	var c Cursor
	if err := Unmarshal(decoded, &c); err != nil {
		return Cursor{}, errs.New(errs.CodeInvalidArgument, "invalid cursor payload")
	}
	if c.Version != currentCursorVersion || c.Op != expectedOp {
		return Cursor{}, errs.New(errs.CodeStaleCursor, "cursor version or operation mismatch")
	}
	if c.Fingerprint != expectedFingerprint || c.Sort != expectedSort {
		return Cursor{}, errs.New(errs.CodeStaleCursor, "cursor does not match current query or sort")
	}
	if len(c.Values) == 0 {
		return Cursor{}, errs.New(errs.CodeInvalidArgument, "cursor missing keyset values")
	}
	return c, nil
}

// PatchField represents an RFC 7396 JSON Merge Patch field with three states:
// omitted (Set=false), explicit null (Set=true, Clear=true), or value (Set=true, Clear=false) (M-I-16).
type PatchField[T any] struct {
	Set   bool
	Clear bool
	Value T
}

// PatchValue constructs a PatchField that sets the field to v.
func PatchValue[T any](v T) PatchField[T] {
	return PatchField[T]{Set: true, Value: v}
}

// IsZero reports whether the field was omitted (used by encoding/json/v2 omitzero).
func (p PatchField[T]) IsZero() bool {
	return !p.Set
}

// MarshalJSONTo encodes PatchField for encoding/json/v2.
func (p PatchField[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !p.Set || p.Clear {
		return enc.WriteToken(jsontext.Null)
	}
	return json.MarshalEncode(enc, p.Value, marshalOpts)
}

// UnmarshalJSONFrom decodes PatchField from JSON, distinguishing omitted vs null vs value.
func (p *PatchField[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	p.Set = true
	if dec.PeekKind() == 'n' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		var zero T
		p.Clear = true
		p.Value = zero
		return nil
	}
	var val T
	if err := json.UnmarshalDecode(dec, &val, unmarshalStrictOpts); err != nil {
		return err
	}
	p.Clear = false
	p.Value = val
	return nil
}

// ApplyMergePatch applies an RFC 7396 JSON Merge Patch onto targetJSON while
// preserving raw JSON tokens (including 64-bit integer precision) via jsontext.Value (M-I-16).
func ApplyMergePatch(targetJSON, patchJSON []byte) ([]byte, error) {
	patchVal := jsontext.Value(patchJSON)
	if !patchVal.IsValid() {
		return nil, errs.New(errs.CodeInvalidArgument, "invalid merge patch JSON")
	}
	if patchVal.Kind() != '{' {
		// Non-object patch replaces target outright per RFC 7396.
		if err := patchVal.Compact(); err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, "compact merge patch", err)
		}
		return []byte(patchVal), nil
	}

	var patchMap map[string]jsontext.Value
	if err := json.Unmarshal(patchJSON, &patchMap); err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid merge patch object", err)
	}

	var targetMap map[string]jsontext.Value
	if len(targetJSON) > 0 {
		targetVal := jsontext.Value(targetJSON)
		if !targetVal.IsValid() {
			return nil, errs.New(errs.CodeInvalidArgument, "invalid target JSON")
		}
		if targetVal.Kind() == '{' {
			if err := json.Unmarshal(targetJSON, &targetMap); err != nil {
				return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid target JSON object", err)
			}
		}
	}
	if targetMap == nil {
		targetMap = map[string]jsontext.Value{}
	}

	merged, err := mergePatchRawMaps(targetMap, patchMap)
	if err != nil {
		return nil, err
	}
	return Marshal(merged)
}

func mergePatchRawMaps(target, patch map[string]jsontext.Value) (map[string]jsontext.Value, error) {
	out := make(map[string]jsontext.Value, len(target))
	for k, v := range target {
		out[k] = v
	}
	for k, pv := range patch {
		if pv.Kind() == 'n' {
			delete(out, k)
			continue
		}
		if pv.Kind() == '{' {
			var pm map[string]jsontext.Value
			if err := json.Unmarshal(pv, &pm); err != nil {
				return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid nested merge patch", err)
			}
			var tm map[string]jsontext.Value
			if existing, ok := out[k]; ok && existing.Kind() == '{' {
				_ = json.Unmarshal(existing, &tm)
			}
			if tm == nil {
				tm = map[string]jsontext.Value{}
			}
			mergedChild, err := mergePatchRawMaps(tm, pm)
			if err != nil {
				return nil, err
			}
			encodedChild, err := Marshal(mergedChild)
			if err != nil {
				return nil, err
			}
			out[k] = jsontext.Value(encodedChild)
			continue
		}
		cp := make([]byte, len(pv))
		copy(cp, pv)
		out[k] = jsontext.Value(cp)
	}
	return out, nil
}

// CheckRevision verifies optimistic concurrency expectedRevision against actual (M-I-17).
// When expected is nil (optional on CLI/MCP), it passes.
func CheckRevision(expected *int64, actual int64) error {
	if expected == nil {
		return nil
	}
	if *expected != actual {
		return errs.New(errs.CodeRevisionConflict, "resource was modified concurrently").
			WithCommitState(errs.CommitNotCommitted).
			WithDetails(map[string]any{
				"expectedRevision": *expected,
				"actualRevision":   actual,
			})
	}
	return nil
}

// WriteMeta embeds common write-operation controls (M-I-17, M-I-18, M-I-19).
type WriteMeta struct {
	RequestID        string `json:"requestId,omitzero" jsonschema:"Idempotency request identifier"`
	DryRun           bool   `json:"dryRun,omitzero" jsonschema:"Preview changes without writing"`
	ExpectedRevision *int64 `json:"expectedRevision,omitzero" jsonschema:"Expected resource revision for optimistic locking"`
}

// GetRequestID implements requestIDProvider.
func (m WriteMeta) GetRequestID() string { return m.RequestID }

// SetRequestID implements requestIDSetter.
func (m *WriteMeta) SetRequestID(id string) { m.RequestID = id }

// IsDryRun implements dryRunProvider.
func (m WriteMeta) IsDryRun() bool { return m.DryRun }

// GetExpectedRevision implements expectedRevisionProvider.
func (m WriteMeta) GetExpectedRevision() *int64 { return m.ExpectedRevision }

// DryRunChange describes a single planned mutation returned by a dryRun operation (M-I-19).
type DryRunChange struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Detail string `json:"detail,omitzero"`
}

// Budget restricts serialized response payload size in bytes (M-I-21).
type Budget struct {
	MaxBytes int `json:"maxBytes,omitzero" jsonschema:"Maximum serialized JSON response size in bytes"`
}

// PackWithinBudget packs the longest prefix of items whose assembled response
// fits within maxBytes (measured after Marshal with encoding/json/v2).
// If even a single item (or the empty envelope when items is empty) exceeds
// maxBytes, it returns errs.CodeBudgetTooSmall with Details["minBytes"] (M-I-21).
func PackWithinBudget[T any](items []T, maxBytes int, build func(prefix []T, truncated bool) (any, error)) (packed []T, encoded []byte, truncated bool, err error) {
	if maxBytes <= 0 {
		resp, err := build(items, false)
		if err != nil {
			return nil, nil, false, err
		}
		b, err := Marshal(resp)
		if err != nil {
			return nil, nil, false, err
		}
		return items, b, false, nil
	}

	fullResp, err := build(items, false)
	if err != nil {
		return nil, nil, false, err
	}
	fullBytes, err := Marshal(fullResp)
	if err != nil {
		return nil, nil, false, err
	}
	if len(fullBytes) <= maxBytes {
		return items, fullBytes, false, nil
	}
	if len(items) == 0 {
		return nil, nil, false, errs.New(errs.CodeBudgetTooSmall, "response budget is smaller than empty envelope").
			WithDetails(map[string]any{
				"maxBytes": maxBytes,
				"minBytes": len(fullBytes),
			})
	}

	oneTruncated := len(items) > 1
	oneResp, err := build(items[:1], oneTruncated)
	if err != nil {
		return nil, nil, false, err
	}
	oneBytes, err := Marshal(oneResp)
	if err != nil {
		return nil, nil, false, err
	}
	if len(oneBytes) > maxBytes {
		return nil, nil, false, errs.New(errs.CodeBudgetTooSmall, "response budget is smaller than a single result item").
			WithDetails(map[string]any{
				"maxBytes": maxBytes,
				"minBytes": len(oneBytes),
			})
	}

	lo, hi := 1, len(items)-1
	best := 1
	bestBytes := oneBytes
	for lo <= hi {
		mid := lo + (hi-lo)/2
		candResp, err := build(items[:mid], true)
		if err != nil {
			return nil, nil, false, err
		}
		candBytes, err := Marshal(candResp)
		if err != nil {
			return nil, nil, false, err
		}
		if len(candBytes) <= maxBytes {
			best = mid
			bestBytes = candBytes
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return items[:best], bestBytes, true, nil
}

// JobRef is returned when a long-running operation outlives the short-wait window (M-I-27).
type JobRef struct {
	JobID     string `json:"jobId"`
	Status    string `json:"status"`
	RequestID string `json:"requestId,omitzero"`
}

// AsyncOutcome holds either the completed operation output or a JobRef when
// short-wait timed out (M-I-27).
type AsyncOutcome[T any] struct {
	Accepted bool
	Result   T
	Job      JobRef
}

// WaitShort starts a background operation via start and waits up to shortWait for
// done to emit a result. If shortWait elapses first, it returns Accepted=true
// with JobRef{jobID, status, requestID} without canceling the background work (M-I-27).
func WaitShort[T any](
	ctx context.Context,
	shortWait time.Duration,
	requestID string,
	start func() (jobID string, initialStatus string, done <-chan AsyncResult[T], err error),
) (AsyncOutcome[T], error) {
	if shortWait <= 0 {
		shortWait = DefaultShortWait
	}
	jobID, initialStatus, done, err := start()
	if err != nil {
		return AsyncOutcome[T]{}, err
	}
	timer := time.NewTimer(shortWait)
	defer timer.Stop()

	select {
	case res, ok := <-done:
		if !ok {
			return AsyncOutcome[T]{
				Accepted: true,
				Job: JobRef{
					JobID:     jobID,
					Status:    initialStatus,
					RequestID: requestID,
				},
			}, nil
		}
		if res.Err != nil {
			return AsyncOutcome[T]{}, res.Err
		}
		return AsyncOutcome[T]{
			Accepted: false,
			Result:   res.Value,
		}, nil
	case <-timer.C:
		return AsyncOutcome[T]{
			Accepted: true,
			Job: JobRef{
				JobID:     jobID,
				Status:    initialStatus,
				RequestID: requestID,
			},
		}, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return AsyncOutcome[T]{}, errs.Wrap(errs.CodeCanceled, "caller stopped waiting", ctx.Err())
		}
		return AsyncOutcome[T]{}, errs.Wrap(errs.CodeTimeout, "wait deadline exceeded", ctx.Err())
	}
}

// AsyncResult carries the completion outcome of a short-awaited job.
type AsyncResult[T any] struct {
	Value T
	Err   error
}

// --- Custom JSON Schema derivations matching wire representations ---

func jsonSchemaForPatch(t reflect.Type) (*jsonschema.Schema, bool) {
	if !strings.HasPrefix(t.PkgPath(), "github.com/signalridge/armari/internal/app/op") ||
		!strings.HasPrefix(t.Name(), "PatchField[") {
		return nil, false
	}
	valField, ok := t.FieldByName("Value")
	if !ok {
		return nil, false
	}
	inner, err := deriveSchema(valField.Type)
	if err != nil {
		return &jsonschema.Schema{}, true
	}
	if inner.Type != "" && inner.Type != "null" {
		inner.Types = []string{inner.Type, "null"}
		inner.Type = ""
	}
	return inner, true
}

func falseSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Not: &jsonschema.Schema{}}
}

func jsonSchemaForSelector(t reflect.Type) (*jsonschema.Schema, bool) {
	if t != reflect.TypeFor[Selector]() {
		return nil, false
	}
	branch := func(prop, desc string) *jsonschema.Schema {
		return &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				prop: {Type: "string", Description: desc, MinLength: jsonschema.Ptr(1)},
			},
			Required:             []string{prop},
			AdditionalProperties: falseSchema(),
		}
	}
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			branch("id", "Paper UUID"),
			branch("doi", "Paper DOI"),
			branch("arxiv", "Paper arXiv identifier"),
			branch("citationKey", "Paper BibTeX citation key"),
			branch("sha256", "Attachment SHA-256 hex digest or prefix (>= 8 hex chars)"),
		},
	}, true
}

func jsonSchemaForScope(t reflect.Type) (*jsonschema.Schema, bool) {
	if t != reflect.TypeFor[Scope]() {
		return nil, false
	}
	var trueConst any = true
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"all": {Type: "boolean", Const: &trueConst, Description: "Target all visible papers"},
				},
				Required:             []string{"all"},
				AdditionalProperties: falseSchema(),
			},
			{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"ids": {
						Type:        "array",
						Items:       &jsonschema.Schema{Type: "string", MinLength: jsonschema.Ptr(1)},
						Description: "Explicit list of paper IDs ([] means empty set)",
					},
				},
				Required:             []string{"ids"},
				AdditionalProperties: falseSchema(),
			},
			{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"collection": {
						Type: "object",
						Properties: map[string]*jsonschema.Schema{
							"id": {Type: "string", MinLength: jsonschema.Ptr(1), Description: "Collection ID"},
						},
						Required:             []string{"id"},
						AdditionalProperties: falseSchema(),
					},
					"recursive": {Type: "boolean", Description: "Include descendant collections"},
				},
				Required:             []string{"collection"},
				AdditionalProperties: falseSchema(),
			},
			{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"filter": {Type: "string", MinLength: jsonschema.Ptr(1), Description: "Library query filter string"},
				},
				Required:             []string{"filter"},
				AdditionalProperties: falseSchema(),
			},
		},
	}, true
}

func jsonSchemaForAsyncOutcome(t reflect.Type) (*jsonschema.Schema, bool) {
	if !strings.HasPrefix(t.PkgPath(), "github.com/signalridge/armari/internal/app/op") ||
		!strings.HasPrefix(t.Name(), "AsyncOutcome[") {
		return nil, false
	}
	resField, ok1 := t.FieldByName("Result")
	jobField, ok2 := t.FieldByName("Job")
	if !ok1 || !ok2 {
		return nil, false
	}
	resSchema, err1 := deriveSchema(resField.Type)
	jobSchema, err2 := deriveSchema(jobField.Type)
	if err1 != nil || err2 != nil {
		return &jsonschema.Schema{}, true
	}
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{resSchema, jobSchema},
	}, true
}
