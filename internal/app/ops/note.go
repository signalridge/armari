package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

const maxMarkdownAttachmentBytes = 16 << 20

// NoteDeps configures note.* operation dependencies.
type NoteDeps struct {
	CommonDeps
	Papers *library.Store
}

// NoteItemView represents a note including its owning paper ID.
type NoteItemView struct {
	ID        string `json:"id"`
	PaperID   string `json:"paperId"`
	BodyMD    string `json:"bodyMd"`
	Revision  int64  `json:"revision"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

// NoteListIn lists notes for a visible paper.
type NoteListIn struct {
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
}

// NoteListOut lists ordered notes for a paper.
type NoteListOut struct {
	PaperID string         `json:"paperId"`
	Notes   []NoteItemView `json:"notes"`
}

// NoteGetIn reads a single note by ID.
type NoteGetIn struct {
	ID string `json:"id" jsonschema:"Note ID"`
}

// NoteCreateIn creates a Markdown note on a visible paper.
type NoteCreateIn struct {
	WriteOpts
	Selector op.Selector `json:"selector" jsonschema:"Target visible paper selector"`
	BodyMD   string      `json:"bodyMd" jsonschema:"Markdown note content"`
}

// NoteUpdateIn updates a note's Markdown body with optimistic locking.
type NoteUpdateIn struct {
	op.WriteMeta
	ID     string `json:"id" jsonschema:"Note ID"`
	BodyMD string `json:"bodyMd" jsonschema:"Updated Markdown note content"`
}

// NoteDeleteIn deletes a note by ID.
type NoteDeleteIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"Note ID"`
}

// NoteDeleteOut reports deletion or dry-run preview.
type NoteDeleteOut struct {
	Deleted   bool              `json:"deleted"`
	PaperID   string            `json:"paperId,omitzero"`
	DryRun    bool              `json:"dryRun,omitzero"`
	PlanToken string            `json:"planToken,omitzero"`
	Changes   []op.DryRunChange `json:"changes,omitzero"`
}

// NoteFromAttachmentIn converts a Markdown supplement attachment into a library
// note while preserving the original attachment (M-P-19).
type NoteFromAttachmentIn struct {
	WriteOpts
	AttachmentID string `json:"attachmentId" jsonschema:"Markdown attachment ID"`
}

// NoteFromAttachmentOut reports the created or already-converted note.
type NoteFromAttachmentOut struct {
	Note                NoteItemView `json:"note"`
	AlreadyImported     bool         `json:"alreadyImported,omitzero"`
	AttachmentPreserved bool         `json:"attachmentPreserved"`
}

// RegisterNote registers note.* operations on r.
func RegisterNote(r *op.Registry, deps NoteDeps) error {
	if err := op.Register(r, op.Spec{
		Name:        "note.list",
		Description: "List Markdown notes for a visible paper ordered by creation time.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool:        "list_notes",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in NoteListIn) (NoteListOut, error) {
		return handleNoteList(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "note.get",
		Description: "Get a single Markdown note by ID.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in NoteGetIn) (NoteItemView, error) {
		return handleNoteGet(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "note.create",
		Description: "Create a Markdown note on a paper and update FTS, chunks, and embed jobs in one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.LocalOnly(),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		MCPTool:        "create_note",
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in NoteCreateIn) (NoteItemView, error) {
		return handleNoteCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "note.update",
		Description: "Update a Markdown note with optimistic revision locking and chunk synchronization.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in NoteUpdateIn) (NoteItemView, error) {
		return handleNoteUpdate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:        "note.delete",
		Description: "Delete a Markdown note and synchronize FTS and note chunks in one transaction.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		Destructive:    true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in NoteDeleteIn) (NoteDeleteOut, error) {
		return handleNoteDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:        "note.from-attachment",
		Description: "Import a Markdown attachment's text into a library note while preserving the attachment.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeContent},
	}, func(ctx context.Context, caller op.Caller, in NoteFromAttachmentIn) (NoteFromAttachmentOut, error) {
		return handleNoteFromAttachment(ctx, deps, caller, in)
	})
}

func loadVisibleNoteInQuery(ctx context.Context, q rowQueryer, id string, allowPrivate, allowTrash bool) (NoteItemView, error) {
	if strings.TrimSpace(id) == "" {
		return NoteItemView{}, errs.New(errs.CodeInvalidArgument, "note id is required")
	}
	var (
		n         NoteItemView
		private   int
		deletedAt sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT n.id, n.paper_id, n.body_md, n.revision, n.created_at, n.updated_at, p.private, p.deleted_at
		FROM notes n
		JOIN papers p ON p.id = n.paper_id
		WHERE n.id = ?
	`, id).Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.Revision, &n.CreatedAt, &n.UpdatedAt, &private, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return NoteItemView{}, errs.New(errs.CodeNotFound, "note not found")
	}
	if err != nil {
		return NoteItemView{}, errs.Wrap(errs.CodeInternal, "load note", err)
	}
	if (private != 0 && !allowPrivate) || (deletedAt.Valid && !allowTrash) {
		return NoteItemView{}, errs.New(errs.CodeNotFound, "note not found")
	}
	return n, nil
}

func handleNoteList(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteListIn) (NoteListOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return NoteListOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteListOut, error) {
		paperID, err := resolveVisiblePaperSelectorInput(ctx, tx, in.Selector, caller.CanSeePrivate(), caller.CanSeeTrash())
		if err != nil {
			return NoteListOut{}, err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, paper_id, body_md, revision, created_at, updated_at
			FROM notes
			WHERE paper_id = ?
			ORDER BY created_at ASC, id ASC
		`, paperID)
		if err != nil {
			return NoteListOut{}, errs.Wrap(errs.CodeInternal, "list notes", err)
		}
		defer rows.Close()

		notes := []NoteItemView{}
		for rows.Next() {
			var n NoteItemView
			if err := rows.Scan(&n.ID, &n.PaperID, &n.BodyMD, &n.Revision, &n.CreatedAt, &n.UpdatedAt); err != nil {
				return NoteListOut{}, errs.Wrap(errs.CodeInternal, "scan note", err)
			}
			notes = append(notes, n)
		}
		if err := rows.Err(); err != nil {
			return NoteListOut{}, errs.Wrap(errs.CodeInternal, "iterate notes", err)
		}
		return NoteListOut{PaperID: paperID, Notes: notes}, nil
	})
}

