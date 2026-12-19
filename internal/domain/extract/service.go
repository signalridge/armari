package extract

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	// DefaultMaxInputTokens is the default per-segment token budget before splitting
	// a paper across multiple LLM calls (spec.md §10.3 step 1).
	DefaultMaxInputTokens = 24000

	// DefaultMaxSchemaRetries is the maximum number of schema-validation retries
	// per segment (spec.md §10.3 step 3: "最多 2 次").
	DefaultMaxSchemaRetries = 2

	// NotExtractedMessage is returned in ExtractionView.Message when no machine
	// extraction exists yet (spec.md §11.2 get_extraction).
	NotExtractedMessage = "尚未抽取"
)

var (
	// ErrPaperNotFound is returned when the target paper does not exist or is soft-deleted.
	ErrPaperNotFound = errors.New("extract: paper not found")
	// ErrNoChunks is returned when a paper has no extracted text chunks to process.
	ErrNoChunks = errors.New("extract: paper has no chunks")
	// ErrPrivatePaperRemote is returned when attempting to send a private paper to a non-loopback LLM.
	ErrPrivatePaperRemote = errors.New("extract: private paper cannot be sent to a non-loopback LLM")
	// ErrSchemaValidation is returned when the LLM output fails JSON Schema validation after retries.
	ErrSchemaValidation = errors.New("extract: output failed JSON schema validation")
)

// ServiceConfig configures Service.
type ServiceConfig struct {
	// Now optionally overrides the Unix-millisecond clock (primarily for tests).
	Now func() int64
	// ContextWithPaper optionally annotates ctx with paper privacy metadata for
	// downstream HTTPClient wrappers (such as internal/privacy).
	ContextWithPaper func(ctx context.Context, paperID string, isPrivate bool) context.Context
}

// ExtractOptions configures a single ExtractPaper call.
type ExtractOptions struct {
	MaxInputTokens   int
	MaxSchemaRetries *int
	Temperature      *float64
	// Force ignores any cached extraction row in extractions and re-runs the LLM.
	Force bool
}

// ExtractionView is the read/return shape for MCP get_extraction and the UI
// (spec.md §10.5, §11.2).
type ExtractionView struct {
	Extracted       bool             `json:"extracted"`
	Message         string           `json:"message,omitempty"`
	PaperID         string           `json:"paper_id"`
	SchemaID        string           `json:"schema_id"`
	SchemaName      string           `json:"schema_name,omitempty"`
	SchemaVersion   int              `json:"schema_version,omitempty"`
	Model           string           `json:"model,omitempty"`
	InputHash       string           `json:"input_hash,omitempty"`
	CreatedAt       int64            `json:"created_at,omitempty"`
	Data            json.RawMessage  `json:"data,omitempty"`
	Card            *PaperCard       `json:"card,omitempty"`
	Evidence        []Evidence       `json:"evidence,omitempty"`
	ItemAnnotations []ItemAnnotation `json:"item_annotations,omitempty"`
	Edits           []Edit           `json:"edits,omitempty"`
}

// Service manages structured extraction, evidence verification, and user edit overlays.
type Service struct {
	db               *store.DB
	now              func() int64
	contextWithPaper func(ctx context.Context, paperID string, isPrivate bool) context.Context
}

