package webui

import (
	"testing"
	"testing/fstest"
)

func TestCheckFSRequiresProductionIndexHTML(t *testing.T) {
	if _, ok := CheckFS(nil); ok {
		t.Fatal("expected nil FS to report false")
	}
	if _, ok := CheckFS(fstest.MapFS{".placeholder": {Data: []byte("stub")}}); ok {
		t.Fatal("expected FS without index.html to report false")
	}
	if _, ok := CheckFS(fstest.MapFS{
		"index.html":      {Data: []byte("<!doctype html>")},
		"reader-dev.html": {Data: []byte("<!doctype html>")},
	}); ok {
		t.Fatal("expected FS containing reader-dev.html to be rejected")
	}
	got, ok := CheckFS(fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}})
	if !ok || got == nil {
		t.Fatal("expected FS with production index.html to report true")
	}
	if gotGZ, ok := CheckFS(fstest.MapFS{"index.html.gz": {Data: []byte("gz")}}); !ok || gotGZ == nil {
		t.Fatal("expected FS with pre-compressed index.html.gz to report true")
	}
	if _, ok := CheckFS(fstest.MapFS{
		"index.html.gz":      {Data: []byte("gz")},
		"reader-dev.html.gz": {Data: []byte("gz")},
	}); ok {
		t.Fatal("expected FS containing reader-dev.html.gz to be rejected")
	}
}