func handleNoteGet(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteGetIn) (NoteItemView, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return NoteItemView{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}
	return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteItemView, error) {
		return loadVisibleNoteInQuery(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
	})
}

func syncPaperNotesChunksTx(ctx context.Context, common CommonDeps, tx *sql.Tx, paperID string) ([]int64, error) {
	allNotes, err := library.ListNotesTx(ctx, tx, paperID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	beforeIDs, _ := collectChunkIDsWhereTx(ctx, tx, `paper_id = ? AND kind = ?`, paperID, chunk.KindNote)
	if _, err := chunk.ReplacePaperNotesTx(ctx, tx, paperID, allNotes, chunk.Options{}); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "replace paper note chunks", err)
	}
	if err := enqueuePaperEmbedTx(ctx, common, tx, paperID); err != nil {
		return nil, err
	}
	return beforeIDs, nil
}

func handleNoteCreate(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteCreateIn) (NoteItemView, error) {
	kind, val, err := in.Selector.Validate()
	if err != nil {
		return NoteItemView{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type createRef struct {
		NoteID  string `json:"noteId"`
		PaperID string `json:"paperId"`
	}

	var removedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "note.create", in.RequestID, hashIn,
		func(tx *sql.Tx) (createRef, error) {
			paperID, err := resolveVisiblePaperSelector(ctx, tx, kind, val, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return createRef{}, err
			}
			created, err := library.CreateNoteWithOriginTx(ctx, tx, deps.nowMilli(), paperID, in.BodyMD, callerOrigin(caller))
			if err != nil {
				return createRef{}, mapDomainError(err)
			}
			removedChunkIDs, err = syncPaperNotesChunksTx(ctx, deps.CommonDeps, tx, paperID)
			if err != nil {
				return createRef{}, err
			}
			return createRef{NoteID: created.ID, PaperID: paperID}, nil
		},
		func(ctx context.Context, ref createRef, replayed bool) (NoteItemView, error) {
			if !replayed {
				deps.deleteVectors(removedChunkIDs)
				deps.publishPaper(ref.PaperID)
			}
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteItemView, error) {
				return loadVisibleNoteInQuery(ctx, tx, ref.NoteID, caller.CanSeePrivate(), caller.CanSeeTrash())
			})
		},
	)
}

