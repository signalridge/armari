package webdav

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	armsync "github.com/signalridge/armari/internal/domain/sync"
)

const (
	webdavLocksDir              = "locks"
	metaKeyWebDAVLastGCAtPrefix = "sync:webdav_last_gc_at:"
)

func effectiveLockSafetyMargin(staleTimeout time.Duration) time.Duration {
	if staleTimeout <= 0 {
		return 0
	}
	margin := armsync.WebDAVLockSafetyMargin
	if staleTimeout <= 2*margin {
		margin = staleTimeout / 4
	}
	return margin
}

type webdavLock struct {
	ID          string `json:"id"`
	DeviceID    string `json:"device_id"`
	DeviceName  string `json:"device_name,omitempty"`
	Exclusive   bool   `json:"exclusive"`
	CreatedAt   int64  `json:"created_at"`
	RefreshedAt int64  `json:"refreshed_at"`
}

func (l webdavLock) isStale(nowMS int64, staleTimeout time.Duration) bool {
	ts := l.RefreshedAt
	if ts <= 0 {
		ts = l.CreatedAt
	}
	return nowMS-ts > (staleTimeout + effectiveLockSafetyMargin(staleTimeout)).Milliseconds()
}

type webdavLockHandle struct {
	client      *webdavClient
	prepareHTTP func(context.Context) context.Context
	path        string
	lock        webdavLock
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	once        sync.Once

	mu              sync.Mutex
	lastRefreshedAt int64
	failedErr       error
}

func (h *webdavLockHandle) setRefreshed(ts int64) {
	h.mu.Lock()
	if ts > h.lastRefreshedAt {
		h.lastRefreshedAt = ts
	}
	h.mu.Unlock()
}

func (h *webdavLockHandle) setFailed(err error) {
	if err == nil {
		err = errors.New("lock refresh failed")
	}
	h.mu.Lock()
	if h.failedErr == nil {
		h.failedErr = err
	}
	h.mu.Unlock()
}

// checkValid fails closed if the background refresher encountered an error or
// if the lock has reached/exceeded the stale timeout since its last verified
// refresh (H2). MUST be checked before any remote write or object delete.
func (h *webdavLockHandle) checkValid(nowMS int64, staleTimeout time.Duration) error {
	if h == nil {
		return armsync.ErrWebDAVLocked
	}
	h.mu.Lock()
	failed := h.failedErr
	lastRef := h.lastRefreshedAt
	h.mu.Unlock()
	if failed != nil {
		return fmt.Errorf("%w: lock refresh failed: %v", armsync.ErrWebDAVLocked, failed)
	}
	if staleTimeout > 0 {
		maxWriteAge := (staleTimeout - effectiveLockSafetyMargin(staleTimeout)).Milliseconds()
		if nowMS-lastRef >= maxWriteAge {
			return fmt.Errorf("%w: lock expired before remote write (age %dms >= %dms)", armsync.ErrWebDAVLocked, nowMS-lastRef, maxWriteAge)
		}
	}
	return nil
}

func (h *webdavLockHandle) release() {
	if h == nil {
		return
	}
	h.once.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		h.wg.Wait()
		delCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if h.prepareHTTP != nil {
			delCtx = h.prepareHTTP(delCtx)
		}
		if err := h.client.deletePath(delCtx, h.path); err != nil {
			slog.Warn("webdav lock release failed", "path", h.path, "error", err)
		}
	})
}

func sanitizeWebDAVLockDeviceID(dev string) string {
	dev = strings.TrimSpace(dev)
	if dev == "" {
		return "device"
	}
	var b strings.Builder
	for i := 0; i < len(dev) && b.Len() < 64; i++ {
		c := dev[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "device"
	}
	return out
}

const (
	propfindDepth1Body  = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`
	propfindGetETagBody = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`
)

type davMultistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop davProp `xml:"prop"`
}

type davProp struct {
	GetETag string `xml:"getetag"`
}

