package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
)

func newCLIWireHarness(t *testing.T) (*testkit.SeededLibrary, *op.Registry, *secret.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, t.TempDir(), device.Options{AppVersion: "1.0.0"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	libBinding, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   testkit.LibraryUUIDAt(t, seeded.DataDir),
		DBPath:        filepath.Join(seeded.DataDir, "armari.db"),
		AttachmentDir: seeded.LibraryDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	tok, err := devStore.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindPAT,
		LibraryID: libBinding.ID,
		Label:     "temp-token",
		TokenHash: device.HashToken("armp_test_token_value"),
		Scopes:    []string{device.ScopeRead},
		ExpiresAt: time.Now().Add(7 * 24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("StoreTokenHash: %v", err)
	}

	ownerHash := device.HashToken("owner-cred-1")
	_, _ = devStore.SetOwnerCredentialHash(ctx, ownerHash)
	pk, err := devStore.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   "cred-1",
		OwnerCredHash:  ownerHash,
		Label:          "temp-key",
		CredentialJSON: []byte(`{"id":"cred-1"}`),
	})
	if err != nil {
		t.Fatalf("StorePasskey: %v", err)
	}

	secStore := secret.NewStore(secret.NewMemoryBackend())
	if err := secStore.Set(ctx, secret.SlotLLMAPIKey, "dummy-secret"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}

	container, err := wire.Open(ctx, seeded.DB, wire.ContainerOptions{
		LibraryDir: seeded.LibraryDir,
		AppVersion: "1.0.0",
		Config:     cfgMgr,
		Device:     devStore,
		LibraryID:  libBinding.ID,
		Secrets:    secStore,
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	t.Cleanup(func() { _ = container.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := container.RegisterOps(ctx, reg, wire.OpsDepsOptions{}); err != nil {
		t.Fatalf("container.RegisterOps: %v", err)
	}

	return seeded, reg, secStore, tok.ID, pk.ID
}

func TestDestructiveProductionOpsRequireYesOnNonTTY(t *testing.T) {
	ctx := context.Background()
	seeded, reg, secStore, tokenID, passkeyID := newCLIWireHarness(t)
	secSvc := secStore.Service()

	var invokedCount int
	invoke := cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		invokedCount++
		res, err := reg.Invoke(c, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})

	runCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, cli.Options{
			Registry:   reg,
			Invoker:    invoke,
			Stdout:     &stdout,
			Stderr:     &stderr,
			IsTerminal: func(io.Writer) bool { return false },
		}, args)
		return code, stdout.String(), stderr.String()
	}

	trashID := seeded.Papers[2].Paper.ID
	pubID := seeded.Papers[0].Paper.ID
	privID := seeded.Papers[1].Paper.ID
	colID := seeded.Collections[1].ID
	tagID := seeded.Tags[0].ID

	cases := []struct {
		name string
		args []string
	}{
		{name: "paper purge", args: []string{"paper", "purge", trashID, "--json"}},
		{name: "paper delete", args: []string{"paper", "delete", "--ids", pubID, "--json"}},
		{name: "paper merge", args: []string{"paper", "merge", "--keep-id", pubID, "--source-id", privID, "--json"}},
		{name: "collection delete", args: []string{"collection", "delete", "--id", colID, "--json"}},
		{name: "tag delete", args: []string{"tag", "delete", "--id", tagID, "--json"}},
		{name: "token revoke", args: []string{"token", "revoke", "--token-id", tokenID, "--json"}},
		{name: "passkey revoke", args: []string{"passkey", "revoke", "--passkey-id", passkeyID, "--json"}},
		{name: "oauth-client revoke", args: []string{"oauth-client", "revoke", "--client-id", "nonexistent-client", "--json"}},
		{name: "secret delete", args: []string{"secret", "delete", "--slot", string(secret.SlotLLMAPIKey), "--json"}},
		{name: "attachment delete", args: []string{"attachment", "delete", "--id", "01950000-0000-7000-8000-000000000010", "--json"}},
		{name: "note delete", args: []string{"note", "delete", "--id", "01950000-0000-7000-8000-000000000011", "--json"}},
		{name: "annotation delete", args: []string{"annotation", "delete", "--id", "01950000-0000-7000-8000-000000000012", "--json"}},
		{name: "subscription delete", args: []string{"subscription", "delete", "--id", "01950000-0000-7000-8000-000000000013", "--json"}},
		{name: "smart-filter delete", args: []string{"smart-filter", "delete", "--id", "01950000-0000-7000-8000-000000000014", "--json"}},
		{name: "extraction-edit discard", args: []string{"extraction-edit", "discard", "--paper", fmt.Sprintf(`{"paperId":%q}`, pubID), "--path", "summary", "--json"}},
		{name: "approval revoke", args: []string{"approval", "revoke", "--approval-id", "01950000-0000-7000-8000-000000000015", "--json"}},
		{name: "secret rotate", args: []string{"secret", "rotate", "--slot", string(secret.SlotLLMAPIKey), "--generate", "--json"}},
		{name: "collection-bib delete", args: []string{"collection-bib", "delete", "--collection-id", colID, "--json"}},
		{name: "skill uninstall", args: []string{"skill", "uninstall", "--target-dir", t.TempDir(), "--json"}},
	}

	for _, tc := range cases {
		t.Run(tc.name+" rejected without --yes", func(t *testing.T) {
			before := invokedCount
			code, out, errOut := runCLI(tc.args...)
			if code != 3 || out != "" || !strings.Contains(errOut, "confirmationRequired") {
				t.Fatalf("%s without --yes expected exit 3 confirmationRequired and empty stdout, got code=%d out=%q err=%q", tc.name, code, out, errOut)
			}
			if invokedCount != before {
				t.Fatalf("%s without --yes should not invoke op handler", tc.name)
			}
		})
	}

	// Verify DB and secret store are untouched.
	var trashCount int
	if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, trashID).Scan(&trashCount); err != nil || trashCount != 1 {
		t.Fatalf("expected trash paper untouched, count=%d err=%v", trashCount, err)
	}
	if st, err := secSvc.Status(ctx, secret.SlotLLMAPIKey); err != nil || st.Status != secret.StatusConfigured {
		t.Fatalf("expected secret untouched, st=%+v err=%v", st, err)
	}

	// Passing --yes allows execution to proceed and mutates as expected.
	code, out, errOut := runCLI("token", "revoke", "--token-id", tokenID, "--yes", "--json")
	if code != 0 {
		t.Fatalf("token revoke with --yes failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var revOut ops.TokenRevokeOut
	if err := json.Unmarshal([]byte(out), &revOut); err != nil || revOut.RevokedCount == 0 {
		t.Fatalf("unexpected token.revoke output: %s (%v)", out, err)
	}

	code, out, errOut = runCLI("paper", "purge", trashID, "--yes", "--json")
	if code != 0 {
		t.Fatalf("paper purge with --yes failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, trashID).Scan(&trashCount); err != nil || trashCount != 0 {
		t.Fatalf("expected trash paper purged with --yes, count=%d err=%v", trashCount, err)
	}
}

func TestDestructiveRequiresBothStdinAndStdoutTerminals(t *testing.T) {
	ctx := context.Background()
	seeded, reg, _, _, _ := newCLIWireHarness(t)

	var invokedCount int
	invoke := cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		invokedCount++
		res, err := reg.Invoke(c, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})

	// Stdout reports TTY, but stdin is redirected/empty reader (not a terminal):
	// must refuse without --yes.
	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, cli.Options{
		Registry:   reg,
		Invoker:    invoke,
		Stdin:      strings.NewReader(""),
		Stdout:     &stdout,
		Stderr:     &stderr,
		IsTerminal: func(io.Writer) bool { return true },
	}, []string{"paper", "purge", seeded.Papers[2].Paper.ID, "--json"})
	if code != 3 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "confirmationRequired") {
		t.Fatalf("piped stdin with TTY stdout must exit 3 confirmationRequired without --yes, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if invokedCount != 0 {
		t.Fatalf("expected op not to be invoked when stdin is not a terminal")
	}

	// /dev/null is a character device on Unix, so it must also be rejected as non-TTY stdin.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry:   reg,
		Invoker:    invoke,
		Stdin:      devNull,
		Stdout:     &stdout,
		Stderr:     &stderr,
		IsTerminal: func(io.Writer) bool { return true },
	}, []string{"paper", "purge", seeded.Papers[2].Paper.ID, "--json"})
	if code != 3 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "confirmationRequired") {
		t.Fatalf("/dev/null stdin with TTY stdout must exit 3 confirmationRequired without --yes, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if invokedCount != 0 {
		t.Fatalf("expected op not to be invoked when stdin is /dev/null")
	}

	// Only when both stdin and stdout report terminals (and --no-input is false) may it proceed without --yes.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry:        reg,
		Invoker:         invoke,
		Stdin:           strings.NewReader(""),
		Stdout:          &stdout,
		Stderr:          &stderr,
		IsInputTerminal: func(io.Reader) bool { return true },
		IsTerminal:      func(io.Writer) bool { return true },
	}, []string{"paper", "purge", seeded.Papers[2].Paper.ID, "--json"})
	if code != 0 || invokedCount != 1 {
		t.Fatalf("interactive stdin+stdout terminals expected exit 0, got code=%d invoked=%d out=%q err=%q", code, invokedCount, stdout.String(), stderr.String())
	}
}

