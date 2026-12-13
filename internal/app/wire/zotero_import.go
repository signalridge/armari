package wire

import (
	"context"
	"errors"
	"fmt"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
)

type importZoteroWorker struct {
	river.WorkerDefaults[pipeline.ImportZoteroJobArgs]
	c *Container
}

func (w *importZoteroWorker) Work(ctx context.Context, job *river.Job[pipeline.ImportZoteroJobArgs]) error {
	return w.c.runImportZoteroStage(ctx, job)
}

func (c *Container) runImportZoteroStage(ctx context.Context, job *river.Job[pipeline.ImportZoteroJobArgs]) error {
	if c == nil || c.Library == nil || c.DB == nil {
		return sched.PermanentError(errors.New("wire: container is not initialized for Zotero import"))
	}
	libDirFn := func(callCtx context.Context) string {
		if callCtx == nil {
			callCtx = context.Background()
		}
		dir, err := c.LibraryDir(callCtx)
		if err != nil {
			return ""
		}
		return dir
	}
	deps := ops.ImportDeps{
		CommonDeps: ops.CommonDeps{
			DB:             c.DB,
			LibraryDirFn:   libDirFn,
			BoundLibraryID: c.LibraryID,
			LibraryLookup:  c.Device,
			Queue:          c.OpsJobEnqueuer(),
			Events:         c.Events,
			Privacy:        c.Privacy,
		},
		Papers: c.Library,
		Bus:    c.Events,
		FilenameTemplate: func(callCtx context.Context) string {
			tpl, _ := LibraryFilenameTemplate(callCtx, c.DB)
			return tpl
		},
	}

	jobIDStr := fmt.Sprintf("river:%d", job.ID)
	onProgress := func(p model.JobProgress) {
		if c.Sched != nil {
			_ = c.Sched.UpdateJobProgress(context.Background(), job.ID, sched.JobProgress{
				Phase:   p.Phase,
				Current: p.Current,
				Total:   p.Total,
				Message: p.Message,
				Summary: p.Summary,
			})
		}
		if c.Events != nil {
			c.Events.Publish(event.DomainJob, jobIDStr)
		}
	}

	_, err := ops.ExecuteZoteroImport(ctx, deps, job.Args, onProgress)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return ctx.Err()
		}
		return sched.PermanentError(err)
	}
	return nil
}

// PDFAnnotEngine returns a shared lazily-initialized PDF annotation WASM engine
// owned by this Container and closed on Container.Close().
func (c *Container) PDFAnnotEngine(ctx context.Context) (*pdfannot.Engine, error) {
	if c == nil {
		return nil, errors.New("wire: container is nil")
	}
	c.pdfAnnotMu.Lock()
	defer c.pdfAnnotMu.Unlock()
	if c.pdfAnnot != nil {
		if c.pdfAnnot.IsAlive() {
			return c.pdfAnnot, nil
		}
		_ = c.pdfAnnot.Close()
		c.pdfAnnot = nil
	}
	eng, err := pdfannot.NewEngine(ctx)
	if err != nil {
		return nil, err
	}
	c.pdfAnnot = eng
	return eng, nil
}

func (c *Container) closePDFAnnotEngine() {
	if c == nil {
		return
	}
	c.pdfAnnotMu.Lock()
	eng := c.pdfAnnot
	c.pdfAnnot = nil
	c.pdfAnnotMu.Unlock()
	if eng != nil {
		_ = eng.Close()
	}
}
