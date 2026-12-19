package testkit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/netutil"
	"github.com/signalridge/armari/internal/platform/store"
)

// LibraryConfig configures SeedLibrary synthetic data generation (M-A-23).
type LibraryConfig struct {
	NumPapers           int
	AttachmentsPerPaper int
	PrivateEvery        int // Mark every Nth paper (1-based) as private; 0 means none.
	TrashCount          int // Number of trailing papers soft-deleted in trash.
	WithTags            bool
	WithCollections     bool
	WithNotes           bool
	Seed                int64
}

// SeededAttachment records a generated attachment and its on-disk file path.
type SeededAttachment struct {
	ID      string
	Role    string
	SHA256  string
	RelPath string
	AbsPath string
	Size    int64
	Content []byte
}

// SeededPaper records a generated paper and its generated attachments.
type SeededPaper struct {
	Paper       model.Paper
	Attachments []SeededAttachment
}

// SeededLibrary holds the opened real SQLite store, library directory, and
// generated entities for deterministic assertions.
type SeededLibrary struct {
	DataDir     string
	LibraryDir  string
	DB          *store.DB
	Library     *library.Store
	Papers      []SeededPaper
	Collections []model.Collection
	Tags        []model.Tag
}

// OpenDB opens a fresh real SQLite database in tb.TempDir() using migrations/0001_init.sql
// and registers Cleanup to close it.
func OpenDB(tb testing.TB) *store.DB {
	tb.Helper()
	dataDir := tb.TempDir()
	db, err := store.Open(context.Background(), dataDir, store.Options{})
	if err != nil {
		tb.Fatalf("testkit.OpenDB: %v", err)
	}
	tb.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

// NewLibrary creates a fresh real SQLite DB and library directory in tb.TempDir()
// and populates it according to cfg.
func NewLibrary(tb testing.TB, cfg LibraryConfig) *SeededLibrary {
	tb.Helper()
	db := OpenDB(tb)
	libDir := tb.TempDir()
	seeded, err := SeedLibrary(context.Background(), db, libDir, cfg)
	if err != nil {
		tb.Fatalf("testkit.NewLibrary: %v", err)
	}
	seeded.DataDir = db.DataDir()
	return seeded
}

// SeedLibrary populates db and libDir with N synthetic papers, attachments,
// creators, optional tags, nested collections, notes, and paper_fts rows.
func SeedLibrary(ctx context.Context, db *store.DB, libDir string, cfg LibraryConfig) (*SeededLibrary, error) {
	if db == nil {
		return nil, errors.New("testkit: db is required")
	}
	if libDir == "" {
		return nil, errors.New("testkit: libDir is required")
	}
	if cfg.NumPapers <= 0 {
		cfg.NumPapers = 10
	}
	if cfg.AttachmentsPerPaper < 0 {
		cfg.AttachmentsPerPaper = 0
	}
	if cfg.Seed == 0 {
		cfg.Seed = 20261205
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return nil, fmt.Errorf("testkit: mkdir libDir: %w", err)
	}

	libStore, err := library.New(db)
	if err != nil {
		return nil, err
	}

	out := &SeededLibrary{
		DataDir:    db.DataDir(),
		LibraryDir: libDir,
		DB:         db,
		Library:    libStore,
		Papers:     make([]SeededPaper, 0, cfg.NumPapers),
	}

	rng := rand.New(rand.NewSource(cfg.Seed))
	baseTime := int64(1_700_000_000_000)

	var rootColID, childColID string
	if cfg.WithCollections {
		rootCol, err := libStore.CreateCollection(ctx, "", "Research", 0)
		if err != nil {
			return nil, err
		}
		childCol, err := libStore.CreateCollection(ctx, rootCol.ID, "Retrieval", 0)
		if err != nil {
			return nil, err
		}
		rootColID = rootCol.ID
		childColID = childCol.ID
		out.Collections = []model.Collection{rootCol, childCol}
	}

	var tagIDs []model.Tag
	if cfg.WithTags {
		for _, name := range []string{"ml", "systems", "retrieval"} {
			tg, err := libStore.CreateTag(ctx, name, "")
			if err != nil {
				return nil, err
			}
			tagIDs = append(tagIDs, tg)
		}
		out.Tags = tagIDs
	}

	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		var seqBase int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM papers`).Scan(&seqBase); err != nil {
			return err
		}

		for i := range cfg.NumPapers {
			uid, err := uuid.NewV7()
			if err != nil {
				return err
			}
			paperID := uid.String()
			seq := seqBase + int64(i+1)
			year := 2018 + (i % 8)
			rating := i % 6
			addedAt := baseTime + int64(i)*1000
			updatedAt := addedAt + 50
			isPrivate := cfg.PrivateEvery > 0 && (i+1)%cfg.PrivateEvery == 0
			var deletedAt *int64
			if cfg.TrashCount > 0 && i >= cfg.NumPapers-cfg.TrashCount {
				d := updatedAt + 10
				deletedAt = &d
			}

			title := fmt.Sprintf("Synthetic Study %03d on Retrieval #%d", i+1, rng.Intn(10000))
			abstract := fmt.Sprintf("Abstract for synthetic paper %03d exploring indexing and evidence.", i+1)
			doi := fmt.Sprintf("10.1000/synth.%04d", i+1)
			arxivID := fmt.Sprintf("2401.%05d", i+1)
			citeKey := fmt.Sprintf("synth%d_%03d", year, i+1)
			venue := "Test Conference"
			venueShort := "TC"

			var delVal any
			if deletedAt != nil {
				delVal = *deletedAt
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (
					id, seq, status, type, title, abstract, year, date,
					venue, venue_short, doi, arxiv_id, citation_key,
					rating, flagged, private, read_status,
					extra, field_sources, added_at, updated_at, deleted_at
				) VALUES (
					?, ?, 'ok', 'article', ?, ?, ?, '',
					?, ?, ?, ?, ?,
					?, ?, ?, 'unread',
					'{}', '{}', ?, ?, ?
				)`,
				paperID, seq, title, abstract, year,
				venue, venueShort, doi, arxivID, citeKey,
				rating, boolToInt(i%2 == 0), boolToInt(isPrivate),
				addedAt, updatedAt, delVal,
			); err != nil {
				return fmt.Errorf("insert synthetic paper %d: %w", i, err)
			}

			crUID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			crID := crUID.String()
			given := fmt.Sprintf("Alice%d", i+1)
			family := fmt.Sprintf("Smith%d", i+1)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO creators (id, family, given) VALUES (?, ?, ?)`,
				crID, family, given,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', 0)`,
				paperID, crID,
			); err != nil {
				return err
			}

			var paperTags []model.Tag
			if len(tagIDs) > 0 {
				tg := tagIDs[i%len(tagIDs)]
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO paper_tags (paper_id, tag_id, source) VALUES (?, ?, 'user')`,
					paperID, tg.ID,
				); err != nil {
					return err
				}
				tg.Source = "user"
				paperTags = []model.Tag{tg}
			}

			var paperCols []string
			if cfg.WithCollections {
				colID := rootColID
				if i%2 == 1 {
					colID = childColID
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`,
					colID, paperID,
				); err != nil {
					return err
				}
				paperCols = []string{colID}
			}

			var noteBody string
			if cfg.WithNotes {
				noteUID, err := uuid.NewV7()
				if err != nil {
					return err
				}
				noteBody = fmt.Sprintf("Synthetic note for paper %03d", i+1)
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO notes (id, paper_id, body_md, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
					noteUID.String(), paperID, noteBody, addedAt, updatedAt,
				); err != nil {
					return err
				}
			}

			var seededAtts []SeededAttachment
			var modelAtts []model.Attachment
			for a := range cfg.AttachmentsPerPaper {
				attUID, err := uuid.NewV7()
				if err != nil {
					return err
				}
				attID := attUID.String()
				role := "main"
				if a > 0 {
					role = "supplement"
				}
				relPath := filepath.ToSlash(filepath.Join(paperID, fmt.Sprintf("file-%d.pdf", a)))
				absPath := filepath.Join(libDir, filepath.FromSlash(relPath))
				if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
					return err
				}
				content := []byte(fmt.Sprintf("%%PDF-1.4\n%% synthetic paper %s att %d\n", paperID, a))
				if err := os.WriteFile(absPath, content, 0o644); err != nil {
					return err
				}
				sum := sha256.Sum256(content)
				shaHex := hex.EncodeToString(sum[:])
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO attachments (
						id, paper_id, role, link_mode, path, content_type,
						sha256, size, mtime, page_count, has_text_layer, state, added_at
					) VALUES (?, ?, ?, 'managed', ?, 'application/pdf', ?, ?, ?, 1, 1, 'ok', ?)`,
					attID, paperID, role, relPath, shaHex, len(content), addedAt, addedAt,
				); err != nil {
					return err
				}
				synthDoc := &docjson.Document{
					Parser:           "builtin",
					ParserVersion:    "2.0.0",
					ConfigHash:       "seed-v2",
					AttachmentSHA256: shaHex,
					Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792, Label: "1"}},
					Blocks: []docjson.Block{
						{
							ID:          "h1",
							Type:        docjson.BlockHeading,
							Level:       1,
							SectionPath: []string{"1 Introduction"},
							Text:        "1 Introduction",
							Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 72, 300, 92})},
						},
						{
							ID:          "p1",
							Type:        docjson.BlockParagraph,
							SectionPath: []string{"1 Introduction"},
							Text:        fmt.Sprintf("Synthetic body text for paper %03d attachment %d exploring retrieval and evidence.", i+1, a),
							Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 108, 540, 148})},
						},
					},
				}
				prep, prepErr := paperdoc.PrepareFromDoc(paperID, attID, shaHex, synthDoc, addedAt)
				if prepErr != nil {
					return prepErr
				}
				if _, _, uErr := paperdoc.UpsertTx(ctx, tx, prep); uErr != nil {
					return uErr
				}
				seededAtts = append(seededAtts, SeededAttachment{
					ID:      attID,
					Role:    role,
					SHA256:  shaHex,
					RelPath: relPath,
					AbsPath: absPath,
					Size:    int64(len(content)),
					Content: content,
				})
				pc := 1
				ht := true
				modelAtts = append(modelAtts, model.Attachment{
					ID:           attID,
					PaperID:      paperID,
					Role:         role,
					LinkMode:     model.LinkManaged,
					Path:         relPath,
					ContentType:  "application/pdf",
					SHA256:       shaHex,
					Size:         int64(len(content)),
					MTime:        addedAt,
					PageCount:    &pc,
					HasTextLayer: &ht,
					State:        model.StateOK,
					AddedAt:      addedAt,
				})
			}

			if deletedAt == nil {
				if err := ftsindex.InsertPaper(ctx, tx, seq, ftsindex.PaperDoc{
					Title:    title,
					Creators: given + " " + family,
					Abstract: abstract,
					Venue:    venue + " " + venueShort,
					Tags:     tagNames(paperTags),
					Notes:    noteBody,
				}); err != nil {
					return err
				}
			}

			y := year
			out.Papers = append(out.Papers, SeededPaper{
				Paper: model.Paper{
					ID:          paperID,
					Seq:         seq,
					Status:      model.StatusOK,
					Type:        "article",
					Title:       title,
					Abstract:    abstract,
					Year:        &y,
					Venue:       venue,
					VenueShort:  venueShort,
					DOI:         doi,
					ArXivID:     arxivID,
					CitationKey: citeKey,
					Rating:      rating,
					Flagged:     i%2 == 0,
					Private:     isPrivate,
					ReadStatus:  model.ReadUnread,
					AddedAt:     addedAt,
					UpdatedAt:   updatedAt,
					DeletedAt:   deletedAt,
					Creators:    []model.Creator{{ID: crID, Family: family, Given: given, Role: "author"}},
					Tags:        paperTags,
					Collections: paperCols,
					Attachments: modelAtts,
				},
				Attachments: seededAtts,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VisibilityFixture builds a standard visibility test library (M-A-21):
//   - Papers[0]: public active paper
//   - Papers[1]: private active paper sharing identical attachment bytes and SHA-256 with Papers[0]
//   - Papers[2]: soft-deleted paper in trash
func VisibilityFixture(tb testing.TB) *SeededLibrary {
	tb.Helper()
	seeded := NewLibrary(tb, LibraryConfig{
		NumPapers:           3,
		AttachmentsPerPaper: 1,
		WithTags:            true,
		WithCollections:     true,
		WithNotes:           true,
	})
	ctx := context.Background()
	sharedAtt := seeded.Papers[0].Attachments[0]
	privAtt := seeded.Papers[1].Attachments[0]

	// Write the exact same bytes to Paper[1]'s attachment file so on-disk bytes,
	// DB size/sha256, and nested model metadata all agree.
	if err := os.WriteFile(privAtt.AbsPath, sharedAtt.Content, 0o644); err != nil {
		tb.Fatalf("testkit.VisibilityFixture write duplicate bytes: %v", err)
	}

	err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = ?`, seeded.Papers[1].Paper.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE id = ?`, sharedAtt.SHA256, sharedAtt.Size, privAtt.ID); err != nil {
			return err
		}
		// Soft-delete paper 2.
		delAt := seeded.Papers[2].Paper.UpdatedAt + 100
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ? WHERE id = ?`, delAt, seeded.Papers[2].Paper.ID); err != nil {
			return err
		}
		if err := ftsindex.DeletePaper(ctx, tx, seeded.Papers[2].Paper.Seq); err != nil {
			return err
		}
		seeded.Papers[1].Paper.Private = true
		seeded.Papers[1].Attachments[0].SHA256 = sharedAtt.SHA256
		seeded.Papers[1].Attachments[0].Size = sharedAtt.Size
		seeded.Papers[1].Attachments[0].Content = append([]byte(nil), sharedAtt.Content...)
		if len(seeded.Papers[1].Paper.Attachments) > 0 {
			seeded.Papers[1].Paper.Attachments[0].SHA256 = sharedAtt.SHA256
			seeded.Papers[1].Paper.Attachments[0].Size = sharedAtt.Size
		}
		seeded.Papers[2].Paper.DeletedAt = &delAt
		return nil
	})
	if err != nil {
		tb.Fatalf("testkit.VisibilityFixture: %v", err)
	}
	return seeded
}

