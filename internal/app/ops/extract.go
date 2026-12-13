package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// ExtractService defines the domain extraction methods used by extract ops.
type ExtractService interface {
	GetExtraction(ctx context.Context, paperID, schemaID string) (*extract.ExtractionView, error)
	SetEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error
	AddEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int, loc *model.Locator) error
	RemoveEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, schemaVersion int) error
	RemoveValueEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, value json.RawMessage, schemaVersion int) error
	ConfirmEvidenceTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, schemaVersion int, loc *model.Locator) error
	KeepEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string, currentSchemaVersion int) error
	DiscardEditTx(ctx context.Context, tx *sql.Tx, paperID, schemaID, path string) error
}

// ExtractDeps holds dependencies for structured extraction operations.
type ExtractDeps struct {
	Extract     ExtractService
	Jobs        JobBackend
	DB          *store.DB
	Receipts    op.ReceiptStore
	Config      ConfigManager
	IsLLMRemote func(ctx context.Context) bool
	Bus         *event.Bus
	ShortWait   time.Duration
}

// ExtractionGetIn is the input for extraction.get.
type ExtractionGetIn struct {
	Paper    op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
}

// ExtractionEvidenceView describes evidence linking an extraction field to a PDF locator.
type ExtractionEvidenceView struct {
	Path      string       `json:"path"`
	Quote     string       `json:"quote,omitzero"`
	Check     string       `json:"check"`
	Locator   *LocatorView `json:"locator,omitzero"`
	OpenURL   string       `json:"openUrl,omitzero"`
	Confirmed bool         `json:"confirmed,omitzero"`
}

// ExtractionAnnotationView describes provenance and version-compatibility metadata for an extracted item.
type ExtractionAnnotationView struct {
	Path                  string `json:"path"`
	Edited                bool   `json:"edited,omitzero"`
	Confirmed             bool   `json:"confirmed,omitzero"`
	FromPreviousVersion   bool   `json:"fromPreviousVersion,omitzero"`
	SchemaVersionMismatch bool   `json:"schemaVersionMismatch,omitzero"`
	EditSchemaVersion     int    `json:"editSchemaVersion,omitzero"`
}

// ExtractionEditView represents a persisted user edit overlay entry.
type ExtractionEditView struct {
	Path          string       `json:"path"`
	Op            string       `json:"op"`
	Value         any          `json:"value,omitzero"`
	SchemaVersion int          `json:"schemaVersion"`
	Locator       *LocatorView `json:"locator,omitzero"`
	UpdatedAt     int64        `json:"updatedAt"`
}

// ExtractionViewOut is the output for extraction.get and extraction.run.
type ExtractionViewOut struct {
	Extracted       bool                       `json:"extracted"`
	Message         string                     `json:"message,omitzero"`
	PaperID         string                     `json:"paperId"`
	SchemaID        string                     `json:"schemaId"`
	SchemaName      string                     `json:"schemaName,omitzero"`
	SchemaVersion   int                        `json:"schemaVersion,omitzero"`
	Model           string                     `json:"model,omitzero"`
	InputHash       string                     `json:"inputHash,omitzero"`
	CreatedAt       int64                      `json:"createdAt,omitzero"`
	Data            map[string]any             `json:"data,omitzero"`
	Evidence        []ExtractionEvidenceView   `json:"evidence,omitzero"`
	ItemAnnotations []ExtractionAnnotationView `json:"itemAnnotations,omitzero"`
	Edits           []ExtractionEditView       `json:"edits,omitzero"`
}

// ExtractionRunIn is the input for extraction.run.
type ExtractionRunIn struct {
	op.WriteMeta
	Paper    op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
	Force    bool        `json:"force,omitzero" jsonschema:"Force re-extraction ignoring cached result"`
}

// ExtractionExportIn is the input for extraction.export.
type ExtractionExportIn struct {
	Paper    op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Format   string      `json:"format,omitzero" jsonschema:"Export format: json (default) or markdown"`
}

// ExtractionExportOut is the output for extraction.export.
type ExtractionExportOut struct {
	PaperID   string `json:"paperId"`
	SchemaID  string `json:"schemaId"`
	Format    string `json:"format"`
	Extracted bool   `json:"extracted"`
	Text      string `json:"text"`
}

// LocatorInput specifies an optional PDF locator in write operations (1-based page preferred per spec §5.6).
type LocatorInput struct {
	AttachmentID string       `json:"attachmentId"`
	SHA256       string       `json:"sha256,omitzero"`
	Page         *int         `json:"page,omitzero"`
	PageIndex    int          `json:"pageIndex,omitzero"`
	PageLabel    string       `json:"pageLabel,omitzero"`
	Rects        []model.Rect `json:"rects,omitzero"`
	Quote        string       `json:"quote,omitzero"`
}