// propfindETag retrieves the current server ETag for relPath via PROPFIND Depth: 0
// requesting DAV:getetag.
func (c *webdavClient) propfindETag(ctx context.Context, relPath string) (etag string, found bool, err error) {
	req, err := c.newRequest(ctx, "PROPFIND", c.targetURL(relPath), strings.NewReader(propfindGetETagBody))
	if err != nil {
		return "", true, err
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return "", true, fmt.Errorf("PROPFIND %s: %w", relPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return "", true, webdavHTTPError("PROPFIND", relPath, resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", true, err
	}
	var ms davMultistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return "", true, err
	}
	for _, r := range ms.Responses {
		for _, ps := range r.Propstats {
			if e := strings.TrimSpace(ps.Prop.GetETag); e != "" {
				return e, true, nil
			}
		}
	}
	return "", true, nil
}

// fetchLockETag retrieves the current server ETag for relPath via GET, falling
// back to PROPFIND Depth: 0 (<getetag/>) if the GET response omitted ETag (H2).
func (c *webdavClient) fetchLockETag(ctx context.Context, relPath string) (etag string, found bool, err error) {
	_, etag, found, err = c.getBytes(ctx, relPath)
	if err != nil || !found {
		return "", found, err
	}
	if strings.TrimSpace(etag) != "" {
		return etag, true, nil
	}
	return c.propfindETag(ctx, relPath)
}

// listDir lists direct child filenames inside relDir using WebDAV PROPFIND (Depth: 1).
// Returns (nil, nil) when relDir does not exist yet (HTTP 404). Fails closed on
// any other non-207/200 status code or XML decode error.
func (c *webdavClient) listDir(ctx context.Context, relDir string) ([]string, error) {
	relDir = strings.Trim(relDir, "/")
	target := c.targetURL(relDir)
	if !strings.HasSuffix(target, "/") {
		target += "/"
	}
	req, err := c.newRequest(ctx, "PROPFIND", target, strings.NewReader(propfindDepth1Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return nil, fmt.Errorf("PROPFIND %s: %w", relDir, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return nil, webdavHTTPError("PROPFIND", relDir, resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read PROPFIND %s response: %w", relDir, err)
	}
	var ms davMultistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("parse PROPFIND %s response: %w", relDir, err)
	}

	baseParsed, _ := url.Parse(target)
	dirPath := ""
	if baseParsed != nil {
		dirPath = strings.TrimRight(baseParsed.Path, "/")
	}

	seen := make(map[string]struct{})
	var children []string
	for _, r := range ms.Responses {
		rawHref := strings.TrimSpace(r.Href)
		if rawHref == "" {
			continue
		}
		hrefPath := rawHref
		if u, uErr := url.Parse(rawHref); uErr == nil {
			hrefPath = u.Path
		}
		if decoded, dErr := url.PathUnescape(hrefPath); dErr == nil {
			hrefPath = decoded
		}
		cleanHref := strings.TrimRight(hrefPath, "/")
		if cleanHref == dirPath {
			continue
		}
		if dirPath != "" && strings.HasPrefix(cleanHref, dirPath+"/") {
			rem := strings.TrimPrefix(cleanHref, dirPath+"/")
			if rem == "" || strings.Contains(rem, "/") {
				continue
			}
			if _, ok := seen[rem]; !ok {
				seen[rem] = struct{}{}
				children = append(children, rem)
			}
			continue
		}
		// Fallback for servers returning relative hrefs.
		base := path.Base(cleanHref)
		if base != "" && base != "." && base != "/" && base != path.Base(dirPath) {
			if _, ok := seen[base]; !ok {
				seen[base] = struct{}{}
				children = append(children, base)
			}
		}
	}
	sort.Strings(children)
	return children, nil
}

// listActiveWebDAVLocks enumerates locks/<name>.json on the WebDAV remote and
// returns all non-stale locks. Fails closed on any PROPFIND, GET, or JSON error.
func (e *runner) listActiveWebDAVLocks(ctx context.Context, client *webdavClient) ([]webdavLock, error) {
	names, err := client.listDir(ctx, webdavLocksDir)
	if err != nil {
		return nil, fmt.Errorf("list webdav locks: %w", err)
	}
	nowMS := e.NowMS()
	staleTimeout := e.LockStaleTimeout()
	var active []webdavLock
	for _, name := range names {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		relPath := webdavLocksDir + "/" + name
		data, _, found, err := client.getBytes(ctx, relPath)
		if err != nil {
			return nil, fmt.Errorf("read webdav lock %s: %w", relPath, err)
		}
		if !found {
			// Lock was cleanly removed between PROPFIND and GET.
			continue
		}
		var lk webdavLock
		if err := json.Unmarshal(data, &lk); err != nil {
			return nil, fmt.Errorf("parse webdav lock %s: %w", relPath, err)
		}
		if !lk.isStale(nowMS, staleTimeout) {
			active = append(active, lk)
		}
	}
	return active, nil
}

func (e *runner) acquireWebDAVLock(ctx context.Context, client *webdavClient, exclusive bool, afterCreateHook string) (*webdavLockHandle, error) {
	// Pre-check active locks before creating our lock (zero writes if blocked).
	active, err := e.listActiveWebDAVLocks(ctx, client)
	if err != nil {
		return nil, err
	}
	for _, lk := range active {
		if exclusive || lk.Exclusive {
			return nil, armsync.ErrWebDAVLocked
		}
	}

	deviceID, err := e.EnsureDeviceID(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve sync device id: %w", err)
	}
	lockUUID, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	nowMS := e.NowMS()
	lk := webdavLock{
		ID:          lockUUID.String(),
		DeviceID:    deviceID,
		DeviceName:  e.DeviceName(),
		Exclusive:   exclusive,
		CreatedAt:   nowMS,
		RefreshedAt: nowMS,
	}
	lockPath := fmt.Sprintf("%s/%s-%s.json", webdavLocksDir, sanitizeWebDAVLockDeviceID(deviceID), lk.ID)
	payload, err := armsync.MarshalDeterministicJSON(lk)
	if err != nil {
		return nil, fmt.Errorf("marshal webdav lock: %w", err)
	}

	rejected, etag, err := client.putBytes(ctx, lockPath, payload, "", true)
	if err != nil {
		if rejected {
			return nil, armsync.ErrWebDAVLocked
		}
		return nil, fmt.Errorf("create webdav lock %s: %w", lockPath, err)
	}

	deleteOnAbort := func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		delCtx = e.PrepareHTTP(delCtx)
		if err := client.deletePath(delCtx, lockPath); err != nil {
			slog.Warn("webdav lock abort cleanup failed", "path", lockPath, "error", err)
		}
		cancel()
	}

	// If initial PUT omitted ETag (e.g. 201/204 without ETag), re-read via GET/PROPFIND (H2).
	if strings.TrimSpace(etag) == "" {
		fetched, found, fErr := client.fetchLockETag(ctx, lockPath)
		if fErr != nil || !found || strings.TrimSpace(fetched) == "" {
			deleteOnAbort()
			if fErr != nil {
				return nil, fmt.Errorf("read initial webdav lock etag: %w", fErr)
			}
			return nil, fmt.Errorf("%w: server returned no ETag for created lock %s", armsync.ErrWebDAVLocked, lockPath)
		}
		etag = fetched
	}

	if afterCreateHook != "" {
		if err := e.HitWebDAVSyncPhase(afterCreateHook); err != nil {
			deleteOnAbort()
			return nil, err
		}
	}

	// Re-list locks after conditional create (restic-style double-check) to close
	// the concurrent lock-creation window. Abort with zero writes/deletes on any
	// conflicting lock or listing error.
	activeAfter, err := e.listActiveWebDAVLocks(ctx, client)
	if err != nil {
		deleteOnAbort()
		return nil, err
	}
	for _, other := range activeAfter {
		if other.ID == lk.ID {
			continue
		}
		if exclusive || other.Exclusive {
			deleteOnAbort()
			return nil, armsync.ErrWebDAVLocked
		}
	}

	refCtx, cancel := context.WithCancel(ctx)
	// Clone the webdavClient so the background refresher shares ZERO mutable state
	// with the caller goroutine (H2).
	refClient := client.clone()
	h := &webdavLockHandle{
		client:          client.clone(),
		prepareHTTP:     e.PrepareHTTP,
		path:            lockPath,
		lock:            lk,
		cancel:          cancel,
		lastRefreshedAt: nowMS,
	}

	refreshInterval := e.LockRefreshInterval()
	if refreshInterval > 0 {
		h.wg.Add(1)
		go func(initialETag string) {
			defer h.wg.Done()
			ticker := time.NewTicker(refreshInterval)
			defer ticker.Stop()
			curETag := initialETag
			curLock := lk
			for {
				select {
				case <-refCtx.Done():
					return
				case <-ticker.C:
					ts := e.NowMS()
					curLock.RefreshedAt = ts
					b, mErr := armsync.MarshalDeterministicJSON(curLock)
					if mErr != nil {
						h.setFailed(mErr)
						e.LockRefreshEvent(mErr)
						return
					}
					rejected, nextETag, pErr := refClient.putBytes(refCtx, lockPath, b, curETag, false)
					if pErr != nil || rejected {
						if refCtx.Err() != nil {
							return
						}
						if pErr == nil {
							pErr = errors.New("lock refresh precondition failed (412)")
						}
						h.setFailed(pErr)
						e.LockRefreshEvent(pErr)
						return
					}
					// If server returned 204/200 without ETag, NEVER reuse the stale ETag;
					// re-read the lock via GET/PROPFIND to obtain the new ETag (H2).
					if strings.TrimSpace(nextETag) == "" {
						fetched, found, gErr := refClient.fetchLockETag(refCtx, lockPath)
						if refCtx.Err() != nil {
							return
						}
						if gErr != nil || !found || strings.TrimSpace(fetched) == "" {
							if gErr == nil {
								gErr = errors.New("lock refresh returned no ETag and re-read failed")
							}
							h.setFailed(gErr)
							e.LockRefreshEvent(gErr)
							return
						}
						curETag = fetched
					} else {
						curETag = nextETag
					}
					h.setRefreshed(ts)
					e.LockRefreshEvent(nil)
				}
			}
		}(etag)
	}

	return h, nil
}

func readWebDAVLastGCAt(ctx context.Context, q armsync.SQLQuerier, remoteID string) (int64, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyWebDAVLastGCAtPrefix+remoteID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read webdav last_gc_at: %w", err)
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse webdav last_gc_at %q: %w", raw, err)
	}
	return v, nil
}

func writeWebDAVLastGCAtTx(ctx context.Context, tx *sql.Tx, remoteID string, nowMS int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, metaKeyWebDAVLastGCAtPrefix+remoteID, strconv.FormatInt(nowMS, 10))
	return err
}

