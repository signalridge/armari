package gitremote

import (
	"context"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

type testDevice = synctest.Device

// newTestDevice builds a device whose Engine has only the git transport.
func newTestDevice(t *testing.T, name string) *testDevice {
	t.Helper()
	return synctest.NewDevice(t, name, testBackends())
}

func requireTools(t *testing.T) {
	t.Helper()
	st := ProbeTools(context.Background())
	if !st.GitAvailable || !st.LFSAvailable {
		t.Skipf("git/git-lfs unavailable: %+v", st)
	}
}

// testBackends registers the transports under test by remote kind.
func testBackends() map[string]armsync.Backend {
	return map[string]armsync.Backend{armsync.KindGit: New()}
}