func (l *LocatorInput) toModel() *model.Locator {
	if l == nil {
		return nil
	}
	pageIdx := l.PageIndex
	if l.Page != nil && *l.Page > 0 {
		pageIdx = *l.Page - 1
	}
	if pageIdx < 0 {
		pageIdx = 0
	}
	return &model.Locator{
		AttachmentID: l.AttachmentID,
		SHA256:       l.SHA256,
		PageIndex:    pageIdx,
		PageLabel:    l.PageLabel,
		Rects:        l.Rects,
		Quote:        l.Quote,
	}
}

// ExtractionConfirmIn is the input for extraction.confirm.
type ExtractionConfirmIn struct {
	op.WriteMeta
	Paper         op.Selector   `json:"paper" jsonschema:"Target paper selector"`
	SchemaID      string        `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path          string        `json:"path" jsonschema:"JSON path of the evidence item"`
	SchemaVersion int           `json:"schemaVersion" jsonschema:"Schema version matching the extraction"`
	Locator       *LocatorInput `json:"locator,omitzero" jsonschema:"Confirmed PDF locator (optional for abstract-only or manual confirmation)"`
}

// ExtractionBatchIn is the input for extraction.batch (M6, §10.6, S8).
type ExtractionBatchIn struct {
	WriteOpts
	Scope    op.Scope `json:"scope" jsonschema:"Target visible paper scope (folder, filter, ids, or all)"`
	SchemaID string   `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
	Force    bool     `json:"force,omitzero" jsonschema:"Re-extract even when a cached extraction exists"`
}

// ExtractionBatchOut reports the dry-run LLM call preview or queued batch extraction jobs.
type ExtractionBatchOut struct {
	SchemaID          string            `json:"schemaId"`
	SchemaVersion     int               `json:"schemaVersion"`
	TotalPapers       int               `json:"totalPapers"`
	EligiblePapers    int               `json:"eligiblePapers"`
	QueuedCount       int               `json:"queuedCount"`
	SkippedCached     int               `json:"skippedCached"`
	SkippedNoChunks   int               `json:"skippedNoChunks"`
	SkippedPrivate    int               `json:"skippedPrivate"`
	EstimatedLLMCalls int               `json:"estimatedLlmCalls"`
	Model             string            `json:"model,omitzero"`
	RemoteLLM         bool              `json:"remoteLlm,omitzero"`
	LLMConfigured     bool              `json:"llmConfigured"`
	DryRun            bool              `json:"dryRun,omitzero"`
	PlanToken         string            `json:"planToken,omitzero"`
	Changes           []op.DryRunChange `json:"changes,omitzero"`
	JobIDs            []string          `json:"jobIds,omitzero"`
	PaperIDs          []string          `json:"paperIds,omitzero"`
}

// ExtractionApplyTagsIn is the input for extraction.apply-tags (§10.6).
type ExtractionApplyTagsIn struct {
	WriteOpts
	ExpectedRevision *int64      `json:"expectedRevision,omitzero" jsonschema:"Optimistic concurrency check against paper revision"`
	Selector         op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	SchemaID         string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
	Tags             []string    `json:"tags,omitzero" jsonschema:"Optional explicit keyword list; omitted uses extracted keywords"`
}

func (e ExtractionApplyTagsIn) GetExpectedRevision() *int64 { return e.ExpectedRevision }

// ExtractionApplyTagsOut reports auto tags applied from extracted keywords.
type ExtractionApplyTagsOut struct {
	PaperID   string            `json:"paperId"`
	AddedTags []TagView         `json:"addedTags"`
	Revision  int64             `json:"revision"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// ExtractionListIn is the input for extraction.list (compact table card columns).
type ExtractionListIn struct {
	PaperIDs []string `json:"paperIds,omitzero" jsonschema:"Visible paper IDs (up to 200)"`
	SchemaID string   `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
}

// ExtractionSummaryView holds compact card column fields for one paper.
type ExtractionSummaryView struct {
	PaperID       string `json:"paperId"`
	Extracted     bool   `json:"extracted"`
	SchemaID      string `json:"schemaId"`
	SchemaVersion int    `json:"schemaVersion,omitzero"`
	TLDR          string `json:"tldr,omitzero"`
	PaperType     string `json:"paperType,omitzero"`
	Method        string `json:"method,omitzero"`
	BestResult    string `json:"bestResult,omitzero"`
}