// NewService creates an extraction Service backed by db.
func NewService(db *store.DB, cfg ServiceConfig) (*Service, error) {
	if db == nil {
		return nil, errors.New("extract: store DB is required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	return &Service{
		db:               db,
		now:              nowFn,
		contextWithPaper: cfg.ContextWithPaper,
	}, nil
}

// EnsureBuiltinSchemas seeds or upgrades built-in extraction schemas in the database.
func (s *Service) EnsureBuiltinSchemas(ctx context.Context) error {
	return EnsureBuiltinSchemas(ctx, s.db.Writer())
}

// GetSchema fetches a schema by ID (auto-seeding the built-in paper_card schema if needed).
func (s *Service) GetSchema(ctx context.Context, schemaID string) (*Schema, error) {
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	sch, err := GetSchema(ctx, s.db.Reader(), schemaID)
	if errors.Is(err, ErrSchemaNotFound) && schemaID == BuiltinPaperCardSchemaID {
		if seedErr := s.EnsureBuiltinSchemas(ctx); seedErr != nil {
			return nil, seedErr
		}
		return GetSchema(ctx, s.db.Reader(), schemaID)
	}
	return sch, err
}

// PreparedExtraction holds verified extraction data ready to commit inside tx.
type PreparedExtraction struct {
	ID            string
	PaperID       string
	SchemaID      string
	SchemaVersion int
	ModelID       string
	InputHash     string
	DataJSON      string
	EvidenceJSON  string
	CreatedAt     int64
	Cached        *ExtractionView
}

// PrepareExtractPaper runs structured extraction on a paper's chunks and prepares
// the database payload without opening a write transaction.
func (s *Service) PrepareExtractPaper(ctx context.Context, paperID, schemaID string, modelClient llm.LLM, opts ExtractOptions) (*PreparedExtraction, error) {
	if strings.TrimSpace(paperID) == "" {
		return nil, errors.New("extract: paper_id is required")
	}
	if modelClient == nil {
		return nil, errors.New("extract: llm client is required")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}

	sch, err := s.GetSchema(ctx, schemaID)
	if err != nil {
		return nil, err
	}

	isPrivate, err := s.checkPaper(ctx, paperID)
	if err != nil {
		return nil, err
	}
	if isPrivate {
		if lc, ok := modelClient.(interface{ IsLoopback() bool }); ok && !lc.IsLoopback() {
			return nil, ErrPrivatePaperRemote
		}
	}
	if s.contextWithPaper != nil {
		ctx = s.contextWithPaper(ctx, paperID, isPrivate)
	}

	chunks, docBodyHashes, abstractText, err := s.loadPaperInputs(ctx, paperID)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: paper %s", ErrNoChunks, paperID)
	}

	inputHash := computeExtractionInputHash(sch.ID, sch.Version, abstractText, docBodyHashes, chunks)
	modelID := modelClient.ModelID()

	if !opts.Force {
		if cached, err := s.loadExactExtraction(ctx, paperID, sch.ID, sch.Version, modelID, inputHash); err == nil && cached != nil {
			view, vErr := s.buildView(ctx, cached, sch.Name)
			if vErr != nil {
				return nil, vErr
			}
			return &PreparedExtraction{
				PaperID:  paperID,
				SchemaID: sch.ID,
				Cached:   view,
			}, nil
		}
	}

	envelopeSchema, err := BuildExtractionEnvelopeSchema(sch.JSONSchema)
	if err != nil {
		return nil, err
	}

	maxTokens := opts.MaxInputTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxInputTokens
	}
	maxRetries := DefaultMaxSchemaRetries
	if opts.MaxSchemaRetries != nil {
		maxRetries = *opts.MaxSchemaRetries
		if maxRetries < 0 {
			maxRetries = 0
		}
	}
	temp := 0.0
	if opts.Temperature != nil {
		temp = *opts.Temperature
	}

	segments := splitChunksByTokenBudget(chunks, maxTokens)
	segOutputs := make([]segmentResult, 0, len(segments))
	for i, seg := range segments {
		res, err := s.runSegmentWithRetry(ctx, sch, envelopeSchema, seg, i+1, len(segments), modelClient, maxRetries, temp)
		if err != nil {
			return nil, err
		}
		segOutputs = append(segOutputs, res)
	}

	mergedData, mergedRawEv := mergeSegmentOutputs(segOutputs, sch.KeySpecs)
	mergedRawEv, _ = ApplyOutputGuards(mergedData, mergedRawEv, chunks)
	verifiedEv := VerifyEvidence(mergedData, mergedRawEv, chunks)

	dataBytes, err := json.Marshal(mergedData)
	if err != nil {
		return nil, fmt.Errorf("extract: marshal merged data: %w", err)
	}
	evBytes, err := json.Marshal(verifiedEv)
	if err != nil {
		return nil, fmt.Errorf("extract: marshal verified evidence: %w", err)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("extract: generate id: %w", err)
	}

	return &PreparedExtraction{
		ID:            id.String(),
		PaperID:       paperID,
		SchemaID:      sch.ID,
		SchemaVersion: sch.Version,
		ModelID:       modelID,
		InputHash:     inputHash,
		DataJSON:      string(dataBytes),
		EvidenceJSON:  string(evBytes),
		CreatedAt:     s.now(),
	}, nil
}

