package metadataeval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

// Category classifies an evaluation case in testdata/metadata/cases.json.
type Category string

const (
	CatPositiveArXiv      Category = "positive_arxiv"
	CatPositiveConference Category = "positive_conference"
	CatPositiveJournal    Category = "positive_journal"

	CatNegativeWrongDOI Category = "negative_wrong_doi"
	CatNegativeNoIdent  Category = "negative_no_ident"
	CatNegativeScan     Category = "negative_scan"
	CatNegativeNotFound Category = "negative_not_found"
)

// IsPositive reports whether c is a positive ground-truth case.
func (c Category) IsPositive() bool {
	switch c {
	case CatPositiveArXiv, CatPositiveConference, CatPositiveJournal:
		return true
	default:
		return false
	}
}

// GroundTruth holds expected metadata for a positive case.
type GroundTruth struct {
	Title        string          `json:"title"`
	Creators     []model.Creator `json:"creators"`
	Year         int             `json:"year"`
	VenueAliases []string        `json:"venueAliases"`
	DOI          string          `json:"doi,omitempty"`
	ArXivID      string          `json:"arxivId,omitempty"`
	Type         string          `json:"type,omitempty"`
}

// EvalCase is one test case stored in testdata/metadata/cases.json.
type EvalCase struct {
	ID        string                   `json:"id"`
	Category  Category                 `json:"category"`
	Filename  string                   `json:"filename"`
	PageCount int                      `json:"pageCount"`
	FirstPage pdftext.Page             `json:"firstPage"`
	Metadata  pdftext.DocumentMetadata `json:"metadata"`
	Truth     GroundTruth              `json:"truth"`
}

// Dataset is the root structure of testdata/metadata/cases.json.
type Dataset struct {
	Version int        `json:"version"`
	Cases   []EvalCase `json:"cases"`
}

// RecordedHTTP stores one sanitized HTTP response under testdata/metadata/responses/.
type RecordedHTTP struct {
	URL         string `json:"url"`
	StatusCode  int    `json:"statusCode"`
	ContentType string `json:"contentType,omitempty"`
	Body        string `json:"body"`
}

// ResponseKey returns the SHA-256 hex filename stem for a recorded HTTP URL.
func ResponseKey(rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])
}

// ReplayTransport implements http.RoundTripper purely from disk fixtures with
// zero network access.
type ReplayTransport struct {
	respDir string
}

// NewReplayTransport returns an offline ReplayTransport reading from respDir.
func NewReplayTransport(respDir string) *ReplayTransport {
	return &ReplayTransport{respDir: respDir}
}

// RoundTrip serves the recorded response for req.URL or returns a deterministic
// 404 if the exact URL was not recorded.
func (r *ReplayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("replay: nil request")
	}
	path := filepath.Join(r.respDir, ResponseKey(req.URL.String())+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found (not in replay cache)",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"not recorded"}`)),
				Request:    req,
			}, nil
		}
		return nil, fmt.Errorf("replay read %s: %w", path, err)
	}
	var rec RecordedHTTP
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("replay unmarshal %s: %w", path, err)
	}
	hdr := make(http.Header)
	if rec.ContentType != "" {
		hdr.Set("Content-Type", rec.ContentType)
	}
	return &http.Response{
		StatusCode: rec.StatusCode,
		Status:     fmt.Sprintf("%d %s", rec.StatusCode, http.StatusText(rec.StatusCode)),
		Header:     hdr,
		Body:       io.NopCloser(bytes.NewBufferString(rec.Body)),
		Request:    req,
	}, nil
}

// LoadDataset loads cases.json from testdataDir.
func LoadDataset(testdataDir string) (Dataset, error) {
	data, err := os.ReadFile(filepath.Join(testdataDir, "cases.json"))
	if err != nil {
		return Dataset{}, err
	}
	var ds Dataset
	if err := json.Unmarshal(data, &ds); err != nil {
		return Dataset{}, err
	}
	return ds, nil
}

// DefaultTestdataDir returns the default path to testdata/metadata.
func DefaultTestdataDir() string {
	candidates := []string{
		filepath.Join("testdata", "metadata"),
		filepath.Join("..", "..", "testdata", "metadata"),
		filepath.Join("..", "..", "..", "testdata", "metadata"),
		filepath.Join("..", "..", "..", "..", "testdata", "metadata"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "cases.json")); err == nil {
			return c
		}
	}
	return filepath.Join("testdata", "metadata")
}
