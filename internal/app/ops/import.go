package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/importer"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// ImportTestHooks allows integration tests to inject controlled failures at each
// phase of M-P-10 move-and-delete import without modifying production code. The
// four hooks follow the order of spec.md section 6.1: staging copy, read-back
// hash verification, database commit, atomic publish. All are nil in production.
type ImportTestHooks struct {
	// AfterStageCopy fails the staging copy (after bytes are written, before fsync).
	AfterStageCopy func() error
	// AfterReadback fails after the staged file was read back and its hash matched.
	AfterReadback func() error
	// BeforeCommit fails inside the import transaction, before it commits.
	BeforeCommit func() error
	// BeforePublish fails after the commit, before the staged file is renamed
	// into its final path.
	BeforePublish func() error
}

// stageHooks adapts the import hooks to the files package's staging hooks.
func (h *ImportTestHooks) stageHooks() *files.StageHooks {
	if h == nil || (h.AfterStageCopy == nil && h.AfterReadback == nil) {
		return nil
	}
	return &files.StageHooks{AfterCopy: h.AfterStageCopy, AfterReadback: h.AfterReadback}
}

// ImportDeps configures import.* operation dependencies.
type ImportDeps struct {
	CommonDeps
	Papers            *library.Store
	Jobs              JobBackend
	Bus               *event.Bus
	ShortWait         time.Duration
	Clipboard         ClipboardReader
	AllowedImportDirs []string
	FilenameTemplate  func(context.Context) string
	TestHooks         *ImportTestHooks
}

// ImportFileIn imports one or more local PDF or bibliography files/directories atomically (M-P-10).
type ImportFileIn struct {
	WriteOpts
	Path         string   `json:"path,omitzero" armari:"localPath" jsonschema:"Local PDF or bibliography file or directory path"`
	Paths        []string `json:"paths,omitzero" armari:"localPath" jsonschema:"Batch of local PDF or bibliography file or directory paths"`
	LinkMode     string   `json:"linkMode,omitzero" jsonschema:"Storage mode: managed or linked (default managed)"`
	MoveSource   bool     `json:"moveSource,omitzero" jsonschema:"Delete source file only after transaction commit, receipt save, and atomic publish (managed mode only)"`
	Private      bool     `json:"private,omitzero" jsonschema:"Mark imported paper private"`
	CollectionID string   `json:"collectionId,omitzero" jsonschema:"Optional target collection ID"`
	Tags         []string `json:"tags,omitzero" jsonschema:"Optional tags to attach"`
}

// ImportItemView reports the outcome of importing a single item.
type ImportItemView struct {
	Source            string `json:"source"`
	Outcome           string `json:"outcome"` // imported, duplicate, failed
	PaperID           string `json:"paperId,omitzero"`
	AttachmentID      string `json:"attachmentId,omitzero"`
	Duplicate         bool   `json:"duplicate,omitzero"`
	PossibleDuplicate bool   `json:"possibleDuplicate,omitzero"`
	SourceDeleted     *bool  `json:"sourceDeleted,omitzero"`
	SourceKeptReason  string `json:"sourceKeptReason,omitzero"`
	Error             string `json:"error,omitzero"`
	// AttachmentError explains why a PDF named by a created bibliography entry
	// could not be attached.
	AttachmentError string `json:"attachmentError,omitzero"`
}

// ImportResultOut summarizes a file, bibliography, or text import operation.
type ImportResultOut struct {
	Items      []ImportItemView `json:"items"`
	Imported   int              `json:"imported"`
	Duplicates int              `json:"duplicates"`
	Failed     int              `json:"failed"`
	PaperID    string           `json:"paperId,omitzero"`
	QueuedJobs []model.Job      `json:"queuedJobs,omitzero"`
}

// ImportIdentifierIn imports a paper by DOI, arXiv or PubMed identifier/URL.
type ImportIdentifierIn struct {
	WriteOpts
	Identifier   string   `json:"identifier" jsonschema:"DOI, arXiv ID, PMID (PMID: 123) or their URLs"`
	Private      bool     `json:"private,omitzero" jsonschema:"Mark imported paper private"`
	CollectionID string   `json:"collectionId,omitzero" jsonschema:"Optional target collection ID"`
	Tags         []string `json:"tags,omitzero" jsonschema:"Optional tags to attach"`
}

// ImportIdentifierOut returns the created or matched duplicate paper.
type ImportIdentifierOut struct {
	Paper      PaperGetOut `json:"paper"`
	Duplicate  bool        `json:"duplicate,omitzero"`
	QueuedJobs []model.Job `json:"queuedJobs,omitzero"`
}

// ImportBibliographyIn imports BibTeX, RIS, EndNote or CSL-JSON from text content or a local file path.
type ImportBibliographyIn struct {
	WriteOpts
	Path                 string   `json:"path,omitzero" armari:"localPath" jsonschema:"Local bibliography file path"`
	Content              string   `json:"content,omitzero" jsonschema:"Raw BibTeX, RIS, EndNote tagged, or CSL-JSON text"`
	Format               string   `json:"format,omitzero" jsonschema:"Optional format hint: bibtex, ris, endnote, csl-json, or auto"`
	LinkMode             string   `json:"linkMode,omitzero" jsonschema:"Storage mode for PDFs named by the BibTeX file field of a local file: managed or linked (default managed)"`
	PreserveCitationKeys bool     `json:"preserveCitationKeys,omitzero" jsonschema:"Preserve parsed citation keys when unique"`
	Private              bool     `json:"private,omitzero" jsonschema:"Mark imported papers private"`
	CollectionID         string   `json:"collectionId,omitzero" jsonschema:"Optional target collection ID"`
	Tags                 []string `json:"tags,omitzero" jsonschema:"Optional tags to attach"`
}

// ImportTextIn parses and imports free-form pasted text (bibliography or identifiers).
type ImportTextIn struct {
	WriteOpts
	Text         string   `json:"text" jsonschema:"Pasted DOI, arXiv URL/ID, PMID, BibTeX, RIS, EndNote, or CSL-JSON text"`
	Private      bool     `json:"private,omitzero" jsonschema:"Mark imported papers private"`
	CollectionID string   `json:"collectionId,omitzero" jsonschema:"Optional target collection ID"`
	Tags         []string `json:"tags,omitzero" jsonschema:"Optional tags to attach"`
}

