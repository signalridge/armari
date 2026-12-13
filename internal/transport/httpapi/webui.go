package httpapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/pdfiumwasm"
)

const webUICSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; worker-src 'self' blob:; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

var (
	pdfiumETagOnce     sync.Once
	pdfiumETagGzip     string
	pdfiumETagIdentity string
)

func getPDFiumETags() (etagGzip, etagIdentity string) {
	pdfiumETagOnce.Do(func() {
		sum := sha256.Sum256(pdfiumwasm.Gzipped())
		tag := hex.EncodeToString(sum[:8])
		pdfiumETagGzip = `"` + tag + `-gzip"`
		pdfiumETagIdentity = `"` + tag + `"`
	})
	return pdfiumETagGzip, pdfiumETagIdentity
}

func (h *apiHandler) handleWebUIRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui/", http.StatusPermanentRedirect)
}

// acceptsGzip parses RFC 9110 §12.5.3 Accept-Encoding quality values, honoring
// explicit q=0 exclusions (e.g. "gzip;q=0, identity;q=1") and wildcard weights.
func acceptsGzip(r *http.Request) bool {
	hdr := r.Header.Get("Accept-Encoding")
	if strings.TrimSpace(hdr) == "" {
		return false
	}
	var (
		gzipSeen bool
		gzipQ    float64
		starSeen bool
		starQ    float64
	)
	for _, rawPart := range strings.Split(hdr, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		segs := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(segs[0]))
		q := 1.0
		validQ := true
		for _, param := range segs[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) != 2 {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					validQ = false
				} else {
					q = parsed
				}
			}
		}
		if !validQ {
			continue
		}
		switch coding {
		case "gzip", "x-gzip":
			if !gzipSeen || q > gzipQ {
				gzipQ = q
			}
			gzipSeen = true
		case "*":
			if !starSeen || q > starQ {
				starQ = q
			}
			starSeen = true
		}
	}
	if gzipSeen {
		return gzipQ > 0
	}
	if starSeen {
		return starQ > 0
	}
	return false
}

// ifNoneMatchMatches checks RFC 9110 §13.1.2 weak-comparison matching of an
// If-None-Match header against a strong entity tag.
func ifNoneMatchMatches(hdr, etag string) bool {
	if strings.TrimSpace(hdr) == "" || etag == "" {
		return false
	}
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "W/")
		return s
	}
	target := norm(etag)
	for _, item := range strings.Split(hdr, ",") {
		t := strings.TrimSpace(item)
		if t == "*" || norm(t) == target {
			return true
		}
	}
	return false
}

func isSharedPDFiumMarker(webFS fs.FS, relPath string) bool {
	if !strings.HasPrefix(relPath, "assets/pdfium") || !strings.HasSuffix(relPath, ".wasm") {
		return false
	}
	fi, err := fs.Stat(webFS, relPath+".shared")
	return err == nil && !fi.IsDir()
}

func statWebAsset(webFS fs.FS, rel string) (fsPath string, info fs.FileInfo, preCompressed bool, err error) {
	if fi, serr := fs.Stat(webFS, rel); serr == nil && !fi.IsDir() {
		return rel, fi, false, nil
	}
	if fi, serr := fs.Stat(webFS, rel+".gz"); serr == nil && !fi.IsDir() {
		return rel + ".gz", fi, true, nil
	}
	return "", nil, false, fs.ErrNotExist
}

