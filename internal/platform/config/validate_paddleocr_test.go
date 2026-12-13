package config

import (
	"errors"
	"testing"
)

func TestPaddleOCRAndParseConcurrencyValidation(t *testing.T) {
	good := PaddleOCRServiceSettings{Enabled: true, URL: "http://127.0.0.1:8080", Mode: "local", CloudModel: "PaddleOCR-VL-1.5", MarkdownIgnoreLabels: []string{"header"}}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []PaddleOCRServiceSettings{
		{Mode: "hybrid"},
		{CloudModel: "has space"},
		{CloudModel: "a/b"},
		{MarkdownIgnoreLabels: []string{" "}},
		{Enabled: true, URL: ""},
		{Enabled: true, URL: "ftp://x"},
	}
	for i, b := range bad {
		if err := b.Validate(); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("bad[%d] = %v", i, err)
		}
	}
	// A stale local url must not block the cloud.
	if err := (PaddleOCRServiceSettings{Enabled: true, Mode: "cloud", URL: ""}).Validate(); err != nil {
		t.Fatalf("cloud with empty url: %v", err)
	}
	for _, rt := range []RuntimeSettings{{ParseConcurrency: -1}, {ParseConcurrency: 17}, {ParseRemoteConcurrency: 99}} {
		if err := rt.Validate(); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("%+v accepted", rt)
		}
	}
	if err := (RuntimeSettings{}).Validate(); err != nil {
		t.Fatalf("zero (file without the keys) rejected: %v", err)
	}
	d := DefaultConfig().Runtime
	if d.ParseConcurrency != 2 || d.ParseRemoteConcurrency != 4 {
		t.Fatalf("defaults = %d/%d, want 2/4", d.ParseConcurrency, d.ParseRemoteConcurrency)
	}
}
