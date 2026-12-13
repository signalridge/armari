package shell

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/locales"
)

func TestHandleSchemaMismatchStartupDialog(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "armari.db")
	dbBytes := []byte("legacy-db-bytes")
	if err := os.WriteFile(dbPath, dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	err := errors.Join(store.ErrSchemaMismatch)
	zh := locales.In("zh-Hans")

	t.Run("reveal button shows data dir in Finder and leaves DB untouched", func(t *testing.T) {
		var gotOpts mygo.MessageOptions
		var revealed string
		handleSchemaMismatchStartupWith(
			err,
			dataDir,
			zh,
			func(opts mygo.MessageOptions) (mygo.MessageResult, error) {
				gotOpts = opts
				return mygo.MessageResult{Button: 0}, nil
			},
			func(p string) {
				revealed = p
			},
		)

		wantButtons := []string{schemaMismatchRevealLabel(zh, "darwin"), zh.SchemaMismatchQuit()}
		if got := []string{schemaMismatchRevealLabel(zh, "darwin"), zh.SchemaMismatchQuit()}; wantButtons[0] != "在访达中显示数据目录" || wantButtons[1] != "退出" {
			t.Fatalf("unexpected zh-Hans labels: %v", got)
		}
		if len(gotOpts.Buttons) != 2 {
			t.Fatalf("expected 2 buttons, got %v", gotOpts.Buttons)
		}
		if gotOpts.Type != mygo.MessageError {
			t.Fatalf("dialog Type = %q, want %q", gotOpts.Type, mygo.MessageError)
		}
		if !strings.Contains(gotOpts.Detail, store.ErrSchemaMismatch.Error()) {
			t.Fatalf("dialog Detail = %q, expected to contain %q", gotOpts.Detail, store.ErrSchemaMismatch.Error())
		}
		if revealed != dbPath {
			t.Fatalf("revealed = %q, want %q", revealed, dbPath)
		}
		after, rErr := os.ReadFile(dbPath)
		if rErr != nil || string(after) != string(dbBytes) {
			t.Fatalf("db file altered or missing: after=%q err=%v", after, rErr)
		}
	})

	t.Run("quit button does not reveal and leaves DB untouched", func(t *testing.T) {
		revealed := ""
		var gotButtons []string
		en := locales.In("en")
		handleSchemaMismatchStartupWith(
			err,
			dataDir,
			en,
			func(opts mygo.MessageOptions) (mygo.MessageResult, error) {
				gotButtons = opts.Buttons
				return mygo.MessageResult{Button: 1}, nil
			},
			func(p string) {
				revealed = p
			},
		)
		wantEN := []string{schemaMismatchRevealLabel(en, "linux"), en.SchemaMismatchQuit()}
		if !reflect.DeepEqual(wantEN, []string{"Show Data Directory in File Manager", "Quit"}) {
			t.Fatalf("unexpected en labels: %v", wantEN)
		}
		if len(gotButtons) != 2 {
			t.Fatalf("expected 2 buttons, got %v", gotButtons)
		}
		if revealed != "" {
			t.Fatalf("unexpected reveal on quit: %q", revealed)
		}
	})
}
