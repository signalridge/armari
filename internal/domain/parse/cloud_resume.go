package parse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/signalridge/armari/internal/domain/privacy"
)

// CloudResumeStore remembers the remote job id of a cloud parse after the PDF
// was uploaded, so a retry (quit, cancel, offline switch) keeps polling that
// job instead of uploading and paying again. Keys are the engine plus the
// SHA-256 of the PDF content.
type CloudResumeStore interface {
	// LoadRemoteJob returns the stored id, ok=false when there is none.
	LoadRemoteJob(ctx context.Context, engine, fileSHA256 string) (id string, ok bool, err error)
	// SaveRemoteJob stores (or replaces) the id.
	SaveRemoteJob(ctx context.Context, engine, fileSHA256, id string) error
	// ClearRemoteJob drops the id; a missing one is not an error.
	ClearRemoteJob(ctx context.Context, engine, fileSHA256 string) error
}

// ErrCloudResumePending marks a cloud parse that stopped while its remote job is
// still running or finished (the privacy policy denied the poll). The id is
// kept; the caller should defer the job and run it again later.
var ErrCloudResumePending = errors.New("parse: cloud job is paused; it resumes polling the same remote job later")

// errRemoteGone means the remote service no longer knows the stored job id.
var errRemoteGone = errors.New("remote job not found")

// resumeSlot is the store entry of one parse. The zero value (nil store) does nothing.
type resumeSlot struct {
	store  CloudResumeStore
	engine string
	sha    string
}

// newResumeSlot hashes the PDF when a store is configured.
func newResumeSlot(store CloudResumeStore, engine, token, pdfPath string) (resumeSlot, error) {
	if store == nil {
		return resumeSlot{}, nil
	}
	f, err := os.Open(pdfPath)
	if err != nil {
		return resumeSlot{}, fmt.Errorf("open pdf: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return resumeSlot{}, fmt.Errorf("hash pdf: %w", err)
	}
	// The token's fingerprint keeps an id from one account away from another.
	tf := sha256.Sum256([]byte(token))
	engine += ":" + hex.EncodeToString(tf[:4])
	return resumeSlot{store: store, engine: engine, sha: hex.EncodeToString(h.Sum(nil))}, nil
}

func (s resumeSlot) load(ctx context.Context) string {
	if s.store == nil {
		return ""
	}
	id, ok, err := s.store.LoadRemoteJob(ctx, s.engine, s.sha)
	if err != nil || !ok {
		return ""
	}
	return id
}

// save and clear survive a canceled ctx: the cancel is exactly when they matter.
func (s resumeSlot) save(ctx context.Context, id string) {
	if s.store != nil {
		_ = s.store.SaveRemoteJob(context.WithoutCancel(ctx), s.engine, s.sha, id)
	}
}

func (s resumeSlot) clear(ctx context.Context) {
	if s.store != nil {
		_ = s.store.ClearRemoteJob(context.WithoutCancel(ctx), s.engine, s.sha)
	}
}

// settle applies the keep-or-forget policy to the outcome of waiting on a
// remote job: a final failure forgets the id (a retry would be a new job); a
// privacy denial keeps it and asks for a deferral; a cancel or an auth error
// keeps it.
func (s resumeSlot) settle(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrParseRejected):
		s.clear(ctx)
	case errors.Is(err, privacy.ErrDenied):
		// The privacy client also fails closed when the job context is done;
		// that is a timeout or a cancel, not a pause.
		if cerr := ctx.Err(); cerr != nil {
			if errors.Is(cerr, context.DeadlineExceeded) {
				s.clear(ctx)
				return fmt.Errorf("%w: cloud parse: no result before the job deadline (the PDF is not uploaded again; re-queue the paper to retry)", ErrParseRejected)
			}
			return cerr
		}
		return fmt.Errorf("%w: %w", ErrCloudResumePending, err)
	}
	return err
}

// settleDownload applies the keep-or-forget policy after downloading a finished
// cloud result fails: a cancel or privacy denial preserves the stored remote job
// id, whereas a deadline or content/HTTP failure forgets it and rejects.
func (s resumeSlot) settleDownload(ctx context.Context, providerLabel string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			s.clear(ctx)
			return fmt.Errorf("%w: cloud parse: no result before the job deadline (the PDF is not uploaded again; re-queue the paper to retry)", ErrParseRejected)
		}
		return cerr
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, privacy.ErrDenied) && !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
		return fmt.Errorf("%w: %w", ErrCloudResumePending, err)
	}
	s.clear(ctx)
	return fmt.Errorf("%w: %s cloud finished but its result could not be used (the PDF is not uploaded again): %v", ErrParseRejected, providerLabel, err)
}

// isRemoteGone reports whether err says the remote job does not exist (any more).
func isRemoteGone(err error) bool {
	if errors.Is(err, errRemoteGone) {
		return true
	}
	var he *HTTPStatusError
	return errors.As(err, &he) && he.StatusCode == http.StatusNotFound
}