// ExtractionListOut is the output for extraction.list.
type ExtractionListOut struct {
	Items []ExtractionSummaryView `json:"items"`
	// Warnings is the spec 11.3 envelope slot; extraction.list is not paged or budgeted, so it is empty today.
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// ExtractionEditSetIn is the input for extraction-edit.set.
type ExtractionEditSetIn struct {
	op.WriteMeta
	Paper         op.Selector   `json:"paper" jsonschema:"Target paper selector"`
	SchemaID      string        `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path          string        `json:"path" jsonschema:"JSON path inside the extraction card"`
	Value         any           `json:"value" jsonschema:"JSON value to set"`
	SchemaVersion int           `json:"schemaVersion" jsonschema:"Schema version"`
	Locator       *LocatorInput `json:"locator,omitzero" jsonschema:"Optional supporting PDF locator"`
}

// ExtractionEditAddIn is the input for extraction-edit.add.
type ExtractionEditAddIn struct {
	op.WriteMeta
	Paper         op.Selector   `json:"paper" jsonschema:"Target paper selector"`
	SchemaID      string        `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path          string        `json:"path" jsonschema:"Array field path"`
	Value         any           `json:"value" jsonschema:"Item value to add"`
	SchemaVersion int           `json:"schemaVersion" jsonschema:"Schema version"`
	Locator       *LocatorInput `json:"locator,omitzero" jsonschema:"Optional supporting PDF locator"`
}

// ExtractionEditRemoveIn is the input for extraction-edit.remove.
type ExtractionEditRemoveIn struct {
	op.WriteMeta
	Paper         op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID      string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path          string      `json:"path" jsonschema:"Field or keyed item path to remove"`
	Value         any         `json:"value,omitzero" jsonschema:"Optional scalar item value to remove from a string array"`
	SchemaVersion int         `json:"schemaVersion" jsonschema:"Schema version"`
}

// ExtractionEditKeepIn is the input for extraction-edit.keep.
type ExtractionEditKeepIn struct {
	op.WriteMeta
	Paper         op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID      string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path          string      `json:"path" jsonschema:"Orphaned edit path to carry forward"`
	SchemaVersion int         `json:"schemaVersion" jsonschema:"Current schema version"`
}

// ExtractionEditDiscardIn is the input for extraction-edit.discard.
type ExtractionEditDiscardIn struct {
	op.WriteMeta
	Paper    op.Selector `json:"paper" jsonschema:"Target paper selector"`
	SchemaID string      `json:"schemaId,omitzero" jsonschema:"Extraction schema ID"`
	Path     string      `json:"path" jsonschema:"Edit path to discard"`
}

// ExtractionEditOut is returned by extraction.confirm and extraction-edit.* mutations.
type ExtractionEditOut struct {
	OK       bool   `json:"ok"`
	PaperID  string `json:"paperId"`
	SchemaID string `json:"schemaId"`
	Path     string `json:"path"`
	Revision int64  `json:"revision"`
}

// ExtractionSchemaListIn is the input for extraction-schema.list.
type ExtractionSchemaListIn struct{}

// ExtractionSchemaView describes an available extraction schema.
type ExtractionSchemaView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	Builtin bool   `json:"builtin"`
}

// ExtractionSchemaListOut is the output for extraction-schema.list.
type ExtractionSchemaListOut struct {
	Items []ExtractionSchemaView `json:"items"`
}