// SavePreparedTx persists a PreparedExtraction inside tx without modifying extraction_edits.
func SavePreparedTx(ctx context.Context, tx *sql.Tx, prep *PreparedExtraction) error {
	if tx == nil {
		return errors.New("extract: nil tx")
	}
	if prep == nil || prep.Cached != nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO extractions (id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(paper_id, schema_id, schema_version, model, input_hash) DO UPDATE SET
			data = excluded.data,
			evidence = excluded.evidence,
			created_at = excluded.created_at
	`, prep.ID, prep.PaperID, prep.SchemaID, prep.SchemaVersion, prep.ModelID, prep.InputHash, prep.DataJSON, prep.EvidenceJSON, prep.CreatedAt)
	if err != nil {
		return fmt.Errorf("persist extraction: %w", err)
	}
	return nil
}

// ExtractPaper runs structured extraction on a paper's chunks, validates against
// schema, verifies evidence quotes, persists the machine result in extractions
// without modifying extraction_edits, and returns the overlaid ExtractionView.
func (s *Service) ExtractPaper(ctx context.Context, paperID, schemaID string, modelClient llm.LLM, opts ExtractOptions) (*ExtractionView, error) {
	prep, err := s.PrepareExtractPaper(ctx, paperID, schemaID, modelClient, opts)
	if err != nil {
		return nil, err
	}
	if prep.Cached != nil {
		return prep.Cached, nil
	}
	if err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return SavePreparedTx(ctx, tx, prep)
	}); err != nil {
		return nil, err
	}
	return s.GetExtraction(ctx, prep.PaperID, prep.SchemaID)
}

// GetExtraction returns the latest machine extraction overlaid with user edits
// for (paperID, schemaID), or an ExtractionView with Extracted=false and
// Message="尚未抽取" when no extraction exists yet (spec.md §10.5, §11.2).
func (s *Service) GetExtraction(ctx context.Context, paperID, schemaID string) (*ExtractionView, error) {
	if strings.TrimSpace(paperID) == "" {
		return nil, errors.New("extract: paper_id is required")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}

	rec, err := s.loadLatestExtraction(ctx, paperID, schemaID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		edits, err := s.ListEdits(ctx, paperID, schemaID)
		if err != nil {
			return nil, err
		}
		var schemaName string
		if sch, err := GetSchema(ctx, s.db.Reader(), schemaID); err == nil {
			schemaName = sch.Name
		}
		return &ExtractionView{
			Extracted:  false,
			Message:    NotExtractedMessage,
			PaperID:    paperID,
			SchemaID:   schemaID,
			SchemaName: schemaName,
			Edits:      edits,
		}, nil
	}

	var schemaName string
	if sch, err := GetSchema(ctx, s.db.Reader(), schemaID); err == nil {
		schemaName = sch.Name
	}
	return s.buildView(ctx, rec, schemaName)
}

// ListEdits returns all user edits for (paperID, schemaID) ordered by updated_at, path.
func (s *Service) ListEdits(ctx context.Context, paperID, schemaID string) ([]Edit, error) {
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	rows, err := s.db.Reader().QueryContext(ctx, `
		SELECT paper_id, schema_id, path, op, value, schema_version, locator, updated_at
		FROM extraction_edits
		WHERE paper_id = ? AND schema_id = ?
		ORDER BY updated_at ASC, path ASC
	`, paperID, schemaID)
	if err != nil {
		return nil, fmt.Errorf("extract: query edits: %w", err)
	}
	defer rows.Close()

	var edits []Edit
	for rows.Next() {
		var ed Edit
		var valStr, locStr sql.NullString
		if err := rows.Scan(&ed.PaperID, &ed.SchemaID, &ed.Path, &ed.Op, &valStr, &ed.SchemaVersion, &locStr, &ed.UpdatedAt); err != nil {
			return nil, fmt.Errorf("extract: scan edit: %w", err)
		}
		if valStr.Valid {
			ed.Value = json.RawMessage(valStr.String)
		}
		if locStr.Valid && strings.TrimSpace(locStr.String) != "" {
			var loc model.Locator
			if err := json.Unmarshal([]byte(locStr.String), &loc); err == nil {
				ed.Locator = &loc
			}
		}
		edits = append(edits, ed)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("extract: iterate edits: %w", err)
	}
	return edits, nil
}

// SetEdit records a user value edit ("set") at path, optionally with a confirmed locator.
func (s *Service) SetEdit(ctx context.Context, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	return s.upsertEdit(ctx, paperID, schemaID, path, "set", value, schemaVersion, loc)
}

// SetEditTx records a user value edit ("set") inside an existing transaction.
func (s *Service) SetEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	return s.upsertEditTx(ctx, tx, paperID, schemaID, path, "set", value, schemaVersion, loc)
}

// AddEdit records a user addition ("add") at path, optionally with a confirmed locator.
func (s *Service) AddEdit(ctx context.Context, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	return s.upsertEdit(ctx, paperID, schemaID, path, "add", value, schemaVersion, loc)
}

// AddEditTx records a user addition ("add") inside an existing transaction.
func (s *Service) AddEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	return s.upsertEditTx(ctx, tx, paperID, schemaID, path, "add", value, schemaVersion, loc)
}

// RemoveEdit records a user deletion ("remove") at path.
func (s *Service) RemoveEdit(ctx context.Context, paperID, schemaID, path string, schemaVersion int) error {
	return s.upsertEdit(ctx, paperID, schemaID, path, "remove", nil, schemaVersion, nil)
}

// RemoveEditTx records a user deletion ("remove") inside an existing transaction.
func (s *Service) RemoveEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, schemaVersion int) error {
	return s.upsertEditTx(ctx, tx, paperID, schemaID, path, "remove", nil, schemaVersion, nil)
}

// RemoveValueEditTx records a user deletion ("remove") with an explicit scalar item value inside tx.
func (s *Service) RemoveValueEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int) error {
	return s.upsertEditTx(ctx, tx, paperID, schemaID, path, "remove", value, schemaVersion, nil)
}

// ConfirmEvidence marks evidence at path as user-confirmed (spec.md §10.4, §10.5)
// without overwriting an existing field value edit at the same path.
func (s *Service) ConfirmEvidence(ctx context.Context, paperID, schemaID, path string, schemaVersion int, loc *model.Locator) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return s.ConfirmEvidenceTx(ctx, tx, paperID, schemaID, path, schemaVersion, loc)
	})
}

// ConfirmEvidenceTx marks evidence at path as user-confirmed inside tx.
func (s *Service) ConfirmEvidenceTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, schemaVersion int, loc *model.Locator) error {
	if tx == nil {
		return errors.New("extract: nil transaction")
	}
	if strings.TrimSpace(paperID) == "" || strings.TrimSpace(path) == "" {
		return errors.New("extract: paper_id and path are required")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	if schemaVersion <= 0 {
		if err := tx.QueryRowContext(ctx, `SELECT version FROM extraction_schemas WHERE id = ?`, schemaID).Scan(&schemaVersion); err != nil || schemaVersion <= 0 {
			schemaVersion = 1
		}
	}
	if loc == nil {
		loc = &model.Locator{}
	}
	locBytes, err := json.Marshal(loc)
	if err != nil {
		return fmt.Errorf("extract: marshal locator: %w", err)
	}
	now := s.now()

	_, txErr := tx.ExecContext(ctx, `
		INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, locator, updated_at)
		VALUES (?, ?, ?, 'set', NULL, ?, ?, ?)
		ON CONFLICT(paper_id, schema_id, path) DO UPDATE SET
			locator = excluded.locator,
			schema_version = excluded.schema_version,
			updated_at = excluded.updated_at
	`, paperID, schemaID, path, schemaVersion, string(locBytes), now)
	if txErr != nil {
		return fmt.Errorf("extract: confirm evidence: %w", txErr)
	}
	return nil
}

// KeepEdit updates an edit's schema_version to currentSchemaVersion when the
// user chooses to retain a pre-upgrade edit (spec.md §10.5).
func (s *Service) KeepEdit(ctx context.Context, paperID, schemaID, path string, currentSchemaVersion int) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return s.KeepEditTx(ctx, tx, paperID, schemaID, path, currentSchemaVersion)
	})
}

// KeepEditTx updates an edit's schema_version inside tx.
func (s *Service) KeepEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, currentSchemaVersion int) error {
	if tx == nil {
		return errors.New("extract: nil transaction")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	if currentSchemaVersion <= 0 {
		return errors.New("extract: currentSchemaVersion must be > 0")
	}
	now := s.now()
	_, err := tx.ExecContext(ctx, `
		UPDATE extraction_edits
		SET schema_version = ?, updated_at = ?
		WHERE paper_id = ? AND schema_id = ? AND path = ?
	`, currentSchemaVersion, now, paperID, schemaID, path)
	if err != nil {
		return fmt.Errorf("extract: keep edit: %w", err)
	}
	return nil
}

// DiscardEdit removes a user edit row from extraction_edits (spec.md §10.5).
func (s *Service) DiscardEdit(ctx context.Context, paperID, schemaID, path string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return s.DiscardEditTx(ctx, tx, paperID, schemaID, path)
	})
}

// DiscardEditTx removes a user edit row inside tx.
func (s *Service) DiscardEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string) error {
	if tx == nil {
		return errors.New("extract: nil transaction")
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM extraction_edits
		WHERE paper_id = ? AND schema_id = ? AND path = ?
	`, paperID, schemaID, path)
	if err != nil {
		return fmt.Errorf("extract: discard edit: %w", err)
	}
	return nil
}

