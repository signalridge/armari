package shell

import (
	"context"
	"time"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/platform/device"
)

// deviceWindowStateStore persists MyGo window geometry (position, size,
// maximized, full-screen state across displays) inside device.db (M-C-11).
type deviceWindowStateStore struct {
	dev *device.Store
}

func newDeviceWindowStateStore(dev *device.Store) *deviceWindowStateStore {
	return &deviceWindowStateStore{dev: dev}
}

// LoadWindowStates loads persisted window states keyed by WindowOptions.StateKey.
func (s *deviceWindowStateStore) LoadWindowStates() (map[string]mygo.WindowState, error) {
	if s == nil || s.dev == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	raw, err := s.dev.LoadWindowStates(ctx)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	out := make(map[string]mygo.WindowState, len(raw))
	for k, ws := range raw {
		out[k] = mygo.WindowState{
			X:           ws.X,
			Y:           ws.Y,
			Width:       ws.Width,
			Height:      ws.Height,
			Maximized:   ws.Maximized,
			FullScreen:  ws.FullScreen,
			PixelX:      ws.PixelX,
			PixelY:      ws.PixelY,
			PixelWidth:  ws.PixelWidth,
			PixelHeight: ws.PixelHeight,
		}
	}
	return out, nil
}

// SaveWindowStates persists window states into device.db (or clears them when empty).
func (s *deviceWindowStateStore) SaveWindowStates(states map[string]mygo.WindowState) error {
	if s == nil || s.dev == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var converted map[string]device.WindowState
	if len(states) > 0 {
		converted = make(map[string]device.WindowState, len(states))
		for k, ws := range states {
			converted[k] = device.WindowState{
				X:           ws.X,
				Y:           ws.Y,
				Width:       ws.Width,
				Height:      ws.Height,
				Maximized:   ws.Maximized,
				FullScreen:  ws.FullScreen,
				PixelX:      ws.PixelX,
				PixelY:      ws.PixelY,
				PixelWidth:  ws.PixelWidth,
				PixelHeight: ws.PixelHeight,
			}
		}
	}
	return s.dev.SaveWindowStates(ctx, converted)
}
