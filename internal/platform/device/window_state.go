package device

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// WindowState mirrors desktop window geometry and display bounds persisted in
// device.db without importing mygo (M-C-11).
type WindowState struct {
	X           int  `json:"x"`
	Y           int  `json:"y"`
	Width       int  `json:"width"`
	Height      int  `json:"height"`
	Maximized   bool `json:"maximized,omitempty"`
	FullScreen  bool `json:"fullScreen,omitempty"`
	PixelX      int  `json:"pixelX,omitempty"`
	PixelY      int  `json:"pixelY,omitempty"`
	PixelWidth  int  `json:"pixelWidth,omitempty"`
	PixelHeight int  `json:"pixelHeight,omitempty"`
}

// LoadWindowStates reads all persisted window states keyed by state_key.
func (s *Store) LoadWindowStates(ctx context.Context) (map[string]WindowState, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	rows, err := s.db.Reader().QueryContext(
		ctx,
		`SELECT state_key, x, y, width, height, maximized, full_screen,
		        pixel_x, pixel_y, pixel_width, pixel_height
		 FROM window_states`,
	)
	if err != nil {
		return nil, fmt.Errorf("device: load window states: %w", err)
	}
	defer rows.Close()

	out := make(map[string]WindowState)
	for rows.Next() {
		var key string
		var ws WindowState
		var maximized, fullScreen int
		if err := rows.Scan(
			&key, &ws.X, &ws.Y, &ws.Width, &ws.Height, &maximized, &fullScreen,
			&ws.PixelX, &ws.PixelY, &ws.PixelWidth, &ws.PixelHeight,
		); err != nil {
			return nil, fmt.Errorf("device: scan window state: %w", err)
		}
		ws.Maximized = maximized != 0
		ws.FullScreen = fullScreen != 0
		out[key] = ws
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate window states: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// SaveWindowStates atomically replaces the persisted window states in device.db.
func (s *Store) SaveWindowStates(ctx context.Context, states map[string]WindowState) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM window_states`); err != nil {
			return fmt.Errorf("device: clear window states: %w", err)
		}
		if len(states) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO window_states(
				state_key, x, y, width, height, maximized, full_screen,
				pixel_x, pixel_y, pixel_width, pixel_height, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("device: prepare save window state: %w", err)
		}
		defer stmt.Close()

		for k, ws := range states {
			key := strings.TrimSpace(k)
			if key == "" {
				return fmt.Errorf("%w: empty window state key", ErrInvalidArgument)
			}
			maxInt := 0
			if ws.Maximized {
				maxInt = 1
			}
			fsInt := 0
			if ws.FullScreen {
				fsInt = 1
			}
			if _, err := stmt.ExecContext(
				ctx,
				key, ws.X, ws.Y, ws.Width, ws.Height, maxInt, fsInt,
				ws.PixelX, ws.PixelY, ws.PixelWidth, ws.PixelHeight, now,
			); err != nil {
				return fmt.Errorf("device: save window state %q: %w", key, err)
			}
		}
		return nil
	})
}