// ImportClipboardIn reads text or file paths from the host clipboard and imports them.
type ImportClipboardIn struct {
	WriteOpts
	Private      bool     `json:"private,omitzero" jsonschema:"Mark imported papers private"`
	CollectionID string   `json:"collectionId,omitzero" jsonschema:"Optional target collection ID"`
	Tags         []string `json:"tags,omitzero" jsonschema:"Optional tags to attach"`
}

// RegisterImport registers import.* operations on r.
func RegisterImport(r *op.Registry, deps ImportDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "import.file",
		Description: "Import local PDF files into the library with SHA-256 readback, atomic DB/job/receipt commit, and moveSource safety.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "import_file",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ImportFileIn) (ImportResultOut, error) {
		return handleImportFile(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "import.identifier",
		Description: "Import a paper by DOI, arXiv ID or PMID with ambiguity detection and atomic draft+job creation (A-15, E-05).",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "import_identifier",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ImportIdentifierIn) (ImportIdentifierOut, error) {
		return handleImportIdentifier(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "import.bibliography",
		Description: "Import BibTeX, RIS, EndNote or CSL-JSON bibliography content or a local file, attaching the PDFs a local BibTeX file names.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ImportBibliographyIn) (ImportResultOut, error) {
		return handleImportBibliography(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "import.text",
		Description: "Parse pasted BibTeX/RIS/CSL-JSON or extracted identifiers and import into the library.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ImportTextIn) (ImportResultOut, error) {
		return handleImportText(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "import.clipboard",
		Description: "Read plain text from the host OS clipboard and import recognized bibliography or identifiers.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNeedsHost),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonNeedsHost),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in ImportClipboardIn) (ImportResultOut, error) {
		return handleImportClipboard(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return op.Register(r, op.Spec{
		Name:        "import.zotero",
		Description: "Preview or import a Zotero 7 SQLite database or Zotero/Paperlib CSV library into Armari as a cancelable background job.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "import_zotero",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		LongRunning:    true,
		ShortWait:      shortWait,
	}, func(ctx context.Context, caller op.Caller, in ImportZoteroIn) (op.AsyncOutcome[ImportZoteroOut], error) {
		return handleImportZotero(ctx, deps, caller, in)
	})
}

func requireImportStores(deps ImportDeps, caller op.Caller, wantPrivate bool) (*library.Store, error) {
	if deps.Papers == nil {
		return nil, errs.New(errs.CodeUnavailable, "library store is not configured").WithCommitState(errs.CommitNotCommitted)
	}
	if wantPrivate && (caller.IsRemote() || !caller.CanSeePrivate()) {
		return nil, errs.New(errs.CodePolicyDenied, "caller cannot mark imported papers private").WithCommitState(errs.CommitNotCommitted)
	}
	return deps.Papers, nil
}

func buildUserTags(names []string) []model.Tag {
	clean := normalizeTagNames(names)
	out := make([]model.Tag, 0, len(clean))
	for _, n := range clean {
		out = append(out, model.Tag{Name: n, Source: "user"})
	}
	return out
}

func isBibliographyFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".bib", ".bibtex", ".ris", ".enw", ".csl", ".csljson", ".json":
		return true
	default:
		return false
	}
}

type collectedImportTargets struct {
	pdfs []string
	bibs []string
}

func collectTargetImportPaths(caller op.Caller, single string, many []string, allowedDirs []string) (collectedImportTargets, error) {
	if err := checkLocalFileReadAllowed(caller); err != nil {
		return collectedImportTargets{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	var inputs []string
	if strings.TrimSpace(single) != "" {
		inputs = append(inputs, single)
	}
	inputs = append(inputs, many...)
	if len(inputs) == 0 {
		return collectedImportTargets{}, errs.New(errs.CodeInvalidArgument, "path or paths is required").WithCommitState(errs.CommitNotCommitted)
	}

	var out collectedImportTargets
	seen := map[string]bool{}
	addFile := func(checked string) {
		if seen[checked] {
			return
		}
		seen[checked] = true
		if isBibliographyFilename(checked) {
			out.bibs = append(out.bibs, checked)
		} else {
			out.pdfs = append(out.pdfs, checked)
		}
	}

	for _, p := range inputs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		absPath, err := filepath.Abs(trimmed)
		if err != nil {
			return collectedImportTargets{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid path %q: %v", p, err)).WithCommitState(errs.CommitNotCommitted)
		}
		realPath, err := filepath.EvalSymlinks(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return collectedImportTargets{}, errs.New(errs.CodeNotFound, fmt.Sprintf("file %q not found", p)).WithCommitState(errs.CommitNotCommitted)
			}
			return collectedImportTargets{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve path %q: %v", p, err)).WithCommitState(errs.CommitNotCommitted)
		}
		info, err := os.Stat(realPath)
		if err != nil {
			return collectedImportTargets{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat path %q: %v", p, err)).WithCommitState(errs.CommitNotCommitted)
		}
		if info.IsDir() {
			// Authorize directory root BEFORE walking child entries.
			authDir, dirErr := resolveLocalImportDir(caller, trimmed, allowedDirs)
			if dirErr != nil {
				return collectedImportTargets{}, errs.FromError(dirErr).WithCommitState(errs.CommitNotCommitted)
			}
			var found []string
			walkErr := filepath.WalkDir(authDir, func(wp string, d fs.DirEntry, wErr error) error {
				if wErr != nil {
					return wErr
				}
				if d.IsDir() {
					return nil
				}
				ext := strings.ToLower(filepath.Ext(d.Name()))
				if ext == ".pdf" || isBibliographyFilename(d.Name()) {
					found = append(found, wp)
				}
				return nil
			})
			if walkErr != nil {
				return collectedImportTargets{}, errs.Wrap(errs.CodeInternal, "walk directory", walkErr).WithCommitState(errs.CommitNotCommitted)
			}
			sort.Strings(found)
			for _, f := range found {
				checked, err := resolveLocalImportPath(caller, f, allowedDirs)
				if err != nil {
					return collectedImportTargets{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
				}
				addFile(checked)
			}
			continue
		}
		checked, err := resolveLocalImportPath(caller, realPath, allowedDirs)
		if err != nil {
			return collectedImportTargets{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		addFile(checked)
	}
	if len(out.pdfs) == 0 && len(out.bibs) == 0 {
		return collectedImportTargets{}, errs.New(errs.CodeInvalidArgument, "no importable files found").WithCommitState(errs.CommitNotCommitted)
	}
	return out, nil
}

func checkActiveSHA256MatchesTx(ctx context.Context, tx *sql.Tx, sha string, allowPrivate bool) ([]string, error) {
	privClause := ""
	if !allowPrivate {
		privClause = " AND p.private = 0"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT p.id
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.sha256 = ? AND p.deleted_at IS NULL`+privClause+`
		ORDER BY p.added_at ASC, p.seq ASC
		LIMIT 10
	`, sha)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "check sha256 duplicate", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan sha256 duplicate", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func batchChildRequestID(parentRequestID, kind, resolvedPath string) string {
	if strings.TrimSpace(parentRequestID) == "" {
		return ""
	}
	return fmt.Sprintf("%s#%s:%s", parentRequestID, kind, resolvedPath)
}

func importSingleLocalPDF(
	ctx context.Context,
	deps ImportDeps,
	caller op.Caller,
	resolvedPath string,
	in ImportFileIn,
	requestID string,
	hashInput any,
) (ImportResultOut, error) {
	libStore := deps.Papers
	runner, err := deps.txRunner()
	if err != nil {
		return ImportResultOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	receipts := deps.receiptStore(runner)
	linkMode := strings.TrimSpace(in.LinkMode)
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	if linkMode != model.LinkManaged && linkMode != model.LinkLinked {
		return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported linkMode %q", in.LinkMode)).WithCommitState(errs.CommitNotCommitted)
	}
	if in.MoveSource && linkMode != model.LinkManaged {
		return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, "moveSource requires managed linkMode").WithCommitState(errs.CommitNotCommitted)
	}

	if cached, ok, _, _, lErr := lookupExistingReceipt[ImportResultOut](ctx, deps.CommonDeps, caller, "import.file", requestID, hashInput); lErr != nil {
		return ImportResultOut{}, lErr
	} else if ok {
		return cached, nil
	}

	inputHash, err := op.CanonicalHash(hashInput)
	if err != nil {
		return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "hash import input", err).WithCommitState(errs.CommitNotCommitted)
	}
	reqKey := op.ReceiptKey{
		LibraryID: caller.LibraryID,
		OpName:    "import.file",
		Principal: caller.Principal,
		RequestID: strings.TrimSpace(requestID),
	}

	pidObj, pidErr := uuid.NewV7()
	if pidErr != nil {
		return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "generate paper id", pidErr).WithCommitState(errs.CommitNotCommitted)
	}
	paperID := pidObj.String()
	base := filepath.Base(resolvedPath)
	draftTitle := strings.TrimSuffix(base, filepath.Ext(base))
	if draftTitle == "" {
		draftTitle = base
	}
	var tmpl string
	if deps.FilenameTemplate != nil {
		tmpl = deps.FilenameTemplate(ctx)
	}
	nowMs := deps.nowMilli()

	// Hold the library-root guard from reading the root until the source is
	// deleted, so a root migration cannot snapshot the old root in between.
	if deps.DB != nil {
		defer deps.DB.RLockLibraryRoot()()
	}
	libDir := deps.libraryDir(ctx)
	staged, err := files.StageAttachment(libDir, files.ImportOptions{
		PaperID:    paperID,
		Role:       files.RoleMain,
		LinkMode:   linkMode,
		SourcePath: resolvedPath,
		Meta: files.NameMeta{
			Title:    draftTitle,
			Fallback: draftTitle,
		},
		Template: tmpl,
		AddedAt:  nowMs,
	}, deps.TestHooks.stageHooks())
	if err != nil {
		return ImportResultOut{}, errs.FromError(mapDomainError(err)).WithCommitState(errs.CommitNotCommitted)
	}
	att, info := staged.Att, staged.Info

	// The managed copy stays under its pending name until the transaction has
	// committed (spec.md section 6.1); every exit before that discards it.
	committed := false
	isDup := false
	defer func() {
		if !committed || isDup {
			staged.Discard(libDir)
		}
	}()

	var (
		out         ImportResultOut
		resPaperID  string
		jobs        []model.Job
		replayedOut *ImportResultOut
		origin      = callerOrigin(caller)
	)

	if err := runner.WithTx(ctx, func(tx *sql.Tx) error {
		if reqKey.RequestID != "" {
			rec, lErr := receipts.LookupTx(ctx, tx, reqKey)
			if lErr != nil {
				return lErr
			}
			if rec != nil && (rec.ExpiresAt == 0 || rec.ExpiresAt > nowMs) {
				if rec.InputHash != inputHash {
					return errs.New(errs.CodeRequestIDConflict, "requestId already used with different input parameters").
						WithCommitState(errs.CommitNotCommitted)
				}
				var decoded ImportResultOut
				if uErr := json.Unmarshal(rec.ResultJSON, &decoded); uErr != nil {
					return errs.Wrap(errs.CodeInternal, "decode import.file receipt", uErr)
				}
				replayedOut = &decoded
				return nil
			}
		}

		// Filter visibility (private = 0) in SQL BEFORE ambiguity check.
		dupIDs, err := checkActiveSHA256MatchesTx(ctx, tx, att.SHA256, caller.CanSeePrivate())
		if err != nil {
			return err
		}
		if len(dupIDs) > 1 {
			return errs.New(errs.CodeAmbiguousSelector, "duplicate attachment sha256 matches multiple active papers").
				WithDetail("candidateIds", dupIDs).
				WithCommitState(errs.CommitNotCommitted)
		}
		if len(dupIDs) == 1 {
			resPaperID = dupIDs[0]
			isDup = true
			out = ImportResultOut{
				Items: []ImportItemView{{
					Source:    resolvedPath,
					Outcome:   string(importer.OutcomeDuplicate),
					PaperID:   resPaperID,
					Duplicate: true,
				}},
				Duplicates: 1,
				PaperID:    resPaperID,
			}
			return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, out)
		}

		var cols []string
		if cid := strings.TrimSpace(in.CollectionID); cid != "" {
			cols = []string{cid}
		}
		effectivePrivate, err := resolvePrivateFromCollectionsTx(ctx, tx, caller, in.Private, cols)
		if err != nil {
			return err
		}
		paper := model.Paper{
			ID:          paperID,
			Status:      model.StatusDraft,
			Type:        "article",
			Title:       draftTitle,
			Private:     effectivePrivate,
			AddedAt:     nowMs,
			UpdatedAt:   nowMs,
			Tags:        buildUserTags(in.Tags),
			Collections: cols,
		}
		if err := libStore.CreatePaperWithOriginTx(ctx, tx, &paper, origin); err != nil {
			return mapDomainError(err)
		}
		if origin != "user" {
			if len(in.Tags) > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET origin = ? WHERE paper_id = ?`, origin, paperID); err != nil {
					return errs.Wrap(errs.CodeInternal, "record paper tag origin", err)
				}
			}
			if len(cols) > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE collection_papers SET origin = ? WHERE paper_id = ?`, origin, paperID); err != nil {
					return errs.Wrap(errs.CodeInternal, "record collection origin", err)
				}
			}
		}
		if err := files.InsertAttachmentTx(ctx, tx, *att); err != nil {
			return mapDomainError(err)
		}

		identifyPayload, err := json.Marshal(struct {
			PaperID      string `json:"paper_id"`
			AttachmentID string `json:"attachment_id"`
			SHA256       string `json:"sha256"`
			Filename     string `json:"filename,omitempty"`
		}{
			PaperID:      paperID,
			AttachmentID: att.ID,
			SHA256:       att.SHA256,
			Filename:     base,
		})
		if err != nil {
			return errs.Wrap(errs.CodeInternal, "marshal identify payload", err)
		}
		parsePayload, err := json.Marshal(struct {
			PaperID      string `json:"paper_id"`
			AttachmentID string `json:"attachment_id"`
			SHA256       string `json:"sha256"`
		}{
			PaperID:      paperID,
			AttachmentID: att.ID,
			SHA256:       att.SHA256,
		})
		if err != nil {
			return errs.Wrap(errs.CodeInternal, "marshal parse payload", err)
		}

		if j, ok, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
			Kind:      model.JobIdentify,
			PaperID:   paperID,
			Payload:   identifyPayload,
			DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobIdentify, paperID, att.SHA256),
		}); err != nil {
			return err
		} else if ok {
			jobs = append(jobs, j)
		}
		if j, ok, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
			Kind:      model.JobParseBuiltin,
			PaperID:   paperID,
			Payload:   parsePayload,
			DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobParseBuiltin, paperID, att.SHA256),
		}); err != nil {
			return err
		} else if ok {
			jobs = append(jobs, j)
		}

		if deps.TestHooks != nil && deps.TestHooks.BeforeCommit != nil {
			if hErr := deps.TestHooks.BeforeCommit(); hErr != nil {
				return errs.FromError(hErr).WithCommitState(errs.CommitNotCommitted)
			}
		}

		resPaperID = paperID
		out = ImportResultOut{
			Items: []ImportItemView{{
				Source:       resolvedPath,
				Outcome:      string(importer.OutcomeCreated),
				PaperID:      resPaperID,
				AttachmentID: att.ID,
			}},
			Imported:   1,
			PaperID:    resPaperID,
			QueuedJobs: jobs,
		}
		return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, out)
	}); err != nil {
		return ImportResultOut{}, errs.FromError(err)
	}

	if replayedOut != nil {
		isDup = true
		return *replayedOut, nil
	}
	if isDup {
		return out, nil
	}

	committed = true

	// Publish the staged copy under its final name. A failure here leaves the
	// committed row and the verified pending file; the next file check completes
	// the rename. The source is never deleted in that case.
	var publishErr error
	if deps.TestHooks != nil && deps.TestHooks.BeforePublish != nil {
		publishErr = deps.TestHooks.BeforePublish()
	}
	if publishErr == nil {
		publishErr = staged.Publish()
	}
	if publishErr != nil {
		deps.publishPaper(resPaperID)
		return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "publish managed file after commit (the file check will complete it)", publishErr).WithCommitState(errs.CommitCommitted)
	}

	if linkMode == model.LinkManaged && in.MoveSource && len(out.Items) > 0 {
		deleted, reason, rmErr := files.VerifyAndRemoveSource(resolvedPath, info.SourceSize, info.SourceMTimeNano, info.SHA256)
		if rmErr != nil {
			return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "verify/remove source file after commit", rmErr).WithCommitState(errs.CommitCommitted)
		}
		out.Items[0].SourceDeleted = &deleted
		out.Items[0].SourceKeptReason = reason
	}

	deps.publishPaper(resPaperID)
	if len(jobs) > 0 {
		jids := make([]string, 0, len(jobs))
		for _, j := range jobs {
			jids = append(jids, j.ID)
		}
		deps.publishJob(jids...)
	}
	return out, nil
}

func handleImportFile(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportFileIn) (ImportResultOut, error) {
	if _, err := requireImportStores(deps, caller, in.Private); err != nil {
		return ImportResultOut{}, err
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	// Check parent receipt BEFORE resolving local file/directory paths on disk.
	if cached, ok, reqKey, inputHash, err := lookupExistingReceipt[ImportResultOut](ctx, deps.CommonDeps, caller, "import.file", in.RequestID, hashIn); err != nil {
		return ImportResultOut{}, err
	} else if ok {
		return cached, nil
	} else {
		targets, err := collectTargetImportPaths(caller, in.Path, in.Paths, deps.AllowedImportDirs)
		if err != nil {
			return ImportResultOut{}, err
		}
		if len(targets.pdfs) == 1 && len(targets.bibs) == 0 {
			return importSingleLocalPDF(ctx, deps, caller, targets.pdfs[0], in, in.RequestID, hashIn)
		}

		var combined ImportResultOut
		for _, target := range targets.pdfs {
			if err := ctx.Err(); err != nil {
				return ImportResultOut{}, errs.Wrap(errs.CodeCanceled, "import interrupted", err)
			}
			itemReqID := batchChildRequestID(in.RequestID, "pdf", target)
			singleIn := ImportFileIn{
				Path:         target,
				LinkMode:     in.LinkMode,
				MoveSource:   in.MoveSource,
				Private:      in.Private,
				CollectionID: in.CollectionID,
				Tags:         in.Tags,
			}
			sub, err := importSingleLocalPDF(ctx, deps, caller, target, singleIn, itemReqID, singleIn)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					return ImportResultOut{}, errs.FromError(err)
				}
				combined.Failed++
				combined.Items = append(combined.Items, ImportItemView{
					Source:  target,
					Outcome: string(importer.OutcomeFailed),
					Error:   err.Error(),
				})
				continue
			}
			combined.Imported += sub.Imported
			combined.Duplicates += sub.Duplicates
			combined.Items = append(combined.Items, sub.Items...)
			combined.QueuedJobs = append(combined.QueuedJobs, sub.QueuedJobs...)
		}
		for _, bibPath := range targets.bibs {
			if err := ctx.Err(); err != nil {
				return ImportResultOut{}, errs.Wrap(errs.CodeCanceled, "import interrupted", err)
			}
			itemReqID := batchChildRequestID(in.RequestID, "bib", bibPath)
			sub, err := handleImportBibliography(ctx, deps, caller, ImportBibliographyIn{
				WriteOpts:    WriteOpts{RequestID: itemReqID},
				Path:         bibPath,
				LinkMode:     in.LinkMode,
				Private:      in.Private,
				CollectionID: in.CollectionID,
				Tags:         in.Tags,
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					return ImportResultOut{}, errs.FromError(err)
				}
				combined.Failed++
				combined.Items = append(combined.Items, ImportItemView{
					Source:  bibPath,
					Outcome: string(importer.OutcomeFailed),
					Error:   err.Error(),
				})
				continue
			}
			combined.Imported += sub.Imported
			combined.Duplicates += sub.Duplicates
			combined.Failed += sub.Failed
			combined.Items = append(combined.Items, sub.Items...)
			combined.QueuedJobs = append(combined.QueuedJobs, sub.QueuedJobs...)
		}
		if len(combined.Items) > 0 && combined.Items[0].PaperID != "" {
			combined.PaperID = combined.Items[0].PaperID
		}
		if reqKey.RequestID != "" {
			if runner, rErr := deps.txRunner(); rErr == nil {
				if recErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
					return recordReceiptInTx(ctx, deps.CommonDeps, runner, tx, reqKey, inputHash, combined)
				}); recErr != nil {
					return ImportResultOut{}, recErr
				}
			}
		}
		return combined, nil
	}
}

func findActivePapersByIdentifierTx(ctx context.Context, tx *sql.Tx, parsed importer.ParsedIdentifier, allowPrivate bool) ([]string, error) {
	privClause := ""
	if !allowPrivate {
		privClause = " AND private = 0"
	}
	seen := map[string]bool{}
	var matches []string
	addQuery := func(sqlStr, arg string) error {
		if arg == "" {
			return nil
		}
		rows, err := tx.QueryContext(ctx, sqlStr, arg)
		if err != nil {
			return errs.Wrap(errs.CodeInternal, "lookup identifier duplicate", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return errs.Wrap(errs.CodeInternal, "scan identifier match", err)
			}
			if !seen[id] {
				seen[id] = true
				matches = append(matches, id)
			}
		}
		return rows.Err()
	}
	if err := addQuery(`SELECT id FROM papers WHERE doi = ? AND deleted_at IS NULL`+privClause+` ORDER BY added_at ASC, seq ASC LIMIT 10`, parsed.DOI); err != nil {
		return nil, err
	}
	if err := addQuery(`SELECT id FROM papers WHERE arxiv_id = ? AND deleted_at IS NULL`+privClause+` ORDER BY added_at ASC, seq ASC LIMIT 10`, parsed.ArXivID); err != nil {
		return nil, err
	}
	if err := addQuery(`SELECT id FROM papers WHERE pmid = ? AND deleted_at IS NULL`+privClause+` ORDER BY added_at ASC, seq ASC LIMIT 10`, parsed.PMID); err != nil {
		return nil, err
	}
	return matches, nil
}

func validateMCPIdentifierInput(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("identifier is required")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		u, err := url.Parse(s)
		if err != nil {
			return errors.New("import_identifier only accepts plain DOI, arXiv or PubMed identifiers")
		}
		host := strings.ToLower(u.Hostname())
		if (host != "doi.org" && host != "dx.doi.org" && host != "arxiv.org" && host != "export.arxiv.org" && host != "pubmed.ncbi.nlm.nih.gov") ||
			u.RawQuery != "" || u.Fragment != "" {
			return errors.New("import_identifier only accepts DOI, arXiv or PubMed identifiers, not arbitrary publisher URLs")
		}
	}
	return nil
}

func importParsedIdentifierTx(
	ctx context.Context,
	deps ImportDeps,
	tx *sql.Tx,
	caller op.Caller,
	parsed importer.ParsedIdentifier,
	private bool,
	collectionID string,
	tags []string,
) (paperID string, duplicate bool, jobs []model.Job, err error) {
	dupIDs, err := findActivePapersByIdentifierTx(ctx, tx, parsed, caller.CanSeePrivate())
	if err != nil {
		return "", false, nil, err
	}
	if len(dupIDs) > 1 {
		return "", false, nil, errs.New(errs.CodeAmbiguousSelector, "identifier matched multiple active papers").
			WithDetail("candidateIds", dupIDs).
			WithCommitState(errs.CommitNotCommitted)
	}
	if len(dupIDs) == 1 {
		return dupIDs[0], true, nil, nil
	}

	title := parsed.Raw
	if title == "" {
		title = parsed.DOI
		if title == "" {
			title = parsed.ArXivID
		}
	}
	var extra map[string]any
	if parsed.ArXivVersion != "" {
		extra = map[string]any{"arxiv_version": parsed.ArXivVersion}
	}
	var cols []string
	if cid := strings.TrimSpace(collectionID); cid != "" {
		cols = []string{cid}
	}
	effectivePrivate, err := resolvePrivateFromCollectionsTx(ctx, tx, caller, private, cols)
	if err != nil {
		return "", false, nil, err
	}
	nowMs := deps.nowMilli()
	paper := model.Paper{
		Status:      model.StatusDraft,
		Type:        "article",
		Title:       title,
		DOI:         parsed.DOI,
		ArXivID:     parsed.ArXivID,
		PMID:        parsed.PMID,
		Private:     effectivePrivate,
		AddedAt:     nowMs,
		UpdatedAt:   nowMs,
		Tags:        buildUserTags(tags),
		Collections: cols,
		Extra:       extra,
	}
	if err := deps.Papers.CreatePaperWithOriginTx(ctx, tx, &paper, callerOrigin(caller)); err != nil {
		return "", false, nil, mapDomainError(err)
	}
	if origin := callerOrigin(caller); origin != "user" {
		if len(tags) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET origin = ? WHERE paper_id = ?`, origin, paper.ID); err != nil {
				return "", false, nil, errs.Wrap(errs.CodeInternal, "record paper tag origin", err)
			}
		}
		if len(cols) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE collection_papers SET origin = ? WHERE paper_id = ?`, origin, paper.ID); err != nil {
				return "", false, nil, errs.Wrap(errs.CodeInternal, "record collection origin", err)
			}
		}
	}

	scrapePayload, err := json.Marshal(struct {
		PaperID string `json:"paper_id"`
		DOI     string `json:"doi,omitempty"`
		ArXivID string `json:"arxiv_id,omitempty"`
	}{
		PaperID: paper.ID,
		DOI:     parsed.DOI,
		ArXivID: parsed.ArXivID,
	})
	if err != nil {
		return "", false, nil, errs.Wrap(errs.CodeInternal, "marshal scrape payload", err)
	}
	if j, ok, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
		Kind:      model.JobScrape,
		PaperID:   paper.ID,
		Payload:   scrapePayload,
		DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobScrape, paper.ID, parsed.DedupeKeyPart()),
	}); err != nil {
		return "", false, nil, err
	} else if ok {
		jobs = append(jobs, j)
	}

	if err := deps.enqueueRematchRefsTx(ctx, tx); err != nil {
		return "", false, nil, err
	}
	return paper.ID, false, jobs, nil
}

func handleImportIdentifier(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportIdentifierIn) (ImportIdentifierOut, error) {
	if _, err := requireImportStores(deps, caller, in.Private); err != nil {
		return ImportIdentifierOut{}, err
	}
	if caller.Transport == op.TransportMCPStdio || caller.Transport == op.TransportMCPHTTP {
		if err := validateMCPIdentifierInput(in.Identifier); err != nil {
			return ImportIdentifierOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
		}
	}
	parsed, err := importer.ParseIdentifier(in.Identifier)
	if err != nil {
		return ImportIdentifierOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
	}
	// Privacy gate: check identifier lookup policy unless already local duplicate?
	// Check privacy before queuing outbound network scrape jobs if not private paper;
	// private papers cannot scrape anyway.
	if !in.Private {
		if pErr := deps.checkPrivacy(privacy.RequestMeta{Kind: privacy.KindScrapeIdentifier}, nil); pErr != nil {
			return ImportIdentifierOut{}, errs.FromError(pErr).WithCommitState(errs.CommitNotCommitted)
		}
	}

	type identRef struct {
		PaperID    string      `json:"paperId"`
		Duplicate  bool        `json:"duplicate,omitzero"`
		QueuedJobs []model.Job `json:"queuedJobs,omitzero"`
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	return runProjectedWrite(ctx, deps.CommonDeps, caller, "import.identifier", in.RequestID, hashIn,
		func(tx *sql.Tx) (identRef, error) {
			pid, dup, jobs, err := importParsedIdentifierTx(ctx, deps, tx, caller, parsed, in.Private, in.CollectionID, in.Tags)
			if err != nil {
				return identRef{}, err
			}
			return identRef{PaperID: pid, Duplicate: dup, QueuedJobs: jobs}, nil
		},
		func(ctx context.Context, ref identRef, replayed bool) (ImportIdentifierOut, error) {
			if !replayed && !ref.Duplicate {
				deps.publishPaper(ref.PaperID)
				if len(ref.QueuedJobs) > 0 {
					jids := make([]string, 0, len(ref.QueuedJobs))
					for _, j := range ref.QueuedJobs {
						jids = append(jids, j.ID)
					}
					deps.publishJob(jids...)
				}
			}
			paper, err := loadPaperGetOutInReadTx(ctx, deps.DB, deps.libraryDir(ctx), caller, ref.PaperID, false)
			if err != nil {
				return ImportIdentifierOut{}, err
			}
			return ImportIdentifierOut{
				Paper:      paper,
				Duplicate:  ref.Duplicate,
				QueuedJobs: ref.QueuedJobs,
			}, nil
		},
	)
}

func importBibBatch(
	ctx context.Context,
	deps ImportDeps,
	caller op.Caller,
	opName string,
	requestID string,
	hashInput any,
	batch importer.ParsedBibBatch,
	preserveKeys bool,
	private bool,
	collectionID string,
	tags []string,
) (ImportResultOut, error) {
	type bibRef struct {
		Result    ImportResultOut `json:"result"`
		NotifyIDs []string        `json:"notifyIds"`
	}

	return runProjectedWrite(ctx, deps.CommonDeps, caller, opName, requestID, hashInput,
		func(tx *sql.Tx) (bibRef, error) {
			var (
				res       ImportResultOut
				notifyIDs []string
				cols      []string
			)
			if cid := strings.TrimSpace(collectionID); cid != "" {
				cols = []string{cid}
			}
			effectivePrivate, err := resolvePrivateFromCollectionsTx(ctx, tx, caller, private, cols)
			if err != nil {
				return bibRef{}, err
			}
			userTags := buildUserTags(tags)
			usedKeys := map[string]bool{}
			seenDOIs := map[string][]string{}
			seenArXiv := map[string][]string{}
			nowMs := deps.nowMilli()
			origin := callerOrigin(caller)

			for _, parseErr := range batch.Errors {
				src := parseErr.Key
				if src == "" {
					src = fmt.Sprintf("record#%d", parseErr.Index+1)
				}
				res.Failed++
				res.Items = append(res.Items, ImportItemView{
					Source:  src,
					Outcome: string(importer.OutcomeFailed),
					Error:   parseErr.Error(),
				})
			}

			for _, entry := range batch.Entries {
				p := entry.Paper
				p.Private = effectivePrivate
				p.Collections = cols
				if len(userTags) > 0 {
					p.Tags = append(p.Tags, userTags...)
				}
				p.AddedAt = nowMs
				p.UpdatedAt = nowMs

				// Resolve DOI/arXiv matches with SQL visibility filtering
				// and fail ambiguous matches instead of writing guessed extra.duplicate_of.
				dupSet := map[string]bool{}
				addDup := func(id string) {
					if id != "" {
						dupSet[id] = true
					}
				}
				if normDOI, ok := ident.NormalizeDOI(p.DOI); ok {
					for _, prev := range seenDOIs[normDOI] {
						addDup(prev)
					}
					matches, err := findActivePapersByIdentifierTx(ctx, tx, importer.ParsedIdentifier{DOI: normDOI}, caller.CanSeePrivate())
					if err != nil {
						return bibRef{}, err
					}
					for _, m := range matches {
						addDup(m)
					}
				}
				if normAx, _, ok := ident.NormalizeArXiv(p.ArXivID); ok {
					for _, prev := range seenArXiv[normAx] {
						addDup(prev)
					}
					matches, err := findActivePapersByIdentifierTx(ctx, tx, importer.ParsedIdentifier{ArXivID: normAx}, caller.CanSeePrivate())
					if err != nil {
						return bibRef{}, err
					}
					for _, m := range matches {
						addDup(m)
					}
				}
				if len(dupSet) > 1 {
					res.Failed++
					res.Items = append(res.Items, ImportItemView{
						Source:  entry.Source,
						Outcome: string(importer.OutcomeFailed),
						Error:   fmt.Sprintf("ambiguous identifier match (%d candidate papers); resolve duplicate before importing", len(dupSet)),
					})
					continue
				}
				var possibleDupOf string
				for id := range dupSet {
					possibleDupOf = id
				}
				if possibleDupOf != "" {
					if p.Extra == nil {
						p.Extra = map[string]any{}
					}
					p.Extra["possible_duplicate"] = true
					p.Extra["duplicate_of"] = possibleDupOf
				}

				if entry.Complete {
					p.Status = model.StatusOK
					if preserveKeys && entry.PreferredKey != "" {
						base := entry.PreferredKey
						p.CitationKey = cite.Unique(base, func(cand string) bool {
							if usedKeys[cand] {
								return true
							}
							var dummy int
							return tx.QueryRowContext(ctx, `SELECT 1 FROM papers WHERE citation_key = ? AND deleted_at IS NULL LIMIT 1`, cand).Scan(&dummy) == nil
						})
					} else {
						p.CitationKey = ""
					}
				} else {
					p.Status = model.StatusDraft
					p.CitationKey = ""
				}

				if err := deps.Papers.CreatePaperWithOriginTx(ctx, tx, &p, origin); err != nil {
					return bibRef{}, mapDomainError(err)
				}
				if origin != "user" {
					if len(p.Tags) > 0 {
						if _, err := tx.ExecContext(ctx, `UPDATE paper_tags SET origin = ? WHERE paper_id = ?`, origin, p.ID); err != nil {
							return bibRef{}, errs.Wrap(errs.CodeInternal, "record bib paper tag origin", err)
						}
					}
					if len(cols) > 0 {
						if _, err := tx.ExecContext(ctx, `UPDATE collection_papers SET origin = ? WHERE paper_id = ?`, origin, p.ID); err != nil {
							return bibRef{}, errs.Wrap(errs.CodeInternal, "record bib collection origin", err)
						}
					}
				}
				if p.CitationKey != "" {
					usedKeys[p.CitationKey] = true
				}
				if p.DOI != "" {
					seenDOIs[p.DOI] = append(seenDOIs[p.DOI], p.ID)
				}
				if p.ArXivID != "" {
					seenArXiv[p.ArXivID] = append(seenArXiv[p.ArXivID], p.ID)
				}
				if err := enqueuePaperEmbedTx(ctx, deps.CommonDeps, tx, p.ID); err != nil {
					return bibRef{}, err
				}
				res.Imported++
				notifyIDs = append(notifyIDs, p.ID)
				if res.PaperID == "" {
					res.PaperID = p.ID
				}
				res.Items = append(res.Items, ImportItemView{
					Source:            entry.Source,
					Outcome:           string(importer.OutcomeCreated),
					PaperID:           p.ID,
					PossibleDuplicate: possibleDupOf != "",
				})
			}

			if len(notifyIDs) > 0 {
				if err := deps.enqueueRematchRefsTx(ctx, tx); err != nil {
					return bibRef{}, err
				}
			}
			return bibRef{Result: res, NotifyIDs: notifyIDs}, nil
		},
		func(_ context.Context, ref bibRef, replayed bool) (ImportResultOut, error) {
			if !replayed && len(ref.NotifyIDs) > 0 {
				deps.publishPaper(ref.NotifyIDs...)
			}
			return ref.Result, nil
		},
	)
}

func handleImportBibliography(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportBibliographyIn) (ImportResultOut, error) {
	if _, err := requireImportStores(deps, caller, in.Private); err != nil {
		return ImportResultOut{}, err
	}
	hasPath := strings.TrimSpace(in.Path) != ""
	hasContent := strings.TrimSpace(in.Content) != ""
	if hasPath == hasContent {
		return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, "provide exactly one of path or content").WithCommitState(errs.CommitNotCommitted)
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	// Check receipt BEFORE resolving/reading local bibliography file path.
	if cached, ok, _, _, err := lookupExistingReceipt[ImportResultOut](ctx, deps.CommonDeps, caller, "import.bibliography", in.RequestID, hashIn); err != nil {
		return ImportResultOut{}, err
	} else if ok {
		return cached, nil
	}

	content := in.Content
	filename := ""
	if hasPath {
		resolved, err := resolveLocalImportPath(caller, in.Path, deps.AllowedImportDirs)
		if err != nil {
			return ImportResultOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "read bibliography file", err).WithCommitState(errs.CommitNotCommitted)
		}
		content = string(data)
		filename = resolved
	}

	fmtHint := importer.BibFormat(strings.ToLower(strings.TrimSpace(in.Format)))
	batch, err := importer.ParseBibliography(fmtHint, filename, content, importer.ImportOptions{
		Private:      in.Private,
		CollectionID: in.CollectionID,
	})
	if err != nil {
		return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
	}

	out, err := importBibBatch(ctx, deps, caller, "import.bibliography", in.RequestID, hashIn, batch, in.PreserveCitationKeys, in.Private, in.CollectionID, in.Tags)
	if err != nil || !hasPath {
		return out, err
	}
	attachBibliographyFiles(ctx, deps, caller, in, filepath.Dir(filename), batch, &out)
	return out, nil
}

// attachBibliographyFiles attaches the PDFs named by the entries of a local
// bibliography file to the papers created for them. The first existing PDF of an
// entry becomes its main attachment. Problems are reported per item: the
// metadata import has already been committed.
func attachBibliographyFiles(
	ctx context.Context,
	deps ImportDeps,
	caller op.Caller,
	in ImportBibliographyIn,
	baseDir string,
	batch importer.ParsedBibBatch,
	out *ImportResultOut,
) {
	attDeps := AttachmentDeps{
		CommonDeps:        deps.CommonDeps,
		Papers:            deps.Papers,
		AllowedImportDirs: deps.AllowedImportDirs,
		FilenameTemplate:  deps.FilenameTemplate,
	}
	for i, entry := range batch.Entries {
		// importBibBatch reports parse errors first, then one item per entry.
		idx := len(batch.Errors) + i
		if len(entry.Files) == 0 || idx >= len(out.Items) || out.Items[idx].PaperID == "" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		item := &out.Items[idx]
		role := files.RoleMain
		for _, raw := range entry.Files {
			path, ok := findBibliographyFile(baseDir, raw)
			if !ok {
				item.AttachmentError = fmt.Sprintf("file %q not found", raw)
				continue
			}
			att, err := handleAttachmentImport(ctx, attDeps, caller, AttachmentImportIn{
				WriteOpts: WriteOpts{RequestID: batchChildRequestID(in.RequestID, "bibfile", item.PaperID+":"+path)},
				Selector:  op.Selector{ID: item.PaperID},
				Path:      path,
				Role:      role,
				LinkMode:  in.LinkMode,
			})
			if err != nil {
				item.AttachmentError = err.Error()
				continue
			}
			if role == files.RoleMain {
				item.AttachmentID = att.ID
				role = files.RoleSupplement
			}
		}
	}
}

// findBibliographyFile resolves a path from a BibTeX file field to an existing
// PDF. Relative paths start at the bibliography's directory; Mendeley drops the
// leading slash of absolute paths.
func findBibliographyFile(baseDir, raw string) (string, bool) {
	rel := filepath.FromSlash(raw)
	candidates := []string{rel}
	if !filepath.IsAbs(rel) {
		candidates = []string{filepath.Join(baseDir, rel), string(filepath.Separator) + rel}
	}
	for _, p := range candidates {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var magic [5]byte
		_, err = io.ReadFull(f, magic[:])
		_ = f.Close()
		if err == nil && string(magic[:]) == "%PDF-" {
			return p, true
		}
	}
	return "", false
}

func importTextContent(
	ctx context.Context,
	deps ImportDeps,
	caller op.Caller,
	opName string,
	requestID string,
	hashInput any,
	text string,
	private bool,
	collectionID string,
	tags []string,
) (ImportResultOut, error) {
	if _, err := requireImportStores(deps, caller, private); err != nil {
		return ImportResultOut{}, err
	}
	bibFmt, trimmed, idents, err := importer.ClassifyPastedText(text)
	if err != nil {
		return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, err.Error()).WithCommitState(errs.CommitNotCommitted)
	}
	if bibFmt != "" {
		batch, bErr := importer.ParseBibliography(bibFmt, "", trimmed, importer.ImportOptions{
			Private:      private,
			CollectionID: collectionID,
		})
		if bErr != nil {
			return ImportResultOut{}, errs.New(errs.CodeInvalidArgument, bErr.Error()).WithCommitState(errs.CommitNotCommitted)
		}
		return importBibBatch(ctx, deps, caller, opName, requestID, hashInput, batch, false, private, collectionID, tags)
	}

	type identsRef struct {
		Result    ImportResultOut `json:"result"`
		NotifyIDs []string        `json:"notifyIds"`
		JobIDs    []string        `json:"jobIds"`
	}

	return runProjectedWrite(ctx, deps.CommonDeps, caller, opName, requestID, hashInput,
		func(tx *sql.Tx) (identsRef, error) {
			var ref identsRef
			for _, pid := range idents {
				paperID, dup, jobs, err := importParsedIdentifierTx(ctx, deps, tx, caller, pid, private, collectionID, tags)
				if err != nil {
					return identsRef{}, err
				}
				ref.Result.QueuedJobs = append(ref.Result.QueuedJobs, jobs...)
				for _, j := range jobs {
					ref.JobIDs = append(ref.JobIDs, j.ID)
				}
				if ref.Result.PaperID == "" {
					ref.Result.PaperID = paperID
				}
				if dup {
					ref.Result.Duplicates++
					ref.Result.Items = append(ref.Result.Items, ImportItemView{
						Source:    pid.Raw,
						Outcome:   string(importer.OutcomeDuplicate),
						PaperID:   paperID,
						Duplicate: true,
					})
				} else {
					ref.Result.Imported++
					ref.NotifyIDs = append(ref.NotifyIDs, paperID)
					ref.Result.Items = append(ref.Result.Items, ImportItemView{
						Source:  pid.Raw,
						Outcome: string(importer.OutcomeCreated),
						PaperID: paperID,
					})
				}
			}
			return ref, nil
		},
		func(_ context.Context, ref identsRef, replayed bool) (ImportResultOut, error) {
			if !replayed {
				if len(ref.NotifyIDs) > 0 {
					deps.publishPaper(ref.NotifyIDs...)
				}
				if len(ref.JobIDs) > 0 {
					deps.publishJob(ref.JobIDs...)
				}
			}
			return ref.Result, nil
		},
	)
}

func handleImportText(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportTextIn) (ImportResultOut, error) {
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	return importTextContent(ctx, deps, caller, "import.text", in.RequestID, hashIn, in.Text, in.Private, in.CollectionID, in.Tags)
}

func handleImportClipboard(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportClipboardIn) (ImportResultOut, error) {
	if caller.IsRemote() || !caller.Host.Dialogs || deps.Clipboard == nil {
		return ImportResultOut{}, errs.New(errs.CodeUnsupported, "clipboard import requires local host GUI support").WithCommitState(errs.CommitNotCommitted)
	}
	var cb ClipboardContent
	if fr, ok := deps.Clipboard.(ClipboardFilesReader); ok {
		read, err := fr.ReadClipboard(ctx)
		if err != nil {
			return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "read clipboard content", err).WithCommitState(errs.CommitNotCommitted)
		}
		cb = read
	} else {
		text, err := deps.Clipboard.ReadText(ctx)
		if err != nil {
			return ImportResultOut{}, errs.Wrap(errs.CodeInternal, "read clipboard text", err).WithCommitState(errs.CommitNotCommitted)
		}
		cb.Text = text
	}

	if len(cb.Files) > 0 {
		return handleImportFile(ctx, deps, caller, ImportFileIn{
			WriteOpts:    in.WriteOpts,
			Paths:        cb.Files,
			Private:      in.Private,
			CollectionID: in.CollectionID,
			Tags:         in.Tags,
		})
	}

	hashIn := struct {
		Private      bool     `json:"private"`
		CollectionID string   `json:"collectionId,omitzero"`
		Tags         []string `json:"tags,omitzero"`
		Text         string   `json:"text"`
	}{
		Private:      in.Private,
		CollectionID: in.CollectionID,
		Tags:         in.Tags,
		Text:         cb.Text,
	}
	return importTextContent(ctx, deps, caller, "import.clipboard", in.RequestID, hashIn, cb.Text, in.Private, in.CollectionID, in.Tags)
}
