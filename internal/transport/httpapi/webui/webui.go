// Package webui provides the embedded frontend Web UI bundle for headless serving.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embedded embed.FS

// FS returns the embedded Web UI asset filesystem and true when index.html was
// bundled at build time (by building with `--base=/ui/ --outDir internal/transport/httpapi/webui/dist`
// before `go build`). When only the placeholder is present (e.g., running
// `go test` on a fresh checkout), it returns (nil, false).
func FS() (fs.FS, bool) {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		return nil, false
	}
	return CheckFS(sub)
}

// CheckFS reports whether fsys contains a production Web UI entrypoint
// (index.html or pre-compressed index.html.gz) and excludes dev benchmark
// pages such as reader-dev.html.
func CheckFS(fsys fs.FS) (fs.FS, bool) {
	if fsys == nil {
		return nil, false
	}
	hasIndex := false
	for _, name := range []string{"index.html", "index.html.gz"} {
		if info, err := fs.Stat(fsys, name); err == nil && !info.IsDir() {
			hasIndex = true
			break
		}
	}
	if !hasIndex {
		return nil, false
	}
	for _, dev := range []string{"reader-dev.html", "reader-dev.html.gz"} {
		if _, derr := fs.Stat(fsys, dev); derr == nil {
			return nil, false
		}
	}
	return fsys, true
}
