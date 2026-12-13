package webdav

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

type testDevice = synctest.Device

// newTestDevice builds a device whose Engine has only the WebDAV transport.
func newTestDevice(t *testing.T, name string) *testDevice {
	t.Helper()
	return synctest.NewDevice(t, name, testBackends())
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
	return map[string]armsync.Backend{armsync.KindWebDAV: New()}
}

// pruneWebDAV runs the WebDAV transport's exclusive-lock GC prune step against
// remoteID using dev's Engine lock, credentials, and Host.
func pruneWebDAV(ctx context.Context, dev *testDevice, remoteID string) (int, error) {
	var deleted int
	err := dev.Engine.RunBackendOpForTest(ctx, remoteID, func(ctx context.Context, h *armsync.Host, remote armsync.Remote, creds armsync.Credentials) error {
		if remote.Kind != armsync.KindWebDAV {
			return fmt.Errorf("%w: remote %s is %s, not webdav", armsync.ErrInvalidInput, remoteID, remote.Kind)
		}
		var pErr error
		deleted, pErr = (&runner{h}).pruneWebDAV(ctx, remote, creds)
		return pErr
	})
	return deleted, err
}
