package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

// LayoutParserInfo describes the external layout parser a re-parse would use.
type LayoutParserInfo struct {
	// Service is the parser name (mineru, paddleocr or docling).
	Service string
	// Remote is true when the PDF would leave this machine for that service.
	Remote bool
}

// AttachmentParseIn re-parses one PDF attachment with the external layout parser (spec §8.3).
type AttachmentParseIn struct {
	WriteOpts
	ID string `json:"id" jsonschema:"PDF attachment ID to re-parse with the external layout parser"`
}

// AttachmentParseOut reports the layout parser chosen and the queued job.
type AttachmentParseOut struct {
	// Service is the layout parser the job runs on (mineru, paddleocr or docling).
	Service string `json:"service"`
	// Remote is true when the PDF is sent to a non-loopback service.
	Remote bool `json:"remote"`
	// DryRun is true when nothing was queued.
	DryRun bool `json:"dryRun,omitzero"`
	// Job is the queued parse.layout job (absent on dry run).
	Job *model.Job `json:"job,omitzero"`
}

func registerAttachmentParse(r *op.Registry, deps AttachmentDeps) error {
	return op.Register(r, op.Spec{
		Name:        "attachment.parse",
		Description: "Re-parse one PDF attachment with the enabled external layout parser (MinerU, PaddleOCR or Docling), subject to the privacy gates; dryRun only reports the parser.",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonNotYet),
			Desktop: op.On(),
			HTTP:    op.LocalOnly(),
		},
		Effect:         op.EffectWrite,
		DryRun:         true,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in AttachmentParseIn) (AttachmentParseOut, error) {
		return handleAttachmentParse(ctx, deps, caller, in)
	})
}

func handleAttachmentParse(ctx context.Context, deps AttachmentDeps, caller op.Caller, in AttachmentParseIn) (AttachmentParseOut, error) {
	// A replay with the same requestId returns the original job (spec §11.3): the dedupe key below
	// carries the time, so without a receipt a retry after a finished run would queue (and, with a
	// cloud service, pay for) a second parse.
	hashIn := in
	hashIn.RequestID = ""
	hashIn.DryRun = false
	var reqKey op.ReceiptKey
	var inputHash string
	if !in.DryRun {
		cached, ok, k, h, lErr := lookupExistingReceipt[AttachmentParseOut](ctx, deps.CommonDeps, caller, "attachment.parse", in.RequestID, hashIn)
		if lErr != nil {
			return AttachmentParseOut{}, lErr
		}
		if ok {
			return cached, nil
		}
		reqKey, inputHash = k, h
	}
	sdb, att, paper, err := requireStoreDBAndPaper(ctx, deps, caller, in.ID)
	if err != nil {
		return AttachmentParseOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	if !strings.EqualFold(att.ContentType, "application/pdf") {
		return AttachmentParseOut{}, errs.New(errs.CodeInvalidArgument, "only PDF attachments can be parsed").WithCommitState(errs.CommitNotCommitted)
	}
	if att.HasTextLayer != nil && *att.HasTextLayer {
		// Spec §8.3 scopes the layout parser to scanned PDFs; a PDF with a text layer is parsed by the builtin parser.
		return AttachmentParseOut{}, errs.New(errs.CodeInvalidArgument, "this PDF already has a text layer; only scanned PDFs are re-parsed with the layout parser").WithCommitState(errs.CommitNotCommitted)
	}
	if att.State == model.StateMissing || att.State == model.StateRemote || att.SHA256 == "" {
		return AttachmentParseOut{}, errs.New(errs.CodeConflict, "attachment file is not available on disk").WithCommitState(errs.CommitNotCommitted)
	}
	if deps.LayoutParser == nil {
		return AttachmentParseOut{}, errs.New(errs.CodeUnavailable, "no layout parser is configured").WithCommitState(errs.CommitNotCommitted)
	}
	info, err := deps.LayoutParser(ctx, paper.Private)
	if err != nil {
		return AttachmentParseOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	out := AttachmentParseOut{Service: info.Service, Remote: info.Remote}
	if in.DryRun {
		out.DryRun = true
		return out, nil
	}

	payload, err := json.Marshal(struct {
		PaperID      string `json:"paper_id"`
		AttachmentID string `json:"attachment_id"`
		SHA256       string `json:"sha256"`
		// Parser pins the service the user was told about, so the job does not re-pick another one.
		Parser string `json:"parser"`
	}{PaperID: att.PaperID, AttachmentID: att.ID, SHA256: att.SHA256, Parser: info.Service})
	if err != nil {
		return AttachmentParseOut{}, errs.Wrap(errs.CodeInternal, "marshal parse payload", err)
	}
	// An explicit user action: it is not a duplicate of an earlier finished or skipped run, so the
	// key carries the time. Equal jobs still queued collapse in the scheduler's unique-args check.
	dedupe := fmt.Sprintf("%s:%s:%s:manual:%d", model.JobParseLayout, att.PaperID, att.SHA256, deps.nowFunc()().UnixMilli())
	if err := sdb.WithTx(ctx, func(tx *sql.Tx) error {
		if deps.Queue != nil {
			if err := deps.Queue.ClearPaperCancelTx(ctx, tx, att.PaperID); err != nil {
				return err
			}
		}
		job, _, err := deps.enqueueTx(ctx, tx, TxEnqueueRequest{
			Kind:      model.JobParseLayout,
			PaperID:   att.PaperID,
			Payload:   payload,
			DedupeKey: dedupe,
		})
		if err != nil {
			return err
		}
		out.Job = &job
		return recordReceiptInTx(ctx, deps.CommonDeps, sdb, tx, reqKey, inputHash, out)
	}); err != nil {
		return AttachmentParseOut{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	return out, nil
}
