package model

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type creatorTestVector struct {
	Name    string `json:"name"`
	Family  string `json:"family"`
	Given   string `json:"given"`
	Literal string `json:"literal"`
	Want    string `json:"want"`
}

func TestFormatCreatorName_SharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "creator_vectors.json"))
	if err != nil {
		t.Fatalf("read shared creator_vectors.json: %v", err)
	}
	var vectors []creatorTestVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatalf("unmarshal creator_vectors.json: %v", err)
	}
	if len(vectors) == 0 {
		t.Fatal("expected non-empty shared creator vectors")
	}

	for _, tc := range vectors {
		t.Run(tc.Name, func(t *testing.T) {
			if got := FormatCreatorName(tc.Family, tc.Given, tc.Literal); got != tc.Want {
				t.Fatalf("FormatCreatorName(%q, %q, %q) = %q, want %q", tc.Family, tc.Given, tc.Literal, got, tc.Want)
			}
		})
	}
}
