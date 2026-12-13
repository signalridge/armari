package shell

import (
	"context"
	"testing"
)

// completeSetupForTest finishes the first-run wizard on a runtime started over a
// fresh data directory, the way the desktop UI does, so tests that need a
// library can use the default one.
func completeSetupForTest(t *testing.T, rt *DesktopRuntime) {
	t.Helper()
	ctx := context.Background()
	st, err := rt.SetupStatus(ctx)
	if err != nil {
		t.Fatalf("SetupStatus: %v", err)
	}
	if !st.Needed {
		return
	}
	if _, err := rt.CompleteSetup(ctx, SetupInput{}); err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
}