func handleNoteUpdate(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteUpdateIn) (NoteItemView, error) {
	if strings.TrimSpace(in.ID) == "" {
		return NoteItemView{}, errs.New(errs.CodeInvalidArgument, "note id is required").WithCommitState(errs.CommitNotCommitted)
	}
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type updateRef struct {
		NoteID  string `json:"noteId"`
		PaperID string `json:"paperId"`
	}

	var removedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "note.update", in.RequestID, hashIn,
		func(tx *sql.Tx) (updateRef, error) {
			cur, err := loadVisibleNoteInQuery(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return updateRef{}, err
			}
			if err := op.CheckRevision(in.ExpectedRevision, cur.Revision); err != nil {
				return updateRef{}, err
			}
			updated, err := library.UpdateNoteTx(ctx, tx, deps.nowMilli(), in.ID, in.BodyMD)
			if err != nil {
				return updateRef{}, mapDomainError(err)
			}
			removedChunkIDs, err = syncPaperNotesChunksTx(ctx, deps.CommonDeps, tx, updated.PaperID)
			if err != nil {
				return updateRef{}, err
			}
			return updateRef{NoteID: updated.ID, PaperID: updated.PaperID}, nil
		},
		func(ctx context.Context, ref updateRef, replayed bool) (NoteItemView, error) {
			if !replayed {
				deps.deleteVectors(removedChunkIDs)
				deps.publishPaper(ref.PaperID)
			}
			return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteItemView, error) {
				return loadVisibleNoteInQuery(ctx, tx, ref.NoteID, caller.CanSeePrivate(), caller.CanSeeTrash())
			})
		},
	)
}

func handleNoteDelete(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteDeleteIn) (NoteDeleteOut, error) {
	if strings.TrimSpace(in.ID) == "" {
		return NoteDeleteOut{}, errs.New(errs.CodeInvalidArgument, "note id is required").WithCommitState(errs.CommitNotCommitted)
	}
	buildDeletePlan := func(cur NoteItemView) any {
		return struct {
			ID       string `json:"id"`
			PaperID  string `json:"paperId"`
			Revision int64  `json:"revision"`
		}{ID: cur.ID, PaperID: cur.PaperID, Revision: cur.Revision}
	}
	if in.DryRun {
		return withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteDeleteOut, error) {
			cur, err := loadVisibleNoteInQuery(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return NoteDeleteOut{}, err
			}
			token, err := computePlanToken("note.delete", buildDeletePlan(cur))
			if err != nil {
				return NoteDeleteOut{}, err
			}
			return NoteDeleteOut{
				Deleted:   false,
				PaperID:   cur.PaperID,
				DryRun:    true,
				PlanToken: token,
				Changes:   []op.DryRunChange{{Kind: "deleteNote", Target: cur.ID, Detail: cur.PaperID}},
			}, nil
		})
	}

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	var removedChunkIDs []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "note.delete", in.RequestID, hashIn,
		func(tx *sql.Tx) (string, error) {
			cur, err := loadVisibleNoteInQuery(ctx, tx, in.ID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return "", err
			}
			if err := verifyPlanToken("note.delete", in.PlanToken, buildDeletePlan(cur)); err != nil {
				return "", err
			}
			paperID, err := library.DeleteNoteTx(ctx, tx, deps.nowMilli(), in.ID)
			if err != nil {
				return "", mapDomainError(err)
			}
			removedChunkIDs, err = syncPaperNotesChunksTx(ctx, deps.CommonDeps, tx, paperID)
			if err != nil {
				return "", err
			}
			_ = cur
			return paperID, nil
		},
		func(_ context.Context, paperID string, replayed bool) (NoteDeleteOut, error) {
			if !replayed {
				deps.deleteVectors(removedChunkIDs)
				deps.publishPaper(paperID)
			}
			return NoteDeleteOut{Deleted: true, PaperID: paperID}, nil
		},
	)
}

func isMarkdownAttachment(att model.Attachment) bool {
	ext := strings.ToLower(strings.TrimSpace(filepath.Ext(att.Path)))
	if ext != "" {
		return ext == ".md" || ext == ".markdown" || ext == ".mdown"
	}
	ct := strings.ToLower(strings.TrimSpace(att.ContentType))
	return ct == "text/markdown" || ct == "text/x-markdown"
}

