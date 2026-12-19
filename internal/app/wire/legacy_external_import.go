package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/store"
)

const settingLegacyExternalParsesV2 = "index.legacy_external_parses_v2"

type legacyExternalParseRef struct {
	AttachmentID  string `json:"attachmentId"`
	PaperID       string `json:"paperId"`
	SHA256        string `json:"sha256"`
	Parser        string `json:"parser"`
	ParserVersion string `json:"parserVersion"`
	ConfigHash    string `json:"configHash"`
	ArtifactDir   string `json:"artifactDir"`
}

// ImportLegacyExternalParses performs a one-shot migration import of current,
// SHA-matched non-builtin external parsed_docs (captured in
// settings['index.legacy_external_parses_v2'] by 0002_paper_index.sql before
// dropping parsed_docs) by reading their existing derived/*/doc.json files
// inside libraryDir into paper_docs + paper_body_fts without re-running paid
// cloud/external parsers. Missing or unreadable artifacts are logged cleanly
// so builtin fallback can cover them.
func ImportLegacyExternalParses(ctx context.Context, db *store.DB, libraryDir string, logger *slog.Logger) (imported int, missing int, err error) {
	if db == nil {
		return 0, 0, nil
	}
	var raw string
	qErr := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settingLegacyExternalParsesV2).Scan(&raw)
	if errors.Is(qErr, sql.ErrNoRows) || strings.TrimSpace(raw) == "" {
		return 0, 0, nil
	}
	if qErr != nil {
		return 0, 0, fmt.Errorf("wire: read legacy external parses setting: %w", qErr)
	}

	var refs []legacyExternalParseRef
	if uErr := json.Unmarshal([]byte(raw), &refs); uErr != nil {
		// Malformed payload: clear the one-shot key rather than blocking startup.
		_ = clearLegacyExternalParsesSetting(ctx, db)
		return 0, 0, fmt.Errorf("wire: decode legacy external parses setting: %w", uErr)
	}
	if len(refs) == 0 {
		_ = clearLegacyExternalParsesSetting(ctx, db)
		return 0, 0, nil
	}
	libDir := strings.TrimSpace(libraryDir)
	if libDir == "" {
		return 0, len(refs), nil
	}
	root, rErr := os.OpenRoot(libDir)
	if rErr != nil {
		if logger != nil {
			logger.Warn("wire: library dir inaccessible during legacy external parse import; will retry next startup", "dir", libDir, "error", rErr)
		}
		return 0, len(refs), nil
	}
	defer func() { _ = root.Close() }()

	nowMS := time.Now().UnixMilli()
	var prepared []paperdoc.PreparedDoc
	for _, ref := range refs {
		if strings.TrimSpace(ref.AttachmentID) == "" || strings.TrimSpace(ref.PaperID) == "" || strings.TrimSpace(ref.ArtifactDir) == "" {
			missing++
			continue
		}
		if strings.EqualFold(strings.TrimSpace(ref.Parser), parse.BuiltinName) {
			continue
		}
		rel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(ref.ArtifactDir)))
		if rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			missing++
			continue
		}
		docRel := filepath.Join(rel, "doc.json")
		data, readErr := root.ReadFile(docRel)
		if readErr != nil {
			missing++
			if logger != nil {
				logger.Warn("wire: legacy external doc.json missing; falling back to builtin parse",
					"attachment_id", ref.AttachmentID, "parser", ref.Parser, "path", docRel, "error", readErr)
			}
			continue
		}
		var doc docjson.Document
		if jErr := json.Unmarshal(data, &doc); jErr != nil {
			missing++
			if logger != nil {
				logger.Warn("wire: legacy external doc.json invalid JSON; falling back to builtin parse",
					"attachment_id", ref.AttachmentID, "parser", ref.Parser, "error", jErr)
			}
			continue
		}
		if doc.Parser == "" {
			doc.Parser = ref.Parser
		}
		if doc.ParserVersion == "" {
			doc.ParserVersion = ref.ParserVersion
		}
		if doc.ConfigHash == "" {
			doc.ConfigHash = ref.ConfigHash
		}
		if doc.AttachmentSHA256 == "" {
			doc.AttachmentSHA256 = ref.SHA256
		}
		if vErr := doc.Validate(); vErr != nil {
			missing++
			continue
		}
		prep, pErr := paperdoc.PrepareFromDoc(ref.PaperID, ref.AttachmentID, ref.SHA256, &doc, nowMS)
		if pErr != nil || prep.Record.Status != paperdoc.StatusOK {
			missing++
			continue
		}
		prepared = append(prepared, prep)
	}

	if txErr := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, prep := range prepared {
			_, replaced, uErr := paperdoc.UpsertTx(ctx, tx, prep)
			if uErr != nil {
				return uErr
			}
			if replaced {
				imported++
			}
		}
		_, dErr := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingLegacyExternalParsesV2)
		return dErr
	}); txErr != nil {
		return 0, missing, fmt.Errorf("wire: commit legacy external parses import: %w", txErr)
	}

	if logger != nil && (imported > 0 || missing > 0) {
		logger.Info("wire: imported legacy external parses from v1 migration", "imported", imported, "missing", missing)
	}
	return imported, missing, nil
}

func clearLegacyExternalParsesSetting(ctx context.Context, db *store.DB) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingLegacyExternalParsesV2)
		return err
	})
}
