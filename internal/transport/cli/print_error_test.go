package cli_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/transport/cli"
)

func TestPrintCLIErrorSchemaMismatch(t *testing.T) {
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	cli.PrintError(fmt.Errorf("backup: %w", store.ErrSchemaMismatch))
	_ = w.Close()

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()

	got := buf.String()
	if !strings.Contains(got, "schema_mismatch") {
		t.Fatalf("CLI error output = %q, want to contain schema_mismatch", got)
	}
}
