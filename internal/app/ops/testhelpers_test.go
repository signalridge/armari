package ops_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

func localOwnerOnlineCaller() op.Caller {
	c := localOwnerCaller()
	c.Scopes[op.ScopeOnline] = true
	return c
}

func localCLICaller() op.Caller {
	return op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "cli-owner",
		ClientID:     "armari-cli",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

type fakeShell struct {
	revealed []string
	opened   []string
	err      error
}

func (f *fakeShell) RevealFile(_ context.Context, absPath string) error {
	if f.err != nil {
		return f.err
	}
	f.revealed = append(f.revealed, absPath)
	return nil
}

func (f *fakeShell) OpenExternal(_ context.Context, absPath string) error {
	if f.err != nil {
		return f.err
	}
	f.opened = append(f.opened, absPath)
	return nil
}

type fakeClipboard struct {
	text string
	err  error
}

func (f *fakeClipboard) ReadText(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.text, nil
}

type failingEnqueuer struct {
	err error
}

func (f failingEnqueuer) EnqueueEmbedTx(_ context.Context, _ *sql.Tx, _ string) (model.Job, bool, error) {
	return model.Job{}, false, f.err
}

func (f failingEnqueuer) EnqueueRematchRefsTx(_ context.Context, _ *sql.Tx) (model.Job, error) {
	return model.Job{}, f.err
}

func (f failingEnqueuer) ClearPaperCancelTx(_ context.Context, _ *sql.Tx, _ string) error {
	return f.err
}

func (f failingEnqueuer) EnqueueTx(_ context.Context, _ *sql.Tx, _ ops.TxEnqueueRequest) (model.Job, error) {
	return model.Job{}, f.err
}

type testSchedJobEnqueuer struct {
	s  *sched.Scheduler
	jb *ops.SchedJobBackend
}

func (e testSchedJobEnqueuer) EnqueueEmbedTx(ctx context.Context, tx *sql.Tx, paperID string) (model.Job, bool, error) {
	j, err := e.jb.EnqueueJobTx(ctx, tx, ops.EnqueueJobInput{
		Kind:      model.JobEmbed,
		PaperID:   paperID,
		DedupeKey: model.JobEmbed + ":" + paperID,
	})
	if err != nil {
		return model.Job{}, false, err
	}
	return j, true, nil
}

func (e testSchedJobEnqueuer) EnqueueRematchRefsTx(ctx context.Context, tx *sql.Tx) (model.Job, error) {
	return e.jb.EnqueueJobTx(ctx, tx, ops.EnqueueJobInput{
		Kind:      model.JobRematchRefs,
		DedupeKey: model.JobRematchRefs + ":all",
	})
}

func (testSchedJobEnqueuer) ClearPaperCancelTx(ctx context.Context, tx *sql.Tx, paperID string) error {
	if paperID == "" || tx == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM sched_paper_cancels WHERE paper_id = ?`, paperID)
	return err
}

func (e testSchedJobEnqueuer) EnqueueTx(ctx context.Context, tx *sql.Tx, req ops.TxEnqueueRequest) (model.Job, error) {
	dedupeKey := req.DedupeKey
	if dedupeKey == "" {
		dedupeKey = req.Kind + ":" + req.PaperID
	}
	return e.jb.EnqueueJobTx(ctx, tx, ops.EnqueueJobInput{
		Kind:      req.Kind,
		PaperID:   req.PaperID,
		Payload:   req.Payload,
		DedupeKey: dedupeKey,
		Priority:  req.Priority,
	})
}

type fullHarness struct {
	DB        *store.DB
	Library   *library.Store
	LibDir    string
	Sched     *sched.Scheduler
	Events    *event.Bus
	Shell     *fakeShell
	Clipboard *fakeClipboard
	Reg       *op.Registry
}

type harnessOpts struct {
	QueueOverride ops.TxEnqueuer
	Privacy       ops.PrivacyChecker
	AllowedDirs   []string
	Scrapers      func(context.Context) []scrape.Scraper
	ImportHooks   *ops.ImportTestHooks
	Downloader    func(context.Context, string) error
	LayoutParser  func(context.Context, bool) (ops.LayoutParserInfo, error)
}

func newFullHarness(t *testing.T, opts harnessOpts) *fullHarness {
	t.Helper()
	db := testkit.OpenDB(t)
	libDir := t.TempDir()
	lib, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	s, jb := newTestSchedBackend(t, db, false)
	bus := event.NewBus(event.Options{})
	sh := &fakeShell{}
	cb := &fakeClipboard{}

	var txq ops.JobEnqueuer = testSchedJobEnqueuer{s: s, jb: jb}
	if opts.QueueOverride != nil {
		txq = opts.QueueOverride
	}

	reg := op.NewRegistry()
	err = ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{
			DB:         db,
			LibraryDir: libDir,
			Queue:      txq,
			Events:     bus,
			Privacy:    opts.Privacy,
		},
		Paper: ops.PaperDeps{
			Papers: lib,
		},
		Attachments: ops.AttachmentDeps{
			Papers:            lib,
			Shell:             sh,
			AllowedImportDirs: opts.AllowedDirs,
			RemoteDownloader:  opts.Downloader,
			LayoutParser:      opts.LayoutParser,
			TestHooks:         opts.ImportHooks,
		},
		Imports: ops.ImportDeps{
			Papers:            lib,
			Clipboard:         cb,
			AllowedImportDirs: opts.AllowedDirs,
			TestHooks:         opts.ImportHooks,
		},
		Metadata: ops.MetadataDeps{
			Papers:   lib,
			Scrapers: opts.Scrapers,
		},
		Notes: ops.NoteDeps{
			Papers: lib,
		},
	})
	if err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	return &fullHarness{
		DB:        db,
		Library:   lib,
		LibDir:    libDir,
		Sched:     s,
		Events:    bus,
		Shell:     sh,
		Clipboard: cb,
		Reg:       reg,
	}
}

func invokeOp[Out any](t *testing.T, reg *op.Registry, caller op.Caller, name string, payload any) (Out, *errs.Error) {
	t.Helper()
	var zero Out
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", name, err)
	}
	res, err := reg.Invoke(context.Background(), caller, name, raw)
	if err != nil {
		var coded *errs.Error
		if errors.As(err, &coded) {
			return zero, coded
		}
		t.Fatalf("invoke %s unexpected non-coded error %T: %v", name, err, err)
	}
	var out Out
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal %s result: %v (json=%s)", name, err, string(res.JSON))
	}
	return out, nil
}

func writeSamplePDFFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := "%PDF-1.4\n% " + body + "\n%%EOF\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write sample pdf: %v", err)
	}
	return path
}