func (s *Service) upsertEdit(ctx context.Context, paperID, schemaID, path, op string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		return s.upsertEditTx(ctx, tx, paperID, schemaID, path, op, value, schemaVersion, loc)
	})
}

func (s *Service) upsertEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path, op string, value json.RawMessage, schemaVersion int, loc *model.Locator) error {
	if tx == nil {
		return errors.New("extract: nil transaction")
	}
	if strings.TrimSpace(paperID) == "" || strings.TrimSpace(path) == "" {
		return errors.New("extract: paper_id and path are required")
	}
	pp, err := ParsePath(path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(schemaID) == "" {
		schemaID = BuiltinPaperCardSchemaID
	}
	if schemaVersion <= 0 {
		if err := tx.QueryRowContext(ctx, `SELECT version FROM extraction_schemas WHERE id = ?`, schemaID).Scan(&schemaVersion); err != nil || schemaVersion <= 0 {
			schemaVersion = 1
		}
	}

	if len(value) > 0 && !json.Valid(value) {
		return errors.New("extract: edit value must be valid JSON")
	}

	if op == "add" && pp.Field != "" && !pp.HasKey && !pp.HasIndex && pp.SubField == "" && len(value) > 0 {
		var assignedPath string
		var assignedVal json.RawMessage
		assignedPath, assignedVal, err = normalizeUnkeyedAddTx(ctx, tx, paperID, schemaID, pp.Field, value)
		if err != nil {
			return err
		}
		if assignedPath != "" {
			path = assignedPath
		}
		if len(assignedVal) > 0 {
			value = assignedVal
		}
	}

	var valArg any
	if len(value) > 0 {
		valArg = string(value)
	}
	var locArg any
	if loc != nil {
		locBytes, err := json.Marshal(loc)
		if err != nil {
			return fmt.Errorf("extract: marshal locator: %w", err)
		}
		locArg = string(locBytes)
	}
	now := s.now()

	_, txErr := tx.ExecContext(ctx, `
		INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, locator, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(paper_id, schema_id, path) DO UPDATE SET
			op = excluded.op,
			value = excluded.value,
			schema_version = excluded.schema_version,
			locator = COALESCE(excluded.locator, extraction_edits.locator),
			updated_at = excluded.updated_at
	`, paperID, schemaID, path, op, valArg, schemaVersion, locArg, now)
	if txErr != nil {
		return fmt.Errorf("extract: save edit: %w", txErr)
	}
	return nil
}

func normalizeUnkeyedAddTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, field string, value json.RawMessage) (string, json.RawMessage, error) {
	var parsed any
	if err := json.Unmarshal(value, &parsed); err != nil {
		return "", nil, errors.New("extract: edit value must be valid JSON")
	}
	switch v := parsed.(type) {
	case map[string]any:
		k, _ := v["k"].(string)
		if strings.TrimSpace(k) == "" {
			var rawSchema string
			_ = tx.QueryRowContext(ctx, `SELECT json_schema FROM extraction_schemas WHERE id = ?`, schemaID).Scan(&rawSchema)
			keySpecs := extractKeySpecs(schemaID, json.RawMessage(rawSchema))
			k = itemStableKey(v, keySpecs[field])
		}
		baseK := k
		candPath := FormatKeyPath(field, k, "")
		for suffix := 2; ; suffix++ {
			var exists int
			qErr := tx.QueryRowContext(ctx, `
				SELECT 1 FROM extraction_edits WHERE paper_id = ? AND schema_id = ? AND path = ? LIMIT 1
			`, paperID, schemaID, candPath).Scan(&exists)
			if errors.Is(qErr, sql.ErrNoRows) {
				break
			}
			if qErr != nil {
				return "", nil, fmt.Errorf("extract: check add key collision: %w", qErr)
			}
			k = fmt.Sprintf("%s_%d", baseK, suffix)
			candPath = FormatKeyPath(field, k, "")
		}
		v["k"] = k
		outVal, err := json.Marshal(v)
		if err != nil {
			return "", nil, fmt.Errorf("extract: marshal keyed add value: %w", err)
		}
		return candPath, json.RawMessage(outVal), nil
	case string:
		if strings.TrimSpace(v) == "" {
			return "", nil, nil
		}
		return FormatKeyPath(field, ComputeStableKey(v), ""), nil, nil
	default:
		return "", nil, nil
	}
}

type extractionRecord struct {
	ID            string
	PaperID       string
	SchemaID      string
	SchemaVersion int
	Model         string
	InputHash     string
	Data          json.RawMessage
	Evidence      []Evidence
	CreatedAt     int64
}