func hasExpiredWebDAVCandidate(m Manifest, nowMS int64, grace time.Duration) bool {
	if len(m.GCCandidates) == 0 {
		return false
	}
	graceMS := grace.Milliseconds()
	for _, firstSeen := range m.GCCandidates {
		if nowMS-firstSeen >= graceMS {
			return true
		}
	}
	return false
}

func (e *runner) pruneWebDAV(ctx context.Context, remote armsync.Remote, creds armsync.Credentials) (int, error) {
	ctx = e.PrepareHTTP(ctx)
	nowMS := e.NowMS()
	lastGCAt, err := readWebDAVLastGCAt(ctx, e.DB().Reader(), remote.ID)
	if err != nil {
		return 0, err
	}
	if lastGCAt > 0 && nowMS-lastGCAt < e.GCMinInterval().Milliseconds() {
		return 0, nil
	}

	client := newWebDAVClientWithTransfer(remote.URL, creds, e.HTTPClient(), e.TransferHTTPClient())

	// Acquire exclusive lock -> re-list locks -> abort with zero deletes if ANY
	// other non-stale lock exists (G1).
	lockHandle, err := e.acquireWebDAVLock(ctx, client, true, "after_gc_lock_before_relist")
	if err != nil {
		return 0, err
	}
	defer lockHandle.release()

	if err := e.HitWebDAVSyncPhase("after_gc_relist_before_manifest"); err != nil {
		return 0, err
	}

	// Re-read the CURRENT manifest under the exclusive lock; fail closed on any error.
	curManifest, curETag, exists, err := client.getManifest(ctx)
	if err != nil {
		return 0, fmt.Errorf("gc read webdav manifest: %w", err)
	}
	if !exists || len(curManifest.GCCandidates) == 0 {
		_ = e.DB().WithTx(ctx, func(tx *sql.Tx) error {
			return writeWebDAVLastGCAtTx(ctx, tx, remote.ID, nowMS)
		})
		return 0, nil
	}
	if strings.TrimSpace(curETag) == "" {
		return 0, errors.New("gc webdav manifest: server returned no ETag for conditional update")
	}

	// Fail closed on any SQLite read error (zero deletes).
	// Include ALL local attachment rows (any state, trashed or active, private or not, H6).
	liveSHAs, err := queryLocalRetainedAttachmentSHAs(ctx, e.DB().Reader())
	if err != nil {
		return 0, fmt.Errorf("gc read local retained attachments: %w", err)
	}

	// Build protected keep-set: committed manifest Files ∪ ALL devices' Retained
	// SHAs (H1/H6) ∪ every local SQLite attachment SHA.
	protected := make(map[string]bool, len(curManifest.Files)+len(liveSHAs))
	for _, entry := range curManifest.Files {
		if s := strings.ToLower(strings.TrimSpace(entry.SHA256)); len(s) == 64 {
			protected[s] = true
		}
	}
	for _, list := range curManifest.Retained {
		for _, rawSHA := range list {
			if s := strings.ToLower(strings.TrimSpace(rawSHA)); len(s) == 64 {
				protected[s] = true
			}
		}
	}
	for _, sha := range liveSHAs {
		if len(sha) == 64 {
			protected[sha] = true
		}
	}

	nowMS = e.NowMS()
	graceMS := e.GCGracePeriod().Milliseconds()
	var expired []string
	for rawSHA, firstSeenMS := range curManifest.GCCandidates {
		norm := strings.ToLower(strings.TrimSpace(rawSHA))
		if len(norm) != 64 || protected[norm] {
			continue
		}
		if nowMS-firstSeenMS >= graceMS {
			expired = append(expired, norm)
		}
	}
	if len(expired) == 0 {
		_ = e.DB().WithTx(ctx, func(tx *sql.Tx) error {
			return writeWebDAVLastGCAtTx(ctx, tx, remote.ID, nowMS)
		})
		return 0, nil
	}
	sort.Strings(expired)

	if err := e.HitWebDAVSyncPhase("before_gc_delete"); err != nil {
		return 0, err
	}

	deleted := make(map[string]bool, len(expired))
	for _, shaHex := range expired {
		if err := lockHandle.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
			return len(deleted), err
		}
		objPath, pErr := webdavObjectPath(shaHex)
		if pErr != nil {
			continue
		}
		if err := client.deletePath(ctx, objPath); err != nil {
			return len(deleted), fmt.Errorf("gc delete object %s: %w", objPath, err)
		}
		deleted[shaHex] = true
	}
	if len(deleted) == 0 {
		return 0, nil
	}

	// Remove deleted SHAs from gc_candidates via conditional manifest PUT.
	updatedManifest := curManifest
	updatedCandidates := make(map[string]int64, len(curManifest.GCCandidates))
	for rawSHA, ts := range curManifest.GCCandidates {
		norm := strings.ToLower(strings.TrimSpace(rawSHA))
		if len(norm) != 64 || deleted[norm] {
			continue
		}
		updatedCandidates[norm] = ts
	}
	if len(updatedCandidates) == 0 {
		updatedManifest.GCCandidates = nil
	} else {
		updatedManifest.GCCandidates = updatedCandidates
	}
	if revUUID, rErr := uuid.NewV7(); rErr == nil {
		updatedManifest.Revision = revUUID.String()
	}
	updatedManifest.PrevRevision = curManifest.Revision
	updatedManifest.DeviceName = e.DeviceName()
	updatedManifest.UpdatedAt = nowMS

	mBytes, err := armsync.MarshalDeterministicJSON(updatedManifest)
	if err != nil {
		return len(deleted), err
	}
	if err := lockHandle.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
		return len(deleted), err
	}
	rejected, newETag, err := client.putManifest(ctx, mBytes, curETag, false)
	if err != nil {
		if rejected {
			return len(deleted), armsync.ErrRevisionConflict
		}
		return len(deleted), fmt.Errorf("gc update webdav manifest: %w", err)
	}

	// The remote manifest is already updated; a failed local write only costs a
	// full merge on the next sync, so report it without failing the GC.
	if err := e.DB().WithTx(ctx, func(tx *sql.Tx) error {
		if err := writeWebDAVLastGCAtTx(ctx, tx, remote.ID, nowMS); err != nil {
			return err
		}
		// Keep sync_webdav_state aligned when curManifest was our stored revision
		// (without touching sync_webdav_base_files).
		var rawStored string
		if qErr := tx.QueryRowContext(ctx, `SELECT manifest_json FROM sync_webdav_state WHERE remote_id = ?`, remote.ID).Scan(&rawStored); qErr == nil {
			var stored Manifest
			if json.Unmarshal([]byte(rawStored), &stored) == nil && stored.Revision == curManifest.Revision {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sync_webdav_state SET manifest_json = ?, etag = ?, updated_at = ? WHERE remote_id = ?
				`, string(mBytes), newETag, nowMS, remote.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE remotes SET last_sync_rev = ? WHERE id = ?
				`, updatedManifest.Revision, remote.ID); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		slog.Warn("sync: record webdav gc result locally", "remote", remote.ID, "err", err)
	}

	return len(deleted), nil
}

// queryLocalRetainedAttachmentSHAs returns the sorted distinct SHA-256 digests
// of EVERY managed attachment row in SQLite (any state ok/remote/changed/missing,
// active or trashed, private or non-private, H6).
func queryLocalRetainedAttachmentSHAs(ctx context.Context, q armsync.SQLQuerier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT LOWER(TRIM(a.sha256))
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.link_mode = 'managed'
		  AND TRIM(COALESCE(a.sha256, '')) <> ''
		ORDER BY 1
	`)
	if err != nil {
		return nil, fmt.Errorf("query local retained attachment shas: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if len(s) == 64 {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// queryPublishableRetainedAttachmentSHAs returns the sorted distinct SHA-256
// digests of managed attachments this device may list in its manifest Retained
// set. With includePrivate=false, digests that occur only on local private
// papers are omitted unless the remote already references them (onRemote), so a
// private PDF that never reached the remote is not fingerprinted there while a
// placeholder attachment's already-uploaded object stays protected from GC.
func queryPublishableRetainedAttachmentSHAs(ctx context.Context, q armsync.SQLQuerier, includePrivate bool, onRemote map[string]bool) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT LOWER(TRIM(a.sha256)), p.private
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.link_mode = 'managed'
		  AND TRIM(COALESCE(a.sha256, '')) <> ''
		ORDER BY 1
	`)
	if err != nil {
		return nil, fmt.Errorf("query publishable retained attachment shas: %w", err)
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	for rows.Next() {
		var s string
		var private int
		if err := rows.Scan(&s, &private); err != nil {
			return nil, err
		}
		if len(s) != 64 {
			continue
		}
		if private != 0 && !includePrivate && !onRemote[s] {
			continue
		}
		seen[s] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// manifestReferencedSHAs returns every digest the manifest already lists in
// Files or in any device's Retained set.
func manifestReferencedSHAs(m Manifest) map[string]bool {
	out := make(map[string]bool, len(m.Files))
	for _, entry := range m.Files {
		if s := strings.ToLower(strings.TrimSpace(entry.SHA256)); len(s) == 64 {
			out[s] = true
		}
	}
	for _, list := range m.Retained {
		for _, raw := range list {
			if s := strings.ToLower(strings.TrimSpace(raw)); len(s) == 64 {
				out[s] = true
			}
		}
	}
	return out
}

func retainedMapsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if va[i] != vb[i] {
				return false
			}
		}
	}
	return true
}

func normalizeRetainedMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for dev, list := range in {
		dev = strings.TrimSpace(dev)
		if dev == "" {
			continue
		}
		seen := make(map[string]struct{}, len(list))
		var clean []string
		for _, raw := range list {
			s := strings.ToLower(strings.TrimSpace(raw))
			if len(s) == 64 {
				if _, ok := seen[s]; !ok {
					seen[s] = struct{}{}
					clean = append(clean, s)
				}
			}
		}
		if len(clean) > 0 {
			sort.Strings(clean)
			out[dev] = clean
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