func TestCLITagAddAndRemoveAliases(t *testing.T) {
	ctx := context.Background()
	seeded, reg, _, _, _ := newCLIWireHarness(t)

	invoke := cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		res, err := reg.Invoke(c, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})

	runCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, cli.Options{
			Registry:   reg,
			Invoker:    invoke,
			Stdout:     &stdout,
			Stderr:     &stderr,
			IsTerminal: func(io.Writer) bool { return false },
		}, args)
		return code, stdout.String(), stderr.String()
	}

	pubID := seeded.Papers[0].Paper.ID
	code, out, errOut := runCLI("tag", "add", "safety", "eval", "--ids", pubID, "--json")
	if code != 0 {
		t.Fatalf("armari tag add failed: code=%d out=%q err=%q", code, out, errOut)
	}

	var count int
	if err := seeded.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE pt.paper_id = ? AND t.name IN ('safety', 'eval')
	`, pubID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expected 2 added tags in DB, got count=%d err=%v", count, err)
	}

	code, out, errOut = runCLI("tag", "remove", "safety", "--ids", pubID, "--json")
	if code != 0 {
		t.Fatalf("armari tag remove failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if err := seeded.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE pt.paper_id = ? AND t.name IN ('safety', 'eval')
	`, pubID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected 1 tag remaining after remove, got count=%d err=%v", count, err)
	}
}
