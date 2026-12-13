package sync_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/domain/sync/webdav"
)

type testDevice = synctest.Device

// newTestDevice builds a device whose Engine has both real transports.
func newTestDevice(t *testing.T, name string) *testDevice {
	t.Helper()
	return synctest.NewDevice(t, name, testBackends())
}

func requireTools(t *testing.T) {
	t.Helper()
	st := gitremote.ProbeTools(context.Background())
	if !st.GitAvailable || !st.LFSAvailable {
		t.Skipf("git/git-lfs unavailable: %+v", st)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// decodeJSONUseNumber decodes raw into dst keeping numbers as json.Number.
func decodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

// testBackends registers the transports under test by remote kind.
func testBackends() map[string]armsync.Backend {
	return map[string]armsync.Backend{
		armsync.KindGit:    gitremote.New(),
		armsync.KindWebDAV: webdav.New(),
	}
}
