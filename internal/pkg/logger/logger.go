package logger

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Level represents log level
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

var levelNames = [...]string{"DEBUG", "INFO", "WARN", "ERROR"}

func (l Level) String() string {
	if l >= 0 && int(l) < len(levelNames) {
		return levelNames[l]
	}
	return "UNKNOWN"
}

// Global default logger - initially uses io.Discard to avoid polluting UI.
// Call InitDefaultFileLogger to redirect logs to a file.
//
// IMPORTANT: std is never reassigned. Child loggers created via WithModule
// share std's underlying *state, so retargeting the writer (via SetWriter)
// is observed by every child immediately. Replacing std with a fresh
// *Logger would orphan all previously cached child loggers and silently
// drop their messages — see InitDefaultFileLogger.
var std = NewWithWriter(io.Discard, LevelInfo, "")

// stdMu serializes concurrent InitDefaultFileLogger / SetDefault calls.
var stdMu sync.Mutex

// SetDefault retargets the global default logger's underlying state to
// match l. Existing child loggers (cached e.g. in package-level vars at
// init time) keep working and pick up the new writer/level automatically.
func SetDefault(l *Logger) {
	if l == nil {
		return
	}
	stdMu.Lock()
	defer stdMu.Unlock()
	l.st.mu.Lock()
	w, c, lvl := l.st.writer, l.st.closer, l.st.level
	// Detach the source's closer so we don't double-close it on the next
	// SetWriter swap.
	l.st.closer = nil
	l.st.mu.Unlock()
	std.SetWriter(w, c)
	std.SetLevel(lvl)
}

// Default returns the global default logger
func Default() *Logger { return std }

// InitDefaultFileLogger initializes the global default logger to write to a file.
// This should be called early in the application startup to ensure all modules
// write logs to the file instead of stderr (which would pollute the UI).
//
// Safe to call multiple times — each call swaps the underlying writer and
// closes the previous file handle, if any.
func InitDefaultFileLogger(logPath string, level Level) error {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return fmt.Errorf("failed to open log file %q: %w", logPath, err)
	}
	stdMu.Lock()
	defer stdMu.Unlock()
	std.SetWriter(f, f)
	std.SetLevel(level)
	return nil
}

// state is the shared mutable state of a logger family. A parent and all
// of its WithModule-derived children point at the same *state, so that
// SetLevel / SetWriter / Close performed on the parent take effect for
// every child immediately. Without this, child loggers cached at package
// init time (e.g. session.log) would be permanently frozen at LevelInfo
// pointing at io.Discard, regardless of later InitDefaultFileLogger or
// SetLevel calls on the global default.
type state struct {
	mu     sync.Mutex
	writer io.Writer
	level  Level
	closer io.Closer // non-nil when writer owns a file we should close
}

// Logger wraps the standard logger with additional functionality
type Logger struct {
	st     *state
	module string
}

// New creates a new logger instance that writes to a file
func New(logPath string, level Level, module string) (*Logger, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return nil, err
	}
	l := NewWithWriter(f, level, module)
	l.st.closer = f
	return l, nil
}

// NewWithWriter creates a logger that writes to a custom writer
func NewWithWriter(w io.Writer, level Level, module string) *Logger {
	return &Logger{
		st: &state{
			writer: w,
			level:  level,
		},
		module: module,
	}
}

// WithModule creates a child logger with a specific module name. The child
// shares the parent's writer and level, so subsequent SetLevel / SetWriter
// calls on either propagate immediately to both.
func (l *Logger) WithModule(module string) *Logger {
	return &Logger{
		st:     l.st,
		module: module,
	}
}

// SetLevel sets the minimum log level for this logger family.
func (l *Logger) SetLevel(level Level) {
	l.st.mu.Lock()
	l.st.level = level
	l.st.mu.Unlock()
}

// GetLevel returns the current log level
func (l *Logger) GetLevel() Level {
	l.st.mu.Lock()
	defer l.st.mu.Unlock()
	return l.st.level
}

// SetWriter swaps the underlying writer for this logger family. Used by
// InitDefaultFileLogger to retarget the global default (and every child
// logger that was derived from it) to the real log file.
func (l *Logger) SetWriter(w io.Writer, closer io.Closer) {
	l.st.mu.Lock()
	old := l.st.closer
	l.st.writer = w
	l.st.closer = closer
	l.st.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// Close releases the underlying file handle if this logger owns one.
// Safe to call multiple times.
func (l *Logger) Close() error {
	l.st.mu.Lock()
	c := l.st.closer
	l.st.closer = nil
	l.st.writer = io.Discard
	l.st.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

// log writes a log message if the level is enabled
func (l *Logger) log(level Level, format string, args ...interface{}) {
	l.st.mu.Lock()
	if level < l.st.level {
		l.st.mu.Unlock()
		return
	}
	w := l.st.writer
	l.st.mu.Unlock()

	var sb strings.Builder
	sb.WriteString(time.Now().Format("2006-01-02 15:04:05.000"))
	sb.WriteString(fmt.Sprintf(" [%-5s] ", level.String()))

	if l.module != "" {
		sb.WriteString("[")
		sb.WriteString(l.module)
		sb.WriteString("] ")
	}

	if _, file, line, ok := runtime.Caller(2); ok {
		if idx := strings.LastIndex(file, "/"); idx >= 0 {
			file = file[idx+1:]
		}
		sb.WriteString(fmt.Sprintf("%s:%d ", file, line))
	}

	if len(args) > 0 {
		sb.WriteString(fmt.Sprintf(format, args...))
	} else {
		sb.WriteString(format)
	}
	sb.WriteByte('\n')

	// Best-effort write; we deliberately ignore errors so logging never
	// blocks or panics application code (e.g. a transient write error on
	// a rotated log file).
	_, _ = io.WriteString(w, sb.String())
}

func (l *Logger) Debug(format string, args ...interface{}) { l.log(LevelDebug, format, args...) }
func (l *Logger) Info(format string, args ...interface{})  { l.log(LevelInfo, format, args...) }
func (l *Logger) Warn(format string, args ...interface{})  { l.log(LevelWarn, format, args...) }
func (l *Logger) Error(format string, args ...interface{}) { l.log(LevelError, format, args...) }