func handleNoteFromAttachment(ctx context.Context, deps NoteDeps, caller op.Caller, in NoteFromAttachmentIn) (NoteFromAttachmentOut, error) {
	if strings.TrimSpace(in.AttachmentID) == "" {
		return NoteFromAttachmentOut{}, errs.New(errs.CodeInvalidArgument, "attachmentId is required").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return NoteFromAttachmentOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured").WithCommitState(errs.CommitNotCommitted)
	}

	att, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (model.Attachment, error) {
		return loadVisibleAttachmentInTx(ctx, tx, in.AttachmentID, caller.CanSeePrivate(), caller.CanSeeTrash())
	})
	if err != nil {
		return NoteFromAttachmentOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	if !isMarkdownAttachment(att) {
		return NoteFromAttachmentOut{}, errs.New(errs.CodeInvalidArgument, "attachment is not a markdown/text document").WithCommitState(errs.CommitNotCommitted)
	}

	absPath, err := files.ResolvePath(att, deps.libraryDir(ctx))
	if err != nil {
		return NoteFromAttachmentOut{}, mapDomainError(err)
	}
	f, err := os.Open(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NoteFromAttachmentOut{}, errs.New(errs.CodeNotFound, "attachment file not found on disk").WithCommitState(errs.CommitNotCommitted)
		}
		return NoteFromAttachmentOut{}, errs.Wrap(errs.CodeInternal, "open markdown attachment", err).WithCommitState(errs.CommitNotCommitted)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMarkdownAttachmentBytes+1))
	_ = f.Close()
	if err != nil {
		return NoteFromAttachmentOut{}, errs.Wrap(errs.CodeInternal, "read markdown attachment", err).WithCommitState(errs.CommitNotCommitted)
	}
	if len(data) > maxMarkdownAttachmentBytes {
		return NoteFromAttachmentOut{}, errs.New(errs.CodeInvalidArgument, "markdown attachment exceeds size limit").WithCommitState(errs.CommitNotCommitted)
	}
	if !utf8.Valid(data) {
		return NoteFromAttachmentOut{}, errs.New(errs.CodeInvalidArgument, "markdown attachment must be valid UTF-8").WithCommitState(errs.CommitNotCommitted)
	}
	bodyMD := string(data)

	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false

	type convRef struct {
		NoteID          string `json:"noteId"`
		PaperID         string `json:"paperId"`
		AlreadyImported bool   `json:"alreadyImported"`
	}

	var removedFromAtt []int64
	return runProjectedWrite(ctx, deps.CommonDeps, caller, "note.from-attachment", in.RequestID, hashIn,
		func(tx *sql.Tx) (convRef, error) {
			curAtt, err := loadVisibleAttachmentInTx(ctx, tx, in.AttachmentID, caller.CanSeePrivate(), caller.CanSeeTrash())
			if err != nil {
				return convRef{}, err
			}
			var extraRaw string
			if err := tx.QueryRowContext(ctx, `SELECT extra FROM papers WHERE id = ?`, curAtt.PaperID).Scan(&extraRaw); err != nil {
				return convRef{}, errs.Wrap(errs.CodeInternal, "load paper extra for note conversion", err)
			}
			extra := map[string]any{}
			if extraRaw != "" && extraRaw != "{}" {
				_ = json.Unmarshal([]byte(extraRaw), &extra)
			}
			sources, _ := extra["note_sources"].(map[string]any)
			if sources != nil && curAtt.SHA256 != "" {
				if existingNoteID, ok := sources[curAtt.SHA256].(string); ok && existingNoteID != "" {
					var checkID string
					if err := tx.QueryRowContext(ctx, `SELECT id FROM notes WHERE id = ? AND paper_id = ?`, existingNoteID, curAtt.PaperID).Scan(&checkID); err == nil {
						return convRef{NoteID: existingNoteID, PaperID: curAtt.PaperID, AlreadyImported: true}, nil
					}
				}
			}

			created, err := library.CreateNoteWithOriginTx(ctx, tx, deps.nowMilli(), curAtt.PaperID, bodyMD, callerOrigin(caller))
			if err != nil {
				return convRef{}, mapDomainError(err)
			}
			if curAtt.SHA256 != "" {
				if sources == nil {
					sources = map[string]any{}
				}
				sources[curAtt.SHA256] = created.ID
				extra["note_sources"] = sources
				encoded, err := json.Marshal(extra)
				if err != nil {
					return convRef{}, errs.Wrap(errs.CodeInternal, "encode paper extra", err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE papers SET extra = ? WHERE id = ?`, string(encoded), curAtt.PaperID); err != nil {
					return convRef{}, errs.Wrap(errs.CodeInternal, "record note_sources provenance", err)
				}
			}
			removedFromAtt, err = syncPaperNotesChunksTx(ctx, deps.CommonDeps, tx, curAtt.PaperID)
			if err != nil {
				return convRef{}, err
			}
			return convRef{NoteID: created.ID, PaperID: curAtt.PaperID, AlreadyImported: false}, nil
		},
		func(ctx context.Context, ref convRef, replayed bool) (NoteFromAttachmentOut, error) {
			if !replayed && !ref.AlreadyImported {
				deps.deleteVectors(removedFromAtt)
				deps.publishPaper(ref.PaperID)
			}
			n, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (NoteItemView, error) {
				return loadVisibleNoteInQuery(ctx, tx, ref.NoteID, caller.CanSeePrivate(), caller.CanSeeTrash())
			})
			if err != nil {
				return NoteFromAttachmentOut{}, err
			}
			return NoteFromAttachmentOut{
				Note:                n,
				AlreadyImported:     ref.AlreadyImported,
				AttachmentPreserved: true,
			}, nil
		},
	)
}