// OfflineTransport wraps base so any non-loopback HTTP request fails immediately
// without mutating process-global http.DefaultTransport (M-A-23).
func OfflineTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return offlineRoundTripper{base: base}
}

// NewOfflineHTTPClient returns an *http.Client that only permits loopback requests.
func NewOfflineHTTPClient() *http.Client {
	return &http.Client{
		Transport: OfflineTransport(nil),
		Timeout:   5 * time.Second,
	}
}

type offlineRoundTripper struct {
	base http.RoundTripper
}

func (rt offlineRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	if !netutil.IsLoopbackHost(host) {
		return nil, fmt.Errorf("testkit: outbound network request to %q blocked in offline test mode", req.URL.Redacted())
	}
	if rt.base == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return rt.base.RoundTrip(req)
}

func tagNames(tags []model.Tag) string {
	names := make([]string, len(tags))
	for i, t := range tags {
		names[i] = t.Name
	}
	return strings.Join(names, " ")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// LibraryUUID returns the library UUID recorded in db's meta table. Tests that
// register a device.db binding for db use it so opening passes the pairing
// check (spec §20.3).
func LibraryUUID(t testing.TB, db *store.DB) string {
	t.Helper()
	id, err := db.LibraryUUID(context.Background())
	if err != nil {
		t.Fatalf("testkit: library uuid: %v", err)
	}
	return id
}

// LibraryUUIDAt returns the library UUID of the initialized library database in
// dataDir (armari.db). It opens the database read-only for the lookup.
func LibraryUUIDAt(t testing.TB, dataDir string) string {
	t.Helper()
	db, err := store.OpenExisting(context.Background(), dataDir, store.Options{})
	if err != nil {
		t.Fatalf("testkit: open %s: %v", dataDir, err)
	}
	defer db.Close()
	return LibraryUUID(t, db)
}
