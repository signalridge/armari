package logging

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/signalridge/armari/internal/platform/config"
)

// Options configures New.
type Options struct {
	// Path is the destination log file when Writer is nil.
	Path string
	// Writer overrides file output when non-nil (useful for tests or stderr).
	Writer io.Writer
	// Settings supplies level, format, include_content, max_size_mb, and max_files.
	Settings config.LoggingSettings
	// MaxSizeBytes overrides Settings.MaxSizeMB when > 0.
	MaxSizeBytes int64
}

// Logger owns a rotating sink and a redacting slog.Handler whose level and
// include_content policy can be updated live on config reload (M-A-25).
type Logger struct {
	writer         io.Writer
	closer         io.Closer
	levelVar       *slog.LevelVar
	includeContent *atomic.Bool
	handler        *redactingHandler
	slogger        *slog.Logger
}

// New creates a Logger configured according to opts.
func New(opts Options) (*Logger, error) {
	settings := normalizeSettings(opts.Settings)

	var (
		w      io.Writer = opts.Writer
		closer io.Closer
	)
	if w == nil {
		if strings.TrimSpace(opts.Path) == "" {
			w = io.Discard
		} else {
			rw, err := NewRotatingWriter(RotateOptions{
				Filename:     opts.Path,
				MaxSizeMB:    settings.MaxSizeMB,
				MaxSizeBytes: opts.MaxSizeBytes,
				MaxFiles:     settings.MaxFiles,
			})
			if err != nil {
				return nil, err
			}
			w = rw
			closer = rw
		}
	}

	levelVar := &slog.LevelVar{}
	lvl, err := ParseLevel(settings.Level)
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, err
	}
	levelVar.Set(lvl)

	incContent := &atomic.Bool{}
	incContent.Store(settings.IncludeContent)

	hOpts := &slog.HandlerOptions{Level: levelVar}
	var base slog.Handler
	if strings.EqualFold(strings.TrimSpace(settings.Format), "json") {
		base = slog.NewJSONHandler(w, hOpts)
	} else {
		base = slog.NewTextHandler(w, hOpts)
	}

	rh := &redactingHandler{
		base:           base,
		includeContent: incContent,
	}
	return &Logger{
		writer:         w,
		closer:         closer,
		levelVar:       levelVar,
		includeContent: incContent,
		handler:        rh,
		slogger:        slog.New(rh),
	}, nil
}

// Slog returns the structured *slog.Logger backed by this Logger.
func (l *Logger) Slog() *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l.slogger
}

// StdLogger returns a *log.Logger adapter at level that routes messages
// through the redacting slog handler and rotating writer.
func (l *Logger) StdLogger(level slog.Level) *log.Logger {
	if l == nil {
		return log.Default()
	}
	return slog.NewLogLogger(l.handler, level)
}

// ApplySettings live-updates log level and include_content without restarting.
func (l *Logger) ApplySettings(settings config.LoggingSettings) error {
	if l == nil {
		return nil
	}
	lvl, err := ParseLevel(settings.Level)
	if err != nil {
		return err
	}
	l.levelVar.Set(lvl)
	l.includeContent.Store(settings.IncludeContent)
	return nil
}

// Close closes the underlying rotating writer if owned by this Logger.
func (l *Logger) Close() error {
	if l == nil || l.closer == nil {
		return nil
	}
	return l.closer.Close()
}

// ParseLevel converts a config logging.level string to slog.Level.
func ParseLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("logging: invalid level %q", raw)
	}
}

func normalizeSettings(s config.LoggingSettings) config.LoggingSettings {
	def := config.DefaultConfig().Logging
	if strings.TrimSpace(s.Level) == "" {
		s.Level = def.Level
	}
	if strings.TrimSpace(s.Format) == "" {
		s.Format = def.Format
	}
	if s.MaxSizeMB <= 0 {
		s.MaxSizeMB = def.MaxSizeMB
	}
	if s.MaxFiles <= 0 {
		s.MaxFiles = def.MaxFiles
	}
	return s
}

type handlerStep struct {
	group string
	attrs []slog.Attr
}

type redactingHandler struct {
	base           slog.Handler
	includeContent *atomic.Bool
	steps          []handlerStep
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	inc := h.includeContent != nil && h.includeContent.Load()

	// Build a fresh Record so both message and attributes are sanitized according
	// to the current live includeContent flag.
	out := slog.NewRecord(r.Time, r.Level, sanitizeString(r.Message, inc), r.PC)

	cur := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		cur = append(cur, sanitizeAttr(a, inc))
		return true
	})

	for i := len(h.steps) - 1; i >= 0; i-- {
		st := h.steps[i]
		if st.group != "" {
			if len(cur) > 0 {
				cur = []slog.Attr{slog.GroupAttrs(st.group, cur...)}
			}
			continue
		}
		pref := make([]slog.Attr, 0, len(st.attrs)+len(cur))
		for _, a := range st.attrs {
			pref = append(pref, sanitizeAttr(a, inc))
		}
		cur = append(pref, cur...)
	}
	out.AddAttrs(cur...)

	return h.base.Handle(ctx, out)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	steps := append(slices.Clone(h.steps), handlerStep{attrs: slices.Clone(attrs)})
	return &redactingHandler{
		base:           h.base,
		includeContent: h.includeContent,
		steps:          steps,
	}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if strings.TrimSpace(name) == "" {
		return h
	}
	steps := append(slices.Clone(h.steps), handlerStep{group: name})
	return &redactingHandler{
		base:           h.base,
		includeContent: h.includeContent,
		steps:          steps,
	}
}
