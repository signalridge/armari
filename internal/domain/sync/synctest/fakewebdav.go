package synctest

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
)

// manifestName is the WebDAV manifest object name the fake server treats
// specially (race injection on the first manifest PUT).
const manifestName = ".armari-manifest.json"

// FakeWebDAVServer is an in-memory RFC 4918 WebDAV server for tests: basic
// auth, MKCOL, PROPFIND (Depth 1), HEAD, GET, PUT with If-Match and
// If-None-Match, and DELETE. Tests read and mutate Files and Etags directly
// while holding Mu.
type FakeWebDAVServer struct {
	Mu          sync.Mutex
	Files       map[string][]byte
	Etags       map[string]string
	Dirs        map[string]bool
	Seq         int
	Username    string
	Password    string
	InjectOnce  bool
	OnFirstPutM func()
}

// NewFakeWebDAVServer returns an empty server; an empty pass disables auth.
func NewFakeWebDAVServer(user, pass string) *FakeWebDAVServer {
	return &FakeWebDAVServer{
		Files:    make(map[string][]byte),
		Etags:    make(map[string]string),
		Dirs:     map[string]bool{"": true},
		Username: user,
		Password: pass,
	}
}

// ServeHTTP implements http.Handler.
func (s *FakeWebDAVServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Password != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != s.Username || p != s.Password {
			w.Header().Set("WWW-Authenticate", `Basic realm="webdav"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	rel := strings.Trim(r.URL.Path, "/")
	switch r.Method {
	case "MKCOL":
		s.Mu.Lock()
		defer s.Mu.Unlock()
		if s.Dirs[rel] {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.Dirs[rel] = true
		w.WriteHeader(http.StatusCreated)
	case "PROPFIND":
		s.Mu.Lock()
		dirExists := s.Dirs[rel]
		prefix := rel + "/"
		if rel == "" {
			prefix = ""
		}
		seen := make(map[string]struct{})
		var children []string
		for k := range s.Files {
			if prefix == "" || strings.HasPrefix(k, prefix) {
				rem := strings.TrimPrefix(k, prefix)
				if rem != "" && !strings.Contains(rem, "/") {
					dirExists = true
					if _, ok := seen[rem]; !ok {
						seen[rem] = struct{}{}
						children = append(children, rem)
					}
				}
			}
		}
		s.Mu.Unlock()
		if !dirExists {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write(buildPropfindXML(r.URL.Path, children))
	case http.MethodHead:
		s.Mu.Lock()
		_, ok := s.Files[rel]
		etag := s.Etags[rel]
		s.Mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.Mu.Lock()
		data, ok := s.Files[rel]
		etag := s.Etags[rel]
		s.Mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.Mu.Lock()
		defer s.Mu.Unlock()

		if (rel == manifestName || strings.HasSuffix(rel, "/"+manifestName)) && s.InjectOnce && s.OnFirstPutM != nil {
			s.InjectOnce = false
			// Mutate server ETag before checking If-Match to simulate another device winning the race.
			s.Seq++
			s.Etags[rel] = fmt.Sprintf(`"race-%d"`, s.Seq)
			s.OnFirstPutM()
		}

		curETag, exists := s.Etags[rel]
		if ifNone := r.Header.Get("If-None-Match"); ifNone == "*" && exists {
			http.Error(w, "already exists", http.StatusPreconditionFailed)
			return
		}
		if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && (!exists || ifMatch != curETag) {
			http.Error(w, "etag mismatch", http.StatusPreconditionFailed)
			return
		}

		s.Seq++
		newETag := fmt.Sprintf(`"v-%d"`, s.Seq)
		s.Files[rel] = append([]byte(nil), body...)
		s.Etags[rel] = newETag
		w.Header().Set("ETag", newETag)
		if exists {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
	case http.MethodDelete:
		s.Mu.Lock()
		delete(s.Files, rel)
		delete(s.Etags, rel)
		s.Mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// buildPropfindXML renders an RFC 4918 Depth: 1 multistatus XML
// response for dirPath and its direct child names (used in tests).
func buildPropfindXML(reqPath string, childNames []string) []byte {
	var b bytes.Buffer
	dir := strings.TrimRight(reqPath, "/")
	if dir == "" {
		dir = "/"
	}
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
	b.WriteString(`<d:response><d:href>`)
	_ = xml.EscapeText(&b, []byte(dir+"/"))
	b.WriteString(`</d:href></d:response>`)
	for _, name := range childNames {
		b.WriteString(`<d:response><d:href>`)
		child := path.Join(dir, name)
		_ = xml.EscapeText(&b, []byte(child))
		b.WriteString(`</d:href></d:response>`)
	}
	b.WriteString(`</d:multistatus>`)
	return b.Bytes()
}
