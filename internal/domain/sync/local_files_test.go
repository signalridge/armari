package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestUnchangedOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.pdf")
	if err := os.WriteFile(path, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	att := SyncableManagedAttachment{SHA256: strings.Repeat("a", 64), Size: fi.Size(), MTime: fi.ModTime().UnixMilli(), State: model.StateOK}
	if !att.UnchangedOnDisk(path) {
		t.Fatal("a file with the recorded size and time counts as changed")
	}
	for name, change := range map[string]func(*SyncableManagedAttachment){
		"size":    func(a *SyncableManagedAttachment) { a.Size++ },
		"no time": func(a *SyncableManagedAttachment) { a.MTime = 0 },
		"no hash": func(a *SyncableManagedAttachment) { a.SHA256 = "" },
		"state":   func(a *SyncableManagedAttachment) { a.State = model.StateMissing },
	} {
		changed := att
		change(&changed)
		if changed.UnchangedOnDisk(path) {
			t.Errorf("%s: file must be hashed again", name)
		}
	}
	later := fi.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if att.UnchangedOnDisk(path) {
		t.Error("a file edited in place must be hashed again")
	}
}