func (h *apiHandler) newWebUIHandler(webFS fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if webFS == nil {
			h.writeOpError(w, r, errs.New(errs.CodeUnavailable, "Web UI bundle is not embedded in this build"))
			return
		}

		setWebUISecurityHeaders(w)

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "method not allowed"))
			return
		}

		rawRel := strings.TrimPrefix(r.URL.Path, "/ui")
		rawRel = strings.TrimPrefix(rawRel, "/")
		cleanRel := strings.TrimPrefix(path.Clean("/"+rawRel), "/")
		if cleanRel == "" || cleanRel == "." {
			cleanRel = "index.html"
		}
		if !fs.ValidPath(cleanRel) ||
			cleanRel == "reader-dev.html" ||
			cleanRel == "reader-dev.html.gz" ||
			strings.HasPrefix(cleanRel, "assets/reader-dev-") ||
			strings.HasSuffix(cleanRel, ".shared") {
			http.NotFound(w, r)
			return
		}

		target := cleanRel
		fsPath, info, preCompressed, err := statWebAsset(webFS, target)
		if err != nil {
			if isSharedPDFiumMarker(webFS, cleanRel) {
				serveSharedPDFiumWasm(w, r, path.Base(cleanRel))
				return
			}
			if fi, serr := fs.Stat(webFS, target); serr == nil && fi.IsDir() {
				target = path.Join(target, "index.html")
				fsPath, info, preCompressed, err = statWebAsset(webFS, target)
			}
		}
		if err != nil {
			if path.Ext(cleanRel) != "" {
				http.NotFound(w, r)
				return
			}
			// Client-side SPA route fallback to index.html.
			target = "index.html"
			fsPath, info, preCompressed, err = statWebAsset(webFS, target)
			if err != nil {
				http.NotFound(w, r)
				return
			}
		}

		f, err := webFS.Open(fsPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer func() { _ = f.Close() }()

		if target == "index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
		} else {
			if ct := webUIMimeType(target); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			if strings.HasPrefix(target, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
		}

		if preCompressed {
			gzBytes, rerr := io.ReadAll(f)
			if rerr != nil {
				h.writeOpError(w, r, errs.Wrap(errs.CodeInternal, "read compressed Web UI asset", rerr))
				return
			}
			sum := sha256.Sum256(gzBytes)
			tag := hex.EncodeToString(sum[:8])
			servePrecompressed(w, r, path.Base(target), info.ModTime(), gzBytes, `"`+tag+`-gzip"`, `"`+tag+`"`, func() ([]byte, error) {
				zr, zerr := gzip.NewReader(bytes.NewReader(gzBytes))
				if zerr != nil {
					return nil, zerr
				}
				raw, derr := io.ReadAll(zr)
				_ = zr.Close()
				return raw, derr
			})
			return
		}

		rs, ok := f.(io.ReadSeeker)
		if !ok {
			h.writeOpError(w, r, errs.New(errs.CodeInternal, "Web UI asset filesystem is not seekable"))
			return
		}
		http.ServeContent(w, r, path.Base(target), info.ModTime(), rs)
	})
}

func servePrecompressed(
	w http.ResponseWriter,
	r *http.Request,
	name string,
	modTime time.Time,
	gzBytes []byte,
	etagGzip string,
	etagIdentity string,
	decompress func() ([]byte, error),
) {
	w.Header().Add("Vary", "Accept-Encoding")

	// Never satisfy Range requests against compressed .gz bytes: serve Range
	// requests from the uncompressed identity representation so Content-Range
	// and byte offsets operate on true uncompressed bytes (RFC 9110 §14.1.2).
	if r.Header.Get("Range") == "" && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", etagGzip)
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etagGzip) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(gzBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(gzBytes)
		}
		return
	}

	raw, err := decompress()
	if err != nil {
		http.Error(w, "asset unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", etagIdentity)
	http.ServeContent(w, r, name, modTime, bytes.NewReader(raw))
}

func serveSharedPDFiumWasm(w http.ResponseWriter, r *http.Request, name string) {
	w.Header().Set("Content-Type", "application/wasm")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	etagGZ, etagID := getPDFiumETags()
	servePrecompressed(w, r, name, time.Time{}, pdfiumwasm.Gzipped(), etagGZ, etagID, pdfiumwasm.Bytes)
}

func setWebUISecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", webUICSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func webUIMimeType(relPath string) string {
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".woff2":
		return "font/woff2"
	default:
		return mime.TypeByExtension(ext)
	}
}