func (s *Service) checkPaper(ctx context.Context, paperID string) (bool, error) {
	var priv int
	err := s.db.Reader().QueryRowContext(ctx, `
		SELECT private FROM papers WHERE id = ? AND deleted_at IS NULL
	`, paperID).Scan(&priv)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: %s", ErrPaperNotFound, paperID)
	}
	if err != nil {
		return false, fmt.Errorf("extract: query paper: %w", err)
	}
	return priv != 0, nil
}

type docBodyHashEntry struct {
	attachmentID string
	sha256       string
	bodyHash     string
}

// EstimatePaperExtraction loads a paper's extraction inputs (abstract + ok
// paper_docs skipping references) and returns its cache input hash and
// estimated LLM segment count without invoking any LLM.
func EstimatePaperExtraction(ctx context.Context, q paperdoc.Queryer, paperID, schemaID string, schemaVersion int) (inputHash string, segments int, hasInput bool, err error) {
	chunks, hashes, abstract, err := loadPaperInputsQuery(ctx, q, paperID)
	if err != nil {
		return "", 0, false, err
	}
	if len(chunks) == 0 {
		return "", 0, false, nil
	}
	return computeExtractionInputHash(schemaID, schemaVersion, abstract, hashes, chunks),
		EstimateSegmentCount(chunks, DefaultMaxInputTokens),
		true,
		nil
}

func (s *Service) loadPaperInputs(ctx context.Context, paperID string) ([]ChunkInput, []docBodyHashEntry, string, error) {
	return loadPaperInputsQuery(ctx, s.db.Reader(), paperID)
}

func loadPaperInputsQuery(ctx context.Context, q paperdoc.Queryer, paperID string) ([]ChunkInput, []docBodyHashEntry, string, error) {
	var title, abstract string
	if err := q.QueryRowContext(ctx, `
		SELECT COALESCE(title, ''), COALESCE(abstract, '') FROM papers WHERE id = ? AND deleted_at IS NULL
	`, paperID).Scan(&title, &abstract); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, "", fmt.Errorf("extract: query paper title/abstract: %w", err)
	}
	title = strings.TrimSpace(title)
	abstract = strings.TrimSpace(abstract)

	recs, err := paperdoc.ListByPaper(ctx, q, paperID)
	if err != nil {
		return nil, nil, "", fmt.Errorf("extract: list paper_docs: %w", err)
	}

	hasOKDoc := false
	for _, rec := range recs {
		if rec.Status == paperdoc.StatusOK && len(rec.TextZ) > 0 {
			hasOKDoc = true
			break
		}
	}

	var chunks []ChunkInput
	var nextID int64 = 1
	ordinal := 0

	// Per Spec §5.5: when a paper has no parsed paper_docs body but has an
	// abstract, fall back to title + abstract so unparsed papers retain full
	// title context. Papers with neither paper_docs nor abstract stay empty
	// (ErrNoFulltext / SkippedNoChunks).
	if !hasOKDoc && abstract != "" && title != "" {
		chunks = append(chunks, ChunkInput{
			ID:          nextID,
			PaperID:     paperID,
			Kind:        "title",
			SectionPath: "Title",
			Ordinal:     ordinal,
			Text:        title,
			TokenCount:  docjson.EstimateTokens(title),
		})
		nextID++
		ordinal++
	}

	if abstract != "" {
		chunks = append(chunks, ChunkInput{
			ID:          nextID,
			PaperID:     paperID,
			Kind:        "abstract",
			SectionPath: "Abstract",
			Ordinal:     ordinal,
			Text:        abstract,
			TokenCount:  docjson.EstimateTokens(abstract),
		})
		nextID++
		ordinal++
	}

	var hashes []docBodyHashEntry
	for _, rec := range recs {
		if rec.Status != paperdoc.StatusOK || len(rec.TextZ) == 0 {
			continue
		}
		hashes = append(hashes, docBodyHashEntry{
			attachmentID: rec.AttachmentID,
			sha256:       rec.AttachmentSHA256,
			bodyHash:     rec.BodyHash,
		})

		fullText, err := paperdoc.DecompressText(rec.TextZ)
		if err != nil {
			return nil, nil, "", fmt.Errorf("extract: decompress text_z %s: %w", rec.AttachmentID, err)
		}
		layout, err := paperdoc.DecodeLayout(rec.LayoutZ)
		if err != nil {
			return nil, nil, "", fmt.Errorf("extract: decode layout_z %s: %w", rec.AttachmentID, err)
		}
		outline, err := paperdoc.ParseOutline(rec.OutlineJSON)
		if err != nil {
			return nil, nil, "", fmt.Errorf("extract: parse outline_json %s: %w", rec.AttachmentID, err)
		}

		var refRanges [][2]int
		for _, n := range outline.Nodes {
			if n.Kind == docjson.OutlineKindRefs && n.Len > 0 {
				refRanges = append(refRanges, [2]int{n.Off, n.Off + n.Len})
			}
		}
		inRefs := func(off int) bool {
			for _, rr := range refRanges {
				if off >= rr[0] && off < rr[1] {
					return true
				}
			}
			return false
		}
		sectionForOffset := func(off int) string {
			var best *docjson.OutlineNode
			for i := range outline.Nodes {
				n := &outline.Nodes[i]
				if n.Kind == docjson.OutlineKindRefs || n.Len <= 0 {
					continue
				}
				if off >= n.Off && off < n.Off+n.Len {
					if best == nil || n.Level >= best.Level {
						best = n
					}
				}
			}
			if best != nil {
				return best.Title
			}
			return ""
		}

		lines := strings.Split(fullText, "\n")
		byteOff := 0
		for i := 0; i < len(lines); {
			line := lines[i]
			lineStart := byteOff
			byteOff += len(line) + 1
			if strings.TrimSpace(line) == "" || inRefs(lineStart) {
				i++
				continue
			}

			var lb docjson.LayoutBlock
			if i < len(layout) {
				lb = layout[i]
			}
			blockText := line
			if lb.Type == docjson.BlockTable && lb.TableID != "" {
				var tb strings.Builder
				tb.WriteString(line)
				j := i + 1
				for j < len(lines) && j < len(layout) && layout[j].TableID == lb.TableID {
					tb.WriteByte('\n')
					tb.WriteString(lines[j])
					byteOff += len(lines[j]) + 1
					j++
				}
				blockText = tb.String()
				i = j
			} else {
				i++
			}

			kind := "text"
			switch lb.Type {
			case docjson.BlockTable:
				kind = "table"
			case docjson.BlockCaption:
				kind = "caption"
			case docjson.BlockEquation:
				kind = "equation"
			}
			page := lb.Page
			var rects []PageRect
			if lb.Rect != nil {
				rects = []PageRect{{Page: page, Rect: *lb.Rect}}
			}
			chunks = append(chunks, ChunkInput{
				ID:               nextID,
				PaperID:          paperID,
				AttachmentID:     rec.AttachmentID,
				AttachmentSHA256: rec.AttachmentSHA256,
				DocID:            strconv.FormatInt(rec.Seq, 10),
				Kind:             kind,
				SectionPath:      sectionForOffset(lineStart),
				Ordinal:          ordinal,
				Text:             blockText,
				PageStart:        &page,
				PageEnd:          &page,
				Rects:            rects,
				TokenCount:       docjson.EstimateTokens(blockText),
			})
			nextID++
			ordinal++
		}
	}

	return chunks, hashes, abstract, nil
}

