package ops

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/importer"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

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
