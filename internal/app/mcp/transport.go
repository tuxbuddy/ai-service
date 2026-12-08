package mcp

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/tuxbuddy/ai-service/internal/pkg/logger"
)

// log is the package-level logger. It is initialised lazily from the
// global default logger at package init time so log writes never panic
// even before SetLogger is called by the agent.
var log *logger.Logger

func init() {
	log = logger.Default().WithModule("mcp")
}

// SetLogger overrides the package logger. The agent layer calls this
// during start-up so MCP messages land in the same log file the rest
// of the application uses.
func SetLogger(l *logger.Logger) {
	if l == nil {
		return
	}
	log = l.WithModule("mcp")
}

// MaxMessageBytes caps the size of a single inbound MCP message
// (per-line for newline-delimited transports, per-event for SSE).
//
// A misbehaving server that writes data without a delimiter can
// otherwise grow our read buffer without bound, which is both a
// memory-exhaustion DoS vector and a recipe for making truly long
// hangs look like normal operation. 4 MiB is far above any real-world
// MCP payload (initialize/tool list responses are typically < 64 KiB)
// while still bounding worst-case memory usage to a few MiB per
// connected server.
const MaxMessageBytes = 4 * 1024 * 1024

// Transport defines the interface for MCP communication transport
type Transport interface {
	// Connect establishes the transport connection
	Connect(ctx context.Context) error

	// Send sends a message to the server
	Send(ctx context.Context, message []byte) error

	// Receive receives a message from the server
	Receive(ctx context.Context) ([]byte, error)

	// Close closes the transport
	Close() error

	// IsConnected checks if the transport is connected
	IsConnected() bool
}

// TransportType represents the type of transport
type TransportType string

const (
	TransportStdio TransportType = "stdio"
	TransportSSE   TransportType = "sse"
	TransportHTTP  TransportType = "http"
)

// MessageReader is an interface for reading messages
type MessageReader interface {
	Read() ([]byte, error)
}

// MessageWriter is an interface for writing messages
type MessageWriter interface {
	Write([]byte) error
}

// StdioTransportConfig holds configuration for stdio transport
type StdioTransportConfig struct {
	// ServerName is the logical MCP server name. It is only used for
	// logging / diagnostics so error messages and stderr lines can
	// be attributed to the correct server when multiple servers run.
	ServerName string
	Command    string
	Args       []string
	Env        map[string]string
}

// SSETransportConfig holds configuration for SSE transport
type SSETransportConfig struct {
	ServerName string
	URL        string
	Headers    map[string]string
	// MaxReconnectInterval caps the exponential backoff between reconnect
	// attempts (1s -> 2s -> 4s -> ... -> cap). Defaults to 30s.
	MaxReconnectInterval time.Duration
	// HeartbeatInterval is the keep-alive check interval. If no data is
	// received within 2x this interval the stream is considered stale and
	// an automatic reconnect is attempted. Defaults to 10s. Set to 0 to
	// disable the heartbeat watcher / automatic reconnect.
	HeartbeatInterval time.Duration
}

// HTTPTransportConfig holds configuration for HTTP transport
type HTTPTransportConfig struct {
	ServerName string
	URL        string
	Headers    map[string]string
}

// NewlineDelimitedReader reads newline-delimited JSON messages
type NewlineDelimitedReader struct {
	reader io.Reader
	buffer []byte
}

// NewNewlineDelimitedReader creates a new newline-delimited reader
func NewNewlineDelimitedReader(reader io.Reader) *NewlineDelimitedReader {
	return &NewlineDelimitedReader{
		reader: reader,
		buffer: make([]byte, 0, 4096),
	}
}

// Read reads the next message.
//
// To prevent unbounded memory growth from a misbehaving / malicious MCP
// server that streams data without ever emitting a newline, the
// internal buffer is capped at MaxMessageBytes. When that cap is hit
// Read returns an error and discards the partial buffer so the caller
// can decide whether to disconnect.
func (r *NewlineDelimitedReader) Read() ([]byte, error) {
	buf := make([]byte, 1024)
	for {
		n, err := r.reader.Read(buf)
		if n > 0 {
			r.buffer = append(r.buffer, buf[:n]...)

			// Look for newline
			for i, b := range r.buffer {
				if b == '\n' {
					message := make([]byte, i)
					copy(message, r.buffer[:i])
					r.buffer = r.buffer[i+1:]
					return message, nil
				}
			}

			// SPEC-MCP: cap pending un-delimited bytes
			if len(r.buffer) > MaxMessageBytes {
				bufLen := len(r.buffer)
				r.buffer = r.buffer[:0]
				return nil, fmt.Errorf("message exceeds max size %d (got %d bytes without newline)", MaxMessageBytes, bufLen)
			}
		}
		if err != nil {
			if err == io.EOF && len(r.buffer) > 0 {
				message := make([]byte, len(r.buffer))
				copy(message, r.buffer)
				r.buffer = r.buffer[:0]
				return message, nil
			}
			return nil, err
		}
	}
}

// NewlineDelimitedWriter writes newline-delimited JSON messages
type NewlineDelimitedWriter struct {
	writer io.Writer
}

// NewNewlineDelimitedWriter creates a new newline-delimited writer
func NewNewlineDelimitedWriter(writer io.Writer) *NewlineDelimitedWriter {
	return &NewlineDelimitedWriter{
		writer: writer,
	}
}

// Write writes a message
func (w *NewlineDelimitedWriter) Write(message []byte) error {
	// Write message
	if _, err := w.writer.Write(message); err != nil {
		return err
	}
	// Write newline
	if _, err := w.writer.Write([]byte("\n")); err != nil {
		return err
	}
	return nil
}
