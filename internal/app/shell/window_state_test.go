package shell

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/platform/device"
)

func TestDeviceWindowStateStoreRoundTrip(t *testing.T) {
	dev, err := device.Open(t.Context(), filepath.Join(t.TempDir(), "data"), device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer dev.Close()

	ws := newDeviceWindowStateStore(dev)
	initial, err := ws.LoadWindowStates()
	if err != nil {
		t.Fatalf("LoadWindowStates initial: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected empty initial states, got %+v", initial)
	}

	want := map[string]mygo.WindowState{
		"main": {
			X:          120,
			Y:          80,
			Width:      1440,
			Height:     900,
			Maximized:  false,
			FullScreen: true,
		},
	}
	if err := ws.SaveWindowStates(want); err != nil {
		t.Fatalf("SaveWindowStates: %v", err)
	}

	got, err := ws.LoadWindowStates()
	if err != nil {
		t.Fatalf("LoadWindowStates after save: %v", err)
	}
	if st, ok := got["main"]; !ok || st.X != 120 || st.Y != 80 || st.Width != 1440 || st.Height != 900 || !st.FullScreen {
		t.Fatalf("loaded state = %+v, want %+v", got, want)
	}

	// Empty map (as sent by App.ClearWindowStates) removes stored states.
	if err := ws.SaveWindowStates(map[string]mygo.WindowState{}); err != nil {
		t.Fatalf("SaveWindowStates empty: %v", err)
	}
	cleared, err := ws.LoadWindowStates()
	if err != nil {
		t.Fatalf("LoadWindowStates after clear: %v", err)
	}
	if len(cleared) != 0 {
		t.Fatalf("expected cleared states, got %+v", cleared)
	}
}
