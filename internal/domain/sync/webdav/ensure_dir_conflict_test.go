package webdav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
)

// A 409 on MKCOL means the parent collection is missing. ensureDir used to
// swallow it, so sync failed much later with an opaque "HTTP 409".
func TestEnsureDirMissingBaseFolderFailsFast(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "MKCOL" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := newWebDAVClient(srv.URL+"/dav/armari", armsync.Credentials{}, srv.Client())
	err := client.ensureDir(context.Background(), "objects/ab")
	if !errors.Is(err, armsync.ErrRemoteBaseMissing) {
		t.Fatalf("ensureDir on 409 = %v, want ErrRemoteBaseMissing", err)
	}
	if !strings.Contains(err.Error(), "/dav/armari") {
		t.Fatalf("error %q does not name the base folder", err)
	}
	var be *armsync.RemoteBaseMissingError
	if !errors.As(err, &be) || be.Folder != "/dav/armari" {
		t.Fatalf("error %v does not carry the base folder, got %+v", err, be)
	}
}
