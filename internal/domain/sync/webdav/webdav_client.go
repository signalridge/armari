package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/retryafter"
)

const (
	// ManifestName is the object name of the manifest at the remote root.
	ManifestName          = ".armari-manifest.json"
	webdavManifestVersion = 2
)

// FileEntry records one synced file's content-addressed SHA-256 object hash,
// byte size, and monotonic logical version in the WebDAV manifest (spec.md §19.7).
type FileEntry struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Version int64  `json:"version"`
}

// Manifest is stored at <remote_url>/.armari-manifest.json to provide
// optimistic concurrency control via ETag / If-Match on content-addressed
// WebDAV remotes. Unreferenced SHAs enter GCCandidates {sha: firstSeenMs} and
// are only eligible for deletion during the exclusive-lock prune step after
// WebDAVGCGracePeriod. Retained maps deviceName -> sorted SHAs retained for
// local private papers with undownloaded remote PDFs (G6).
type Manifest struct {
	FormatVersion int                  `json:"format_version"`
	Revision      string               `json:"revision"`
	PrevRevision  string               `json:"prev_revision,omitempty"`
	DeviceName    string               `json:"device_name,omitempty"`
	UpdatedAt     int64                `json:"updated_at"`
	Files         map[string]FileEntry `json:"files"`
	Retained      map[string][]string  `json:"retained,omitempty"`
	GCCandidates  map[string]int64     `json:"gc_candidates,omitempty"`
}

func gcCandidatesEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func webdavObjectPath(shaHex string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(shaHex))
	if len(s) != 64 {
		return "", fmt.Errorf("sync: invalid object sha256 %q", shaHex)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", fmt.Errorf("sync: invalid hex object sha256 %q", shaHex)
		}
	}
	return "objects/" + s[:2] + "/" + s, nil
}

func webdavHTTPError(method, relPath string, resp *http.Response) error {
	return &armsync.HTTPStatusError{
		StatusCode: resp.StatusCode,
		RetryAfter: retryafter.Parse(resp.Header.Get("Retry-After"), time.Now()),
		Message:    fmt.Sprintf("webdav %s %s", method, relPath),
	}
}

type webdavClient struct {
	baseURL        string
	creds          armsync.Credentials
	httpClient     *http.Client
	transferClient *http.Client
	mkcolMu        sync.Mutex
	mkcolCache     map[string]bool
}

func newWebDAVClient(baseURL string, creds armsync.Credentials, httpClient *http.Client) *webdavClient {
	return newWebDAVClientWithTransfer(baseURL, creds, httpClient, nil)
}

func newWebDAVClientWithTransfer(baseURL string, creds armsync.Credentials, httpClient, transferClient *http.Client) *webdavClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if transferClient == nil {
		cloned := *httpClient
		cloned.Timeout = 0
		if cloned.Transport == nil {
			cloned.Transport = armsync.NewTransferTransport(nil)
		} else if _, ok := cloned.Transport.(*http.Transport); ok {
			cloned.Transport = armsync.NewTransferTransport(cloned.Transport)
		}
		transferClient = &cloned
	}
	return &webdavClient{
		baseURL:        strings.TrimRight(baseURL, "/"),
		creds:          creds,
		httpClient:     httpClient,
		transferClient: transferClient,
		mkcolCache:     make(map[string]bool),
	}
}

func (c *webdavClient) clone() *webdavClient {
	return &webdavClient{
		baseURL:        c.baseURL,
		creds:          c.creds,
		httpClient:     c.httpClient,
		transferClient: c.transferClient,
		mkcolCache:     make(map[string]bool),
	}
}

func (c *webdavClient) hasCachedDir(dir string) bool {
	c.mkcolMu.Lock()
	ok := c.mkcolCache[dir]
	c.mkcolMu.Unlock()
	return ok
}

func (c *webdavClient) setCachedDir(dir string) {
	c.mkcolMu.Lock()
	c.mkcolCache[dir] = true
	c.mkcolMu.Unlock()
}

func (c *webdavClient) targetURL(relPath string) string {
	parts := strings.Split(strings.TrimLeft(relPath, "/"), "/")
	escaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(p))
	}
	if len(escaped) == 0 {
		return c.baseURL + "/"
	}
	return c.baseURL + "/" + strings.Join(escaped, "/")
}