func computeExtractionInputHash(schemaID string, schemaVersion int, abstract string, docs []docBodyHashEntry, chunks []ChunkInput) string {
	if len(docs) == 0 {
		return ComputeChunksInputHash(schemaID, schemaVersion, chunks)
	}
	h := sha256.New()
	writeLenField(h, schemaID)
	writeLenField(h, strconv.Itoa(schemaVersion))
	writeLenField(h, abstract)
	writeLenField(h, strconv.Itoa(len(docs)))
	for _, d := range docs {
		writeLenField(h, d.attachmentID)
		writeLenField(h, d.sha256)
		writeLenField(h, d.bodyHash)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) loadExactExtraction(ctx context.Context, paperID, schemaID string, schemaVersion int, model, inputHash string) (*extractionRecord, error) {
	row := s.db.Reader().QueryRowContext(ctx, `
		SELECT id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at
		FROM extractions
		WHERE paper_id = ? AND schema_id = ? AND schema_version = ? AND model = ? AND input_hash = ?
	`, paperID, schemaID, schemaVersion, model, inputHash)
	return scanExtractionRow(row)
}

func (s *Service) loadLatestExtraction(ctx context.Context, paperID, schemaID string) (*extractionRecord, error) {
	row := s.db.Reader().QueryRowContext(ctx, `
		SELECT id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at
		FROM extractions
		WHERE paper_id = ? AND schema_id = ?
		ORDER BY schema_version DESC, created_at DESC
		LIMIT 1
	`, paperID, schemaID)
	return scanExtractionRow(row)
}

func scanExtractionRow(row *sql.Row) (*extractionRecord, error) {
	var rec extractionRecord
	var dataStr, evStr string
	err := row.Scan(
		&rec.ID, &rec.PaperID, &rec.SchemaID, &rec.SchemaVersion,
		&rec.Model, &rec.InputHash, &dataStr, &evStr, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("extract: scan extraction: %w", err)
	}
	rec.Data = json.RawMessage(dataStr)
	if err := json.Unmarshal([]byte(evStr), &rec.Evidence); err != nil {
		return nil, fmt.Errorf("extract: decode evidence: %w", err)
	}
	return &rec, nil
}

func (s *Service) buildView(ctx context.Context, rec *extractionRecord, schemaName string) (*ExtractionView, error) {
	edits, err := s.ListEdits(ctx, rec.PaperID, rec.SchemaID)
	if err != nil {
		return nil, err
	}
	overlaidData, overlaidEv, anns, err := ApplyOverlay(rec.Data, rec.Evidence, rec.SchemaVersion, edits)
	if err != nil {
		return nil, err
	}
	view := &ExtractionView{
		Extracted:       true,
		PaperID:         rec.PaperID,
		SchemaID:        rec.SchemaID,
		SchemaName:      schemaName,
		SchemaVersion:   rec.SchemaVersion,
		Model:           rec.Model,
		InputHash:       rec.InputHash,
		CreatedAt:       rec.CreatedAt,
		Data:            overlaidData,
		Evidence:        overlaidEv,
		ItemAnnotations: anns,
		Edits:           edits,
	}
	if rec.SchemaID == BuiltinPaperCardSchemaID && len(overlaidData) > 0 {
		var card PaperCard
		if err := json.Unmarshal(overlaidData, &card); err == nil {
			view.Card = &card
		}
	}
	return view, nil
}

// ComputeChunksInputHash computes a deterministic SHA-256 hex digest covering
// the schema ID, version, and ordered chunk contents (spec.md §10.3 step 5).
func ComputeChunksInputHash(schemaID string, schemaVersion int, chunks []ChunkInput) string {
	h := sha256.New()
	writeLenField(h, schemaID)
	writeLenField(h, strconv.Itoa(schemaVersion))
	writeLenField(h, strconv.Itoa(len(chunks)))
	for _, ch := range chunks {
		writeLenField(h, ch.Kind)
		writeLenField(h, ch.SectionPath)
		writeLenField(h, ch.Text)
		writeLenField(h, ch.AttachmentID)
		writeLenField(h, ch.AttachmentSHA256)
		ps, pe := "", ""
		if ch.PageStart != nil {
			ps = strconv.Itoa(*ch.PageStart)
		}
		if ch.PageEnd != nil {
			pe = strconv.Itoa(*ch.PageEnd)
		}
		writeLenField(h, ps)
		writeLenField(h, pe)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeLenField(h interface{ Write([]byte) (int, error) }, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
}

func estimateChunkTokens(ch ChunkInput) int {
	if ch.TokenCount > 0 {
		return ch.TokenCount
	}
	n := len([]rune(ch.Text)) / 4
	if n < 1 {
		return 1
	}
	return n
}

func splitChunksByTokenBudget(chunks []ChunkInput, maxTokens int) [][]ChunkInput {
	if maxTokens <= 0 || len(chunks) <= 1 {
		return [][]ChunkInput{chunks}
	}
	var segments [][]ChunkInput
	var cur []ChunkInput
	curTokens := 0
	for _, ch := range chunks {
		tok := estimateChunkTokens(ch)
		if len(cur) > 0 && curTokens+tok > maxTokens {
			segments = append(segments, cur)
			cur = nil
			curTokens = 0
		}
		cur = append(cur, ch)
		curTokens += tok
	}
	if len(cur) > 0 {
		segments = append(segments, cur)
	}
	return segments
}

// EstimateSegmentCount returns the number of LLM segment calls needed for chunks
// under maxTokens (spec.md §10.3 step 1, §10.6).
func EstimateSegmentCount(chunks []ChunkInput, maxTokens int) int {
	if len(chunks) == 0 {
		return 0
	}
	return len(splitChunksByTokenBudget(chunks, maxTokens))
}

func buildSegmentPrompt(sch *Schema, seg []ChunkInput, segIndex, totalSegments int) string {
	var b strings.Builder
	if strings.TrimSpace(sch.Instructions) != "" {
		b.WriteString(strings.TrimSpace(sch.Instructions))
		b.WriteString("\n\n")
	}
	if totalSegments > 1 {
		fmt.Fprintf(&b, "This is segment %d of %d of the paper.\n\n", segIndex, totalSegments)
	}
	b.WriteString("Return JSON matching {\"data\": <extracted object>, \"evidence\": [{\"path\": <field path>, \"quote\": <exact verbatim quote from the chunks below>}]}.\n\n")
	b.WriteString("--- PAPER CHUNKS ---\n")

	lastSection := ""
	for _, ch := range seg {
		sec := strings.TrimSpace(ch.SectionPath)
		if sec != "" && sec != lastSection {
			fmt.Fprintf(&b, "\n[Section: %s]\n", sec)
			lastSection = sec
		}
		b.WriteString(ch.Text)
		if !strings.HasSuffix(ch.Text, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

type segmentResult struct {
	Data     map[string]any
	Evidence []RawEvidence
}

type llmEnvelope struct {
	Data     json.RawMessage `json:"data"`
	Evidence []RawEvidence   `json:"evidence"`
}

func (s *Service) runSegmentWithRetry(
	ctx context.Context,
	sch *Schema,
	envelopeSchema json.RawMessage,
	seg []ChunkInput,
	segIndex, totalSegments int,
	modelClient llm.LLM,
	maxRetries int,
	temp float64,
) (segmentResult, error) {
	systemPrompt := "You are a precise scientific literature extraction engine. Always return valid JSON conforming to the requested schema with exact verbatim quotes."
	userPrompt := buildSegmentPrompt(sch, seg, segIndex, totalSegments)

	messages := []llm.Message{{Role: "user", Content: userPrompt}}
	var lastValidationErrs []string

	for attempt := 0; attempt <= maxRetries; attempt++ {
		rawOut, _, err := modelClient.Generate(ctx, llm.Request{
			System:      systemPrompt,
			Messages:    messages,
			SchemaName:  sch.ID,
			Schema:      envelopeSchema,
			Temperature: &temp,
		})
		if err != nil {
			if !errors.Is(err, llm.ErrSchema) {
				return segmentResult{}, err
			}
			errMsg := err.Error()
			var rawText string
			var llmErr *llm.Error
			if errors.As(err, &llmErr) {
				rawText = llmErr.RawText
				if llmErr.Message != "" {
					errMsg = llmErr.Message
				}
			}
			rawOut = json.RawMessage(rawText)
			lastValidationErrs = nil
			var env llmEnvelope
			if len(rawOut) > 0 && json.Unmarshal(rawOut, &env) == nil && len(env.Data) > 0 {
				valErrs, vErr := ValidateJSONSchema(sch.JSONSchema, env.Data)
				if vErr != nil {
					return segmentResult{}, vErr
				}
				lastValidationErrs = valErrs
			}
			if len(lastValidationErrs) == 0 {
				lastValidationErrs = []string{errMsg}
			}
		} else {
			var env llmEnvelope
			if err := json.Unmarshal(rawOut, &env); err != nil || len(env.Data) == 0 {
				errMsg := "response must be a JSON object containing \"data\" and \"evidence\""
				if err != nil {
					errMsg = fmt.Sprintf("invalid JSON envelope: %v", err)
				}
				lastValidationErrs = []string{errMsg}
			} else {
				valErrs, err := ValidateJSONSchema(sch.JSONSchema, env.Data)
				if err != nil {
					return segmentResult{}, err
				}
				if len(valErrs) == 0 {
					var dataMap map[string]any
					if err := json.Unmarshal(env.Data, &dataMap); err != nil {
						lastValidationErrs = []string{fmt.Sprintf("data must be a JSON object: %v", err)}
					} else if semErrs := validateResultContents(sch.ID, dataMap); len(semErrs) > 0 {
						lastValidationErrs = semErrs
					} else {
						return segmentResult{Data: dataMap, Evidence: env.Evidence}, nil
					}
				} else {
					lastValidationErrs = valErrs
				}
			}
		}

		if attempt < maxRetries {
			if assistantMsg := strings.TrimSpace(string(rawOut)); assistantMsg != "" {
				messages = append(messages, llm.Message{Role: "assistant", Content: assistantMsg})
			}
			messages = append(messages,
				llm.Message{
					Role: "user",
					Content: fmt.Sprintf(
						"Your JSON output failed schema validation:\n- %s\nPlease fix all errors and output valid JSON matching the schema.",
						strings.Join(lastValidationErrs, "\n- "),
					),
				},
			)
		}
	}

	return segmentResult{}, fmt.Errorf("%w: %s", ErrSchemaValidation, strings.Join(lastValidationErrs, "; "))
}

func validateResultContents(schemaID string, data map[string]any) []string {
	if schemaID != BuiltinPaperCardSchemaID || data == nil {
		return nil
	}
	rawResults, ok := data["results"].([]any)
	if !ok {
		return nil
	}
	var errs []string
	for i, elem := range rawResults {
		obj, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		for _, field := range []string{"dataset", "metric", "system", "value"} {
			s, _ := obj[field].(string)
			trimmed := strings.TrimSpace(s)
			if trimmed == "" || !hasAlphaNumOrCJK(trimmed) {
				errs = append(errs, fmt.Sprintf("$.results[%d].%s must be a non-empty alphanumeric value (got %q)", i, field, s))
				continue
			}
			if field == "value" && !hasValidResultValuePrefix(trimmed) {
				errs = append(errs, fmt.Sprintf("$.results[%d].value %q has invalid leading punctuation", i, s))
			}
		}
	}
	return errs
}

func hasValidResultValuePrefix(trimmed string) bool {
	r, _ := utf8.DecodeRuneInString(trimmed)
	if unicode.IsDigit(r) || unicode.IsLetter(r) {
		return true
	}
	switch r {
	case '+', '-', '\u2212', '\u2013', '.', '~', '\u2248', '<', '>', '\u2264', '\u2265', '(', '$', '\u20ac', '\u00a3', '\u00a5':
		return true
	default:
		return false
	}
}

func mergeSegmentOutputs(segments []segmentResult, keySpecs map[string][]string) (map[string]any, []RawEvidence) {
	merged := make(map[string]any)
	var allEvidence []RawEvidence
	seenEv := make(map[string]bool)
	seenArrayKeys := make(map[string]map[string]int) // field -> k -> index in merged[field]
	seenKeywords := make(map[string]bool)

	for _, seg := range segments {
		idxMap := AssignStableKeys(seg.Data, keySpecs)
		for field, val := range seg.Data {
			switch typed := val.(type) {
			case []any:
				if len(typed) == 0 {
					continue
				}
				// Check whether elements are keyed objects or scalar strings.
				if _, isObj := typed[0].(map[string]any); isObj {
					existingArr, _ := merged[field].([]any)
					if seenArrayKeys[field] == nil {
						seenArrayKeys[field] = make(map[string]int)
					}
					for _, elem := range typed {
						obj, ok := elem.(map[string]any)
						if !ok {
							continue
						}
						k, _ := obj["k"].(string)
						if k != "" {
							if pos, exists := seenArrayKeys[field][k]; exists {
								if prevObj, ok := existingArr[pos].(map[string]any); ok {
									mergeMissingFields(prevObj, obj)
								}
								continue
							}
							seenArrayKeys[field][k] = len(existingArr)
						}
						existingArr = append(existingArr, obj)
					}
					merged[field] = existingArr
				} else {
					existingArr, _ := merged[field].([]any)
					for _, elem := range typed {
						s, ok := elem.(string)
						if !ok {
							existingArr = append(existingArr, elem)
							continue
						}
						norm := strings.ToLower(strings.TrimSpace(s))
						if norm == "" || seenKeywords[field+":"+norm] {
							continue
						}
						seenKeywords[field+":"+norm] = true
						existingArr = append(existingArr, s)
					}
					merged[field] = existingArr
				}

			case string:
				if existing, ok := merged[field].(string); !ok || strings.TrimSpace(existing) == "" {
					if strings.TrimSpace(typed) != "" {
						merged[field] = typed
					}
				}

			default:
				if _, exists := merged[field]; !exists && typed != nil {
					merged[field] = typed
				}
			}
		}

		for _, ev := range seg.Evidence {
			if pp, err := ParsePath(ev.Path); err == nil && pp.HasIndex {
				if _, isKeyedField := keySpecs[pp.Field]; isKeyedField {
					if idxMap[pp.Field][pp.Index] == "" {
						// Drop orphan out-of-range evidence (e.g. results[9] when len(results) == 2).
						continue
					}
				}
			}
			remappedPath := RemapEvidencePath(ev.Path, idxMap)
			dedupeKey := remappedPath + "\x00" + strings.TrimSpace(ev.Quote)
			if seenEv[dedupeKey] {
				continue
			}
			seenEv[dedupeKey] = true
			allEvidence = append(allEvidence, RawEvidence{
				Path:  remappedPath,
				Quote: ev.Quote,
			})
		}
	}

	return merged, allEvidence
}

func mergeMissingFields(dst, src map[string]any) {
	for k, v := range src {
		if k == "k" {
			continue
		}
		cur, exists := dst[k]
		if !exists || cur == nil || cur == "" {
			dst[k] = v
		}
	}
}
