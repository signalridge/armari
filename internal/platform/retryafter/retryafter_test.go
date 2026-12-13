package retryafter

import (
	"testing"
	"time"
)

func TestParseAndClamp(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		raw       string
		want      time.Duration
		unclamped time.Duration
	}{
		{"", 0, 0},
		{"abc", 0, 0},
		{"0", 0, 0},
		{"-5", 0, 0},
		{"17", 17 * time.Second, 17 * time.Second},
		{" 3600 ", time.Hour, time.Hour},
		{"3601", time.Hour, 3601 * time.Second},
		{"31622400", time.Hour, 366 * 24 * time.Hour},
		{"99999999999999999999", 0, 0}, // does not fit an int64: ignored
		{"9223372036854775807", time.Hour, 366 * 24 * time.Hour},
		{now.Add(90 * time.Second).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), 90 * time.Second, 90 * time.Second},
		{now.Add(48 * time.Hour).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), time.Hour, 48 * time.Hour},
		{now.Add(-time.Minute).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), 0, 0},
	}
	for _, tc := range tests {
		if got := Parse(tc.raw, now); got != tc.want {
			t.Errorf("Parse(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		if got := ParseUnclamped(tc.raw, now); got != tc.unclamped {
			t.Errorf("ParseUnclamped(%q) = %v, want %v", tc.raw, got, tc.unclamped)
		}
	}
	for d, want := range map[time.Duration]time.Duration{-time.Second: 0, 0: 0, time.Minute: time.Minute, 5 * time.Hour: time.Hour} {
		if got := Clamp(d); got != want {
			t.Errorf("Clamp(%v) = %v, want %v", d, got, want)
		}
	}
}