func (c *webdavClient) addAuth(req *http.Request) {
	if c.creds.Token == "" {
		return
	}
	if c.creds.Username != "" {
		req.SetBasicAuth(c.creds.Username, c.creds.Token)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.creds.Token)
	}
}

// newRequest builds an HTTP request and sanitizes any URL parse error at the
// boundary so credentials never escape into errors.
func (c *webdavClient) newRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, armsync.SanitizeError(err, c.creds.Token)
	}
	return req, nil
}

// do executes a control/metadata HTTP request and sanitizes any *url.Error
// (including redirect target URLs carrying credentials or token query params)
// at ONE boundary before the error leaves webdavClient.
func (c *webdavClient) do(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, armsync.SanitizeError(err, c.creds.Token)
	}
	return resp, nil
}

// doTransfer executes a streaming object PUT/GET request using the no-Timeout
// transfer client (bounded by ctx and transport timeouts) and sanitizes errors.
func (c *webdavClient) doTransfer(req *http.Request) (*http.Response, error) {
	resp, err := c.transferClient.Do(req)
	if err != nil {
		return nil, armsync.SanitizeError(err, c.creds.Token)
	}
	return resp, nil
}

// baseFolderPath returns the URL path of the base folder, without scheme, host
// or credentials.
func (c *webdavClient) baseFolderPath() string {
	if u, err := url.Parse(c.baseURL); err == nil && u.Path != "" {
		return u.Path
	}
	return "/"
}

func (c *webdavClient) ensureDir(ctx context.Context, relDir string) error {
	relDir = strings.Trim(relDir, "/")
	if relDir == "" || relDir == "." || c.hasCachedDir(relDir) {
		return nil
	}
	parts := strings.Split(relDir, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		if c.hasCachedDir(cur) {
			continue
		}
		req, err := c.newRequest(ctx, "MKCOL", c.targetURL(cur)+"/", nil)
		if err != nil {
			return err
		}
		c.addAuth(req)
		resp, err := c.do(req)
		if err != nil {
			return fmt.Errorf("MKCOL %s: %w", cur, err)
		}
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusCreated, http.StatusOK, http.StatusNoContent,
			http.StatusMethodNotAllowed, http.StatusMovedPermanently:
			// 405 Method Not Allowed is standard WebDAV when collection already exists.
			c.setCachedDir(cur)
		case http.StatusConflict:
			// 409 means a parent collection is missing. Parents under the base
			// folder are created first, so the missing one is the base folder.
			return &armsync.RemoteBaseMissingError{Folder: c.baseFolderPath()}
		default:
			if resp.StatusCode >= 400 {
				return webdavHTTPError("MKCOL", cur, resp)
			}
			c.setCachedDir(cur)
		}
	}
	return nil
}

func (c *webdavClient) getBytes(ctx context.Context, relPath string) (data []byte, etag string, found bool, err error) {
	req, err := c.newRequest(ctx, http.MethodGet, c.targetURL(relPath), nil)
	if err != nil {
		return nil, "", false, err
	}
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", false, webdavHTTPError("GET", relPath, resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", false, err
	}
	return body, resp.Header.Get("ETag"), true, nil
}

func (c *webdavClient) objectExists(ctx context.Context, shaHex string) (bool, error) {
	objPath, err := webdavObjectPath(shaHex)
	if err != nil {
		return false, err
	}
	req, err := c.newRequest(ctx, http.MethodHead, c.targetURL(objPath), nil)
	if err != nil {
		return false, err
	}
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		// Minimal WebDAV servers may not implement HEAD; verify via GET.
		_, _, found, gErr := c.getBytes(ctx, objPath)
		return found, gErr
	default:
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true, nil
		}
		return false, webdavHTTPError("HEAD", objPath, resp)
	}
}

func (c *webdavClient) getObjectBytes(ctx context.Context, shaHex string) ([]byte, error) {
	objPath, err := webdavObjectPath(shaHex)
	if err != nil {
		return nil, err
	}
	data, _, found, err := c.getBytes(ctx, objPath)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("sync: missing webdav object %s", objPath)
	}
	sum := sha256.Sum256(data)
	gotSHA := hex.EncodeToString(sum[:])
	wantSHA := strings.ToLower(strings.TrimSpace(shaHex))
	if gotSHA != wantSHA {
		return nil, fmt.Errorf("sync: webdav object %s sha256 mismatch: got %s, want %s", objPath, gotSHA, wantSHA)
	}
	return data, nil
}

