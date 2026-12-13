// Package evalpaths resolves the on-disk roots of the large, non-committed
// evaluation assets: the offline embedding-model vault and the real-PDF
// corpus. Both default to a per-user cache directory.
package evalpaths

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	// EnvModels overrides the models directory.
	EnvModels = "ARMARI_EVAL_MODELS"
	// EnvPDFs overrides the PDF corpus directory.
	EnvPDFs = "ARMARI_EVAL_PDFS"
)

// ModelsDir returns the directory that holds the offline model vault
// (`cache/<org>--<name>` below it). Resolution order: ARMARI_EVAL_MODELS;
// <os.UserCacheDir()>/armari-eval/models. The returned path is not
// guaranteed to exist.
func ModelsDir() string {
	return resolve(EnvModels, "models")
}

// PDFsDir returns the directory that holds the real-PDF corpus
// (<arxiv_id>.pdf files), resolved like [ModelsDir] with ARMARI_EVAL_PDFS
// and the default <os.UserCacheDir()>/armari-eval/pdfs-1k.
func PDFsDir() string {
	return resolve(EnvPDFs, "pdfs-1k")
}

func resolve(env, leaf string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return filepath.Clean(v)
	}
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		return filepath.Join(base, "armari-eval", leaf)
	}
	return filepath.Join(os.TempDir(), "armari-eval", leaf)
}