// ComparisonGetIn is the input for comparison.get (spec.md §11.2).
type ComparisonGetIn struct {
	Scope    op.Scope  `json:"scope,omitzero" jsonschema:"Optional visible paper scope (defaults to all visible papers)"`
	SchemaID string    `json:"schemaId,omitzero" jsonschema:"Extraction schema ID (defaults to paper_card)"`
	Fields   []string  `json:"fields,omitzero" jsonschema:"Optional list of extracted card field names to retain"`
	Page     op.Page   `json:"page,omitzero" jsonschema:"Pagination controls"`
	Budget   op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// ComparisonRowView represents one paper row in a local cached extraction comparison table.
type ComparisonRowView struct {
	PaperID       string                   `json:"paperId"`
	Title         string                   `json:"title"`
	Year          *int                     `json:"year,omitzero"`
	Venue         string                   `json:"venue,omitzero"`
	CitationKey   string                   `json:"citationKey,omitzero"`
	Extracted     bool                     `json:"extracted"`
	SchemaVersion int                      `json:"schemaVersion,omitzero"`
	Model         string                   `json:"model,omitzero"`
	Data          map[string]any           `json:"data,omitzero"`
	Evidence      []ExtractionEvidenceView `json:"evidence,omitzero"`
}

// ComparisonGetOut is the output for comparison.get.
type ComparisonGetOut struct {
	SchemaID       string              `json:"schemaId"`
	SchemaName     string              `json:"schemaName,omitzero"`
	Total          int                 `json:"total"`
	ExtractedCount int                 `json:"extractedCount"`
	Data           []ComparisonRowView `json:"data"`
	NextCursor     string              `json:"nextCursor,omitzero"`
	// Warnings carries notProcessed (papers without an extraction for the schema) and truncatedByBudget.
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// RegisterExtract registers extraction.*, extraction-edit.*, and extraction-schema.* ops on r.
func RegisterExtract(r *op.Registry, deps ExtractDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "extraction.get",
		Description:    "Get structured extraction results, verified evidence locators, and user edit overlays for a visible paper.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_extraction",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in ExtractionGetIn) (ExtractionViewOut, error) {
		return handleExtractionGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	if err := op.Register(r, op.Spec{
		Name:           "extraction.run",
		Description:    "Enqueue structured LLM extraction on the pipeline queue and await completion up to shortWait.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "extract_paper",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeContent},
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in ExtractionRunIn) (op.AsyncOutcome[ExtractionViewOut], error) {
		return handleExtractionRun(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction.export",
		Description:    "Export an overlaid extraction result as JSON or Markdown.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "export_extraction",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in ExtractionExportIn) (ExtractionExportOut, error) {
		return handleExtractionExport(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction.confirm",
		Description:    "Confirm supporting PDF locator evidence for an extracted field.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionConfirmIn) (ExtractionEditOut, error) {
		return runExtractEditOp(ctx, deps, caller, "extraction.confirm", in.WriteMeta, in.Paper, in.SchemaID, in.Path, in, func(tx *sql.Tx, paperID, schemaID string) error {
			return deps.Extract.ConfirmEvidenceTx(ctx, tx, paperID, schemaID, in.Path, in.SchemaVersion, in.Locator.toModel())
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction.batch",
		Description:    "Preview LLM call counts (dryRun) or enqueue structured extraction jobs across a visible paper scope.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonNotYet), HTTP: op.On()},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in ExtractionBatchIn) (ExtractionBatchOut, error) {
		return handleExtractionBatch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction.apply-tags",
		Description:    "Convert extracted paper card keywords into paper tags marked with source=auto.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonNotYet), HTTP: op.On()},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionApplyTagsIn) (ExtractionApplyTagsOut, error) {
		return handleExtractionApplyTags(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction.list",
		Description:    "List compact overlaid paper card summaries for visible papers.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonNotYet), HTTP: op.On()},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in ExtractionListIn) (ExtractionListOut, error) {
		return handleExtractionList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-edit.set",
		Description:    "Set or override a scalar/object field in the user edit overlay.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionEditSetIn) (ExtractionEditOut, error) {
		return runExtractEditOp(ctx, deps, caller, "extraction-edit.set", in.WriteMeta, in.Paper, in.SchemaID, in.Path, in, func(tx *sql.Tx, paperID, schemaID string) error {
			rawVal, err := json.Marshal(in.Value)
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "encode edit value", err)
			}
			return deps.Extract.SetEditTx(ctx, tx, paperID, schemaID, in.Path, json.RawMessage(rawVal), in.SchemaVersion, in.Locator.toModel())
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-edit.add",
		Description:    "Append an item to an extraction array field in the user edit overlay.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionEditAddIn) (ExtractionEditOut, error) {
		return runExtractEditOp(ctx, deps, caller, "extraction-edit.add", in.WriteMeta, in.Paper, in.SchemaID, in.Path, in, func(tx *sql.Tx, paperID, schemaID string) error {
			rawVal, err := json.Marshal(in.Value)
			if err != nil {
				return errs.Wrap(errs.CodeInvalidArgument, "encode edit value", err)
			}
			return deps.Extract.AddEditTx(ctx, tx, paperID, schemaID, in.Path, json.RawMessage(rawVal), in.SchemaVersion, in.Locator.toModel())
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-edit.remove",
		Description:    "Remove an item or field via the user edit overlay.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionEditRemoveIn) (ExtractionEditOut, error) {
		targetPath := strings.TrimSpace(in.Path)
		var rawVal json.RawMessage
		if in.Value != nil {
			encoded, err := json.Marshal(in.Value)
			if err != nil {
				return ExtractionEditOut{}, errs.Wrap(errs.CodeInvalidArgument, "encode edit value", err)
			}
			rawVal = json.RawMessage(encoded)
			if s, ok := in.Value.(string); ok && strings.TrimSpace(s) != "" && targetPath != "" && !strings.Contains(targetPath, "[") {
				targetPath = extract.FormatKeyPath(targetPath, extract.ComputeStableKey(s), "")
			}
		}
		return runExtractEditOp(ctx, deps, caller, "extraction-edit.remove", in.WriteMeta, in.Paper, in.SchemaID, targetPath, in, func(tx *sql.Tx, paperID, schemaID string) error {
			if len(rawVal) > 0 {
				return deps.Extract.RemoveValueEditTx(ctx, tx, paperID, schemaID, targetPath, rawVal, in.SchemaVersion)
			}
			return deps.Extract.RemoveEditTx(ctx, tx, paperID, schemaID, targetPath, in.SchemaVersion)
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-edit.keep",
		Description:    "Carry forward an orphaned user edit under the current schema version.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionEditKeepIn) (ExtractionEditOut, error) {
		return runExtractEditOp(ctx, deps, caller, "extraction-edit.keep", in.WriteMeta, in.Paper, in.SchemaID, in.Path, in, func(tx *sql.Tx, paperID, schemaID string) error {
			return deps.Extract.KeepEditTx(ctx, tx, paperID, schemaID, in.Path, in.SchemaVersion)
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-edit.discard",
		Description:    "Discard a user edit overlay entry.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.On()},
		Effect:         op.EffectWrite,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ExtractionEditDiscardIn) (ExtractionEditOut, error) {
		return runExtractEditOp(ctx, deps, caller, "extraction-edit.discard", in.WriteMeta, in.Paper, in.SchemaID, in.Path, in, func(tx *sql.Tx, paperID, schemaID string) error {
			return deps.Extract.DiscardEditTx(ctx, tx, paperID, schemaID, in.Path)
		})
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "extraction-schema.list",
		Description:    "List available structured extraction schemas.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_extraction_schemas",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in ExtractionSchemaListIn) (ExtractionSchemaListOut, error) {
		return handleExtractionSchemaList(ctx, deps)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "comparison.get",
		Description:    "Build a read-only local extraction comparison table across scoped visible papers.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "get_comparison",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in ComparisonGetIn) (ComparisonGetOut, error) {
		return handleComparisonGet(ctx, deps, caller, in)
	})
}

func resolveExtractSchemaID(schemaID string) string {
	s := strings.TrimSpace(schemaID)
	if s == "" {
		return extract.BuiltinPaperCardSchemaID
	}
	return s
}

func resolveConfiguredLLMFromConfig(deps ExtractDeps) (modelID, rawURL string, configured bool) {
	if deps.Config == nil {
		return "", "", false
	}
	target := config.ResolveLLMTarget(deps.Config.Snapshot().Config.Services)
	if !target.Enabled || target.URL == "" || target.Model == "" {
		return "", "", false
	}
	if _, err := llm.ValidateEndpoint(target.URL, true); err != nil {
		return "", "", false
	}
	return config.EffectiveLLMModelID(target.Provider, target.Preset, target.Model), target.URL, true
}

func isExtractionLLMRemote(ctx context.Context, deps ExtractDeps) bool {
	if deps.IsLLMRemote != nil {
		return deps.IsLLMRemote(ctx)
	}
	_, rawURL, configured := resolveConfiguredLLMFromConfig(deps)
	if !configured {
		return false
	}
	_, err := llm.ValidateEndpoint(rawURL, false)
	return err != nil
}

func mapExtractErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, extract.ErrPaperNotFound), errors.Is(err, extract.ErrSchemaNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, extract.ErrNoChunks):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, extract.ErrPrivatePaperRemote):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

func extractJobDedupeKey(paperID, schemaID string, force bool, requestID string) string {
	if !force {
		return sched.DedupeKey(model.JobExtract, paperID, schemaID)
	}
	if requestID != "" {
		return sched.DedupeKey(model.JobExtract, paperID, schemaID, "req", requestID)
	}
	uid, _ := uuid.NewV7()
	return sched.DedupeKey(model.JobExtract, paperID, schemaID, uid.String())
}

func configuredExtractionLLMInfo(ctx context.Context, deps ExtractDeps) (modelID string, remoteLLM bool, configured bool) {
	if deps.Config == nil {
		if deps.IsLLMRemote != nil {
			return "", deps.IsLLMRemote(ctx), true
		}
		return "", false, false
	}
	modelID, _, configured = resolveConfiguredLLMFromConfig(deps)
	if !configured {
		return "", false, false
	}
	return modelID, isExtractionLLMRemote(ctx, deps), true
}