func (c *webdavClient) getObjectToFile(ctx context.Context, shaHex, dstPath string) error {
	objPath, err := webdavObjectPath(shaHex)
	if err != nil {
		return err
	}
	wantSHA := strings.ToLower(strings.TrimSpace(shaHex))

	req, err := c.newRequest(ctx, http.MethodGet, c.targetURL(objPath), nil)
	if err != nil {
		return err
	}
	c.addAuth(req)
	resp, err := c.doTransfer(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("sync: missing webdav object %s: %w", objPath, webdavHTTPError("GET", objPath, resp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return webdavHTTPError("GET", objPath, resp)
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".armari-dav-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		return fmt.Errorf("sync: webdav object %s sha256 mismatch: got %s, want %s", objPath, gotSHA, wantSHA)
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	armsync.SyncDir(filepath.Dir(dstPath))
	return nil
}

// putObjectBytes uploads a content-addressed object to objects/<aa>/<sha256>.
// When unconditional is true (e.g. the SHA is in gc_candidates), it issues an
// unconditional PUT and never trusts 412. Otherwise it uses If-None-Match: *
// and treats 412 as already-present.
func (c *webdavClient) putObjectBytes(ctx context.Context, shaHex string, data []byte, unconditional bool) error {
	objPath, err := webdavObjectPath(shaHex)
	if err != nil {
		return err
	}
	rejected, _, err := c.putBytes(ctx, objPath, data, "", !unconditional)
	if !unconditional && rejected {
		return nil
	}
	return err
}

// putObjectFile streams a content-addressed file to objects/<aa>/<sha256>.
// When unconditional is true (e.g. the SHA is in gc_candidates), it issues an
// unconditional PUT and never trusts 412.
func (c *webdavClient) putObjectFile(ctx context.Context, shaHex, localPath string, unconditional bool) error {
	objPath, err := webdavObjectPath(shaHex)
	if err != nil {
		return err
	}
	if dir := path.Dir(objPath); dir != "." && dir != "" {
		if err := c.ensureDir(ctx, dir); err != nil {
			return err
		}
	}
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodPut, c.targetURL(objPath), f)
	if err != nil {
		return err
	}
	req.ContentLength = fi.Size()
	if !unconditional {
		req.Header.Set("If-None-Match", "*")
	}
	c.addAuth(req)
	resp, err := c.doTransfer(req)
	if err != nil {
		return fmt.Errorf("PUT %s: %w", objPath, err)
	}
	_ = resp.Body.Close()
	if !unconditional && resp.StatusCode == http.StatusPreconditionFailed {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return webdavHTTPError("PUT", objPath, resp)
	}
	return nil
}

func (c *webdavClient) putBytes(ctx context.Context, relPath string, data []byte, ifMatch string, ifNoneMatch bool) (preconditionFailed bool, etag string, err error) {
	ifMatch = strings.TrimSpace(ifMatch)
	if path.Base(relPath) == ManifestName {
		if !ifNoneMatch && ifMatch == "" {
			return false, "", errors.New("sync: refusing unconditional webdav manifest PUT without If-Match or If-None-Match")
		}
		if ifNoneMatch && ifMatch != "" {
			return false, "", errors.New("sync: refusing ambiguous webdav manifest PUT with both If-Match and If-None-Match")
		}
	}
	if dir := path.Dir(relPath); dir != "." && dir != "" {
		if err := c.ensureDir(ctx, dir); err != nil {
			return false, "", err
		}
	}
	req, err := c.newRequest(ctx, http.MethodPut, c.targetURL(relPath), bytes.NewReader(data))
	if err != nil {
		return false, "", err
	}
	req.ContentLength = int64(len(data))
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if ifNoneMatch {
		req.Header.Set("If-None-Match", "*")
	}
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return false, "", fmt.Errorf("PUT %s: %w", relPath, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return true, "", webdavHTTPError("PUT", relPath, resp)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", webdavHTTPError("PUT", relPath, resp)
	}
	return false, resp.Header.Get("ETag"), nil
}

// putManifest conditionally writes the WebDAV manifest. It enforces the
// invariant that .armari-manifest.json is never written without an HTTP
// precondition: either a non-empty If-Match ETag or If-None-Match: *.
func (c *webdavClient) putManifest(ctx context.Context, data []byte, ifMatch string, ifNoneMatch bool) (preconditionFailed bool, etag string, err error) {
	ifMatch = strings.TrimSpace(ifMatch)
	if !ifNoneMatch && ifMatch == "" {
		return false, "", errors.New("sync: refusing unconditional webdav manifest PUT without If-Match or If-None-Match")
	}
	if ifNoneMatch && ifMatch != "" {
		return false, "", errors.New("sync: refusing ambiguous webdav manifest PUT with both If-Match and If-None-Match")
	}
	return c.putBytes(ctx, ManifestName, data, ifMatch, ifNoneMatch)
}

func (c *webdavClient) deletePath(ctx context.Context, relPath string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, c.targetURL(relPath), nil)
	if err != nil {
		return err
	}
	c.addAuth(req)
	resp, err := c.do(req)
	if err != nil {
		return fmt.Errorf("DELETE %s: %w", relPath, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return webdavHTTPError("DELETE", relPath, resp)
	}
	return nil
}

func parseWebDAVManifestBytes(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse webdav manifest: %w", err)
	}
	if m.Files == nil {
		m.Files = make(map[string]FileEntry)
	}
	return m, nil
}

func (c *webdavClient) getManifest(ctx context.Context) (Manifest, string, bool, error) {
	emptyManifest := func() Manifest {
		return Manifest{
			FormatVersion: webdavManifestVersion,
			Files:         make(map[string]FileEntry),
		}
	}
	data, etag, found, err := c.getBytes(ctx, ManifestName)
	if err != nil {
		return Manifest{}, "", false, err
	}
	if !found {
		return emptyManifest(), "", false, nil
	}
	if strings.TrimSpace(etag) != "" {
		m, uErr := parseWebDAVManifestBytes(data)
		if uErr != nil {
			return Manifest{}, "", true, uErr
		}
		return m, etag, true, nil
	}

	// GET omitted ETag: never pair the unbracketed body with a later PROPFIND
	// ETag (a peer could commit in between). Bracket GET between two PROPFIND
	// <d:getetag/> reads and accept the body only when both ETags match.
	etag1, pfFound, pfErr := c.propfindETag(ctx, ManifestName)
	if pfErr != nil {
		return Manifest{}, "", true, pfErr
	}
	if !pfFound {
		return emptyManifest(), "", false, nil
	}
	if strings.TrimSpace(etag1) == "" {
		return Manifest{}, "", true, errors.New("sync: server does not support ETags; WebDAV sync requires them")
	}
	for attempt := 0; attempt <= armsync.MaxPushRetries; attempt++ {
		data2, getETag2, found2, err := c.getBytes(ctx, ManifestName)
		if err != nil {
			return Manifest{}, "", false, err
		}
		if !found2 {
			return emptyManifest(), "", false, nil
		}
		if strings.TrimSpace(getETag2) != "" {
			m2, uErr := parseWebDAVManifestBytes(data2)
			if uErr != nil {
				return Manifest{}, "", true, uErr
			}
			return m2, getETag2, true, nil
		}
		etag2, pfFound2, pfErr2 := c.propfindETag(ctx, ManifestName)
		if pfErr2 != nil {
			return Manifest{}, "", true, pfErr2
		}
		if !pfFound2 {
			return emptyManifest(), "", false, nil
		}
		if strings.TrimSpace(etag2) == "" {
			return Manifest{}, "", true, errors.New("sync: server does not support ETags; WebDAV sync requires them")
		}
		if etag1 == etag2 {
			m2, uErr := parseWebDAVManifestBytes(data2)
			if uErr != nil {
				return Manifest{}, "", true, uErr
			}
			return m2, etag1, true, nil
		}
		etag1 = etag2
	}
	return Manifest{}, "", true, fmt.Errorf("webdav manifest ETag changed during PROPFIND-bracketed read: %w", armsync.ErrRevisionConflict)
}

// loadWebDAVStateFromSQLite loads the last committed manifest and base metadata
// files from SQLite (single commit point with Import).
func loadWebDAVStateFromSQLite(ctx context.Context, q armsync.SQLQuerier, remoteID string) (Manifest, *armsync.MapTreeReader, error) {
	m := Manifest{
		FormatVersion: webdavManifestVersion,
		Files:         make(map[string]FileEntry),
	}
	baseTree := &armsync.MapTreeReader{Files: make(map[string][]byte)}

	var manifestRaw string
	err := q.QueryRowContext(ctx, `SELECT manifest_json FROM sync_webdav_state WHERE remote_id = ?`, remoteID).Scan(&manifestRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, nil, fmt.Errorf("read sync_webdav_state: %w", err)
	}
	if err == nil && strings.TrimSpace(manifestRaw) != "" {
		if uErr := json.Unmarshal([]byte(manifestRaw), &m); uErr != nil {
			return m, nil, fmt.Errorf("decode sync_webdav_state manifest: %w", uErr)
		}
		if m.Files == nil {
			m.Files = make(map[string]FileEntry)
		}
	}

	rows, err := q.QueryContext(ctx, `SELECT path, content FROM sync_webdav_base_files WHERE remote_id = ?`, remoteID)
	if err != nil {
		return m, nil, fmt.Errorf("read sync_webdav_base_files: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var content []byte
		if err := rows.Scan(&p, &content); err != nil {
			return m, nil, err
		}
		baseTree.Files[p] = append([]byte(nil), content...)
	}
	if err := rows.Err(); err != nil {
		return m, nil, err
	}
	return m, baseTree, nil
}

func saveWebDAVStateTx(ctx context.Context, tx *sql.Tx, remoteID string, m Manifest, etag string, baseFiles map[string][]byte, syncStartAt int64) error {
	mBytes, err := armsync.MarshalDeterministicJSON(m)
	if err != nil {
		return fmt.Errorf("marshal sync_webdav_state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_webdav_state (remote_id, manifest_json, etag, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(remote_id) DO UPDATE SET
			manifest_json = excluded.manifest_json,
			etag = excluded.etag,
			updated_at = excluded.updated_at
	`, remoteID, string(mBytes), etag, syncStartAt); err != nil {
		return fmt.Errorf("upsert sync_webdav_state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sync_webdav_base_files WHERE remote_id = ?`, remoteID); err != nil {
		return fmt.Errorf("clear sync_webdav_base_files: %w", err)
	}
	for _, rel := range armsync.SortedMapKeys(baseFiles) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sync_webdav_base_files (remote_id, path, content)
			VALUES (?, ?, ?)
		`, remoteID, rel, baseFiles[rel]); err != nil {
			return fmt.Errorf("insert sync_webdav_base_files %s: %w", rel, err)
		}
	}
	return nil
}

type webdavBinaryTarget struct {
	localDiskPath       string
	expectedSHA         string
	expectedSize        int64
	remoteEntry         *FileEntry
	fallbackRemoteEntry FileEntry
}

func normalizeSHAList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if s := strings.ToLower(strings.TrimSpace(raw)); len(s) == 64 {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

func retainedSetsEqual(published, actual []string) bool {
	p := normalizeSHAList(published)
	a := normalizeSHAList(actual)
	if len(p) != len(a) {
		return false
	}
	for i := range p {
		if p[i] != a[i] {
			return false
		}
	}
	return true
}

func (e *runner) publishRetainedFollowupManifest(
	ctx context.Context,
	client *webdavClient,
	syncLock *webdavLockHandle,
	deviceID string,
	actualRetained []string,
	curManifest Manifest,
	curETag string,
) (Manifest, string, bool, error) {
	desired := normalizeSHAList(actualRetained)
	for attempt := 0; attempt <= armsync.MaxPushRetries; attempt++ {
		if err := syncLock.checkValid(e.NowMS(), e.LockStaleTimeout()); err != nil {
			return Manifest{}, "", false, err
		}
		if attempt > 0 || strings.TrimSpace(curETag) == "" {
			m, etag, exists, err := client.getManifest(ctx)
			if err != nil {
				return Manifest{}, "", false, err
			}
			if !exists {
				return Manifest{}, "", false, fmt.Errorf("sync: webdav manifest %s unexpectedly missing during post-import reconciliation", ManifestName)
			}
			curManifest = m
			curETag = etag
		}
		if retainedSetsEqual(curManifest.Retained[deviceID], desired) {
			return curManifest, curETag, false, nil
		}

		nowMS := e.NowMS()
		revUUID, err := uuid.NewV7()
		if err != nil {
			return Manifest{}, "", false, err
		}
		nextManifest := curManifest
		nextManifest.FormatVersion = webdavManifestVersion
		nextManifest.Revision = revUUID.String()
		nextManifest.PrevRevision = curManifest.Revision
		nextManifest.DeviceName = e.DeviceName()
		nextManifest.UpdatedAt = nowMS

		prevDeviceRetained := normalizeSHAList(curManifest.Retained[deviceID])
		nextRetained := normalizeRetainedMap(curManifest.Retained)
		if nextRetained == nil {
			nextRetained = make(map[string][]string)
		}
		if len(desired) > 0 {
			nextRetained[deviceID] = desired
		} else {
			delete(nextRetained, deviceID)
		}
		nextManifest.Retained = normalizeRetainedMap(nextRetained)

		// Compute full post-trim referenced set (Files ∪ Retained[*]):
		// - Any SHA dropped from Retained[deviceID] that is no longer referenced
		//   anywhere enters gc_candidates with firstSeenMs = nowMS.
		// - Any SHA in the referenced set is removed from gc_candidates.
		nextReferenced := make(map[string]bool, len(nextManifest.Files)+len(desired))
		for _, entry := range nextManifest.Files {
			if s := strings.ToLower(strings.TrimSpace(entry.SHA256)); len(s) == 64 {
				nextReferenced[s] = true
			}
		}
		for _, list := range nextManifest.Retained {
			for _, s := range list {
				if len(s) == 64 {
					nextReferenced[s] = true
				}
			}
		}
		nextCandidates := make(map[string]int64, len(curManifest.GCCandidates))
		for rawSHA, ts := range curManifest.GCCandidates {
			if s := strings.ToLower(strings.TrimSpace(rawSHA)); len(s) == 64 {
				nextCandidates[s] = ts
			}
		}
		for _, oldSHA := range prevDeviceRetained {
			if !nextReferenced[oldSHA] {
				if _, exists := nextCandidates[oldSHA]; !exists {
					nextCandidates[oldSHA] = nowMS
				}
			}
		}
		for sha := range nextReferenced {
			delete(nextCandidates, sha)
		}
		if len(nextCandidates) > 0 {
			nextManifest.GCCandidates = nextCandidates
		} else {
			nextManifest.GCCandidates = nil
		}

		mBytes, err := armsync.MarshalDeterministicJSON(nextManifest)
		if err != nil {
			return Manifest{}, "", false, err
		}
		rejected, newETag, err := client.putManifest(ctx, mBytes, curETag, false)
		if err != nil {
			if rejected {
				continue
			}
			return Manifest{}, "", false, err
		}
		return nextManifest, newETag, true, nil
	}
	return Manifest{}, "", false, armsync.ErrRevisionConflict
}

func (e *runner) downloadWebDAVAttachmentToPath(ctx context.Context, remote armsync.Remote, creds armsync.Credentials, relPath, expectedSHA, dstPath string) error {
	ctx = e.PrepareHTTP(ctx)
	client := newWebDAVClientWithTransfer(remote.URL, creds, e.HTTPClient(), e.TransferHTTPClient())
	shaHex := strings.ToLower(strings.TrimSpace(expectedSHA))
	if shaHex == "" {
		manifest, _, exists, err := client.getManifest(ctx)
		if err != nil {
			return fmt.Errorf("fetch webdav manifest: %w", err)
		}
		if !exists {
			return fmt.Errorf("sync: webdav manifest not found for %s", relPath)
		}
		entry, ok := manifest.Files[filepath.ToSlash(relPath)]
		if !ok || strings.TrimSpace(entry.SHA256) == "" {
			return fmt.Errorf("sync: attachment %s not found in webdav manifest", relPath)
		}
		shaHex = strings.ToLower(strings.TrimSpace(entry.SHA256))
	}
	return client.getObjectToFile(ctx, shaHex, dstPath)
}

func readMetaTreeFromDisk(libraryDir string, relPaths []string) (*armsync.MapTreeReader, error) {
	tree := &armsync.MapTreeReader{Files: make(map[string][]byte)}
	for _, rel := range relPaths {
		if !armsync.IsSyncMetaPath(rel) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(libraryDir, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		tree.Files[rel] = b
	}
	return tree, nil
}
