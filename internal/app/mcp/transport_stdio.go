package mcp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
)

// stderrLogTailBytes is the maximum number of stderr bytes preserved
// per stdio MCP server for diagnostic surfacing in error messages.
// stderr is otherwise streamed line-by-line to the package logger.
const stderrLogTailBytes = 4 * 1024

// StdioTransport implements Transport for stdio-based communication (subprocess)
type StdioTransport struct {
	config      StdioTransportConfig
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderr      io.ReadCloser
	reader      *NewlineDelimitedReader
	writer      *NewlineDelimitedWriter
	processDone chan struct{}
	mu          sync.Mutex

	connected bool

	// Diagnostic state captured by background goroutines.
	// stderrTail keeps the most recent bytes the subprocess wrote to
	// stderr; exitErr captures the result of cmd.Wait so callers can
	// distinguish "process never started" from "process crashed with
	// rc=N + last log line was X".
	diagMu     sync.Mutex
	stderrTail []byte
	exitErr    error
	exited     bool
}

// NewStdioTransport creates a new stdio transport
func NewStdioTransport(config StdioTransportConfig) *StdioTransport {
	return &StdioTransport{
		config:    config,
		connected: false,
	}
}

// Connect starts the subprocess and establishes stdio communication
func (t *StdioTransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.connected {
		return fmt.Errorf("already connected")
	}

	// Check if command exists before trying to run it
	if _, err := exec.LookPath(t.config.Command); err != nil {
		return fmt.Errorf("command not found: %s", t.config.Command)
	}

	// Special handling for "go run" - check if target file exists
	if t.config.Command == "go" && len(t.config.Args) >= 2 && t.config.Args[0] == "run" {
		targetFile := t.config.Args[1]
		if _, err := os.Stat(targetFile); os.IsNotExist(err) {
			return fmt.Errorf("target file not found: %s", targetFile)
		}
	}

	// Special handling for "python/node/npx" with file argument
	if (t.config.Command == "python" || t.config.Command == "python3" ||
		t.config.Command == "node" || t.config.Command == "npx") && len(t.config.Args) >= 1 {
		targetFile := t.config.Args[0]
		// Only check if it looks like a file path (not a module name or flag)
		if len(targetFile) > 0 && targetFile[0] != '-' &&
			(len(targetFile) > 3 && (targetFile[len(targetFile)-3:] == ".py" ||
				targetFile[len(targetFile)-3:] == ".js" || targetFile[len(targetFile)-4:] == ".mjs")) {
			if _, err := os.Stat(targetFile); os.IsNotExist(err) {
				return fmt.Errorf("target file not found: %s", targetFile)
			}
		}
	}

	// Create command - use background context so process isn't killed when connect context times out
	// The process should live independently of the connection timeout
	t.cmd = exec.Command(t.config.Command, t.config.Args...)

	// Run the subprocess in its own process group so Close() can kill
	// the entire tree (e.g. "python3.11 -m foo" that exec's a wrapper
	// and the wrapper that re-execs another binary). Without this,
	// only the immediate child is signalled and grandchildren leak.
	t.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Set environment variables
	if t.config.Env != nil {
		env := os.Environ()
		for key, value := range t.config.Env {
			env = append(env, fmt.Sprintf("%s=%s", key, value))
		}
		t.cmd.Env = env
	}

	// Get stdin pipe
	stdin, err := t.cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to get stdin pipe: %w", err)
	}
	t.stdin = stdin

	// Get stdout pipe
	stdout, err := t.cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to get stdout pipe: %w", err)
	}
	t.stdout = stdout

	// Get stderr pipe for debugging
	stderr, err := t.cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to get stderr pipe: %w", err)
	}
	t.stderr = stderr

	// Start the command
	if err := t.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start command: %w", err)
	}

	// Create reader and writer
	t.reader = NewNewlineDelimitedReader(t.stdout)
	t.writer = NewNewlineDelimitedWriter(t.stdin)

	t.connected = true

	// Start goroutine to log stderr
	async.GoSafe(t.logStderr)

	// Monitor process exit in background. processDone is closed after cmd.Wait
	// returns so Close() can wait for reaping without calling Wait a second time.
	done := make(chan struct{})
	t.processDone = done
	async.GoSafe(func() { t.monitorProcess(done) })

	return nil
}

// monitorProcess monitors the subprocess and marks transport as disconnected if it exits.
// The exit error (and exit code) is captured into the transport so subsequent
// Send/Receive failures can include actionable context like "process exited
// with status N: <last stderr line>".
func (t *StdioTransport) monitorProcess(done chan struct{}) {
	defer close(done)
	if t.cmd == nil {
		return
	}

	err := t.cmd.Wait()

	t.diagMu.Lock()
	t.exitErr = err
	t.exited = true
	t.diagMu.Unlock()

	t.mu.Lock()
	wasConnected := t.connected
	t.connected = false
	t.mu.Unlock()

	if wasConnected && err != nil {
		logx.Warnf("MCP stdio server %q exited unexpectedly: %v", t.config.ServerName, err)
		if tail := t.stderrSnapshot(); len(tail) > 0 {
			logx.Warnf("MCP stdio server %q last stderr: %s", t.config.ServerName, tail)
		}
	}
}

// logStderr streams stderr output from the subprocess to the package logger
// AND keeps a bounded tail buffer so failure paths can include the last few
// KB of server diagnostics in their error messages.
func (t *StdioTransport) logStderr() {
	if t.stderr == nil {
		return
	}

	readStderrLines(t.stderr, func(line string) {
		if line != "" {
			logx.Debugf("[mcp:%s stderr] %s", t.config.ServerName, line)
		}
		t.appendStderrTail([]byte(line + "\n"))
	})
}

// maxStderrLineBytes 单行 stderr 保留上限：子进程持续输出无换行巨量 stderr
// 时不能无限增长内存（此前 ReadString('\\n') 会一直攒到换行为止）。
const maxStderrLineBytes = 4 << 10

// readStderrLines 逐行读取 stderr，超长行只保留前缀并丢弃直到换行的剩余部分。
func readStderrLines(r io.Reader, emit func(line string)) {
	br := bufio.NewReaderSize(r, 4096)
	line := make([]byte, 0, 256)
	lineTruncated := false
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(line) < maxStderrLineBytes {
				take := maxStderrLineBytes - len(line)
				if len(frag) < take {
					take = len(frag)
				}
				line = append(line, frag[:take]...)
				if take < len(frag) {
					lineTruncated = true
				}
			} else {
				lineTruncated = true
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 || err == nil {
			text := trimLineEnding(string(line))
			if lineTruncated {
				text += "…(stderr line truncated)"
			}
			emit(text)
		}
		line = line[:0]
		lineTruncated = false
		if err != nil {
			return
		}
	}
}

func (t *StdioTransport) appendStderrTail(b []byte) {
	t.diagMu.Lock()
	defer t.diagMu.Unlock()
	t.stderrTail = append(t.stderrTail, b...)
	if len(t.stderrTail) > stderrLogTailBytes {
		// Drop oldest bytes; keep the tail.
		drop := len(t.stderrTail) - stderrLogTailBytes
		t.stderrTail = append([]byte(nil), t.stderrTail[drop:]...)
	}
}

func (t *StdioTransport) stderrSnapshot() string {
	t.diagMu.Lock()
	defer t.diagMu.Unlock()
	if len(t.stderrTail) == 0 {
		return ""
	}
	return string(t.stderrTail)
}

// LastDiagnostics returns a human-friendly diagnostic string describing the
// subprocess state (whether it exited, with what error, and the tail of its
// stderr). Returns "" when there is nothing useful to report.
func (t *StdioTransport) LastDiagnostics() string {
	t.diagMu.Lock()
	exited, exitErr := t.exited, t.exitErr
	tail := string(t.stderrTail)
	t.diagMu.Unlock()

	switch {
	case exited && exitErr != nil && tail != "":
		return fmt.Sprintf("subprocess exited (%v); stderr tail: %s", exitErr, tail)
	case exited && exitErr != nil:
		return fmt.Sprintf("subprocess exited (%v)", exitErr)
	case exited:
		return "subprocess exited"
	case tail != "":
		return fmt.Sprintf("stderr tail: %s", tail)
	default:
		return ""
	}
}

// Send sends a message to the server.
//
// Honors ctx: if the subprocess stdin is back-pressured the write happens
// in a goroutine and we abandon it on ctx cancellation. We do NOT hold
// t.mu for the duration of the write — that would let a slow Send wedge
// IsConnected/Close.
func (t *StdioTransport) Send(ctx context.Context, message []byte) error {
	t.mu.Lock()
	if !t.connected {
		t.mu.Unlock()
		return fmt.Errorf("not connected")
	}
	w := t.writer
	t.mu.Unlock()

	if w == nil {
		return fmt.Errorf("not connected")
	}

	// Fast-path: if ctx already cancelled, refuse before writing.
	if err := ctx.Err(); err != nil {
		return err
	}

	done := make(chan error, 1)
	async.GoSafe(func() {
		done <- w.Write(message)
	})

	select {
	case err := <-done:
		if err != nil {
			if diag := t.LastDiagnostics(); diag != "" {
				return fmt.Errorf("write failed: %w (%s)", err, diag)
			}
			return err
		}
		return nil
	case <-ctx.Done():
		// Cannot cancel an in-flight Write on a pipe; closing stdin
		// would unblock it. We deliberately don't close here because
		// the same writer may be needed for the next Send if the
		// caller retries with a fresh context. The blocked goroutine
		// is bounded — Close() will eventually close the pipe.
		return ctx.Err()
	}
}

// Receive receives a message from the server
func (t *StdioTransport) Receive(ctx context.Context) ([]byte, error) {
	t.mu.Lock()
	reader := t.reader
	connected := t.connected
	t.mu.Unlock()

	if !connected {
		return nil, fmt.Errorf("not connected")
	}

	// Use a channel to make Read cancellable via context
	type readResult struct {
		message []byte
		err     error
	}
	resultChan := make(chan readResult, 1)

	async.GoSafe(func() {
		message, err := reader.Read()
		resultChan <- readResult{message, err}
	})

	select {
	case result := <-resultChan:
		if result.err != nil {
			if diag := t.LastDiagnostics(); diag != "" {
				return nil, fmt.Errorf("failed to read message: %w (%s)", result.err, diag)
			}
			return nil, fmt.Errorf("failed to read message: %w", result.err)
		}
		return result.message, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close closes the transport.
//
// cmd.Wait is owned by monitorProcess (a goroutine started in Connect); it
// closes processDone once the child is reaped. Close therefore must not call
// cmd.Wait itself (concurrent Wait on the same *exec.Cmd is undefined) and
// must release t.mu before waiting, otherwise monitorProcess would deadlock
// trying to update connected.
func (t *StdioTransport) Close() error {
	t.mu.Lock()
	if !t.connected {
		t.mu.Unlock()
		return nil
	}
	wasConnected := t.connected
	t.connected = false
	stdin, stdout, stderr := t.stdin, t.stdout, t.stderr
	cmd, done := t.cmd, t.processDone
	t.mu.Unlock()
	_ = wasConnected

	var errs []error

	// Close stdin
	if stdin != nil {
		if err := stdin.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close stdin: %w", err))
		}
	}

	// Close stdout
	if stdout != nil {
		if err := stdout.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close stdout: %w", err))
		}
	}

	// Close stderr
	if stderr != nil {
		if err := stderr.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close stderr: %w", err))
		}
	}

	// Kill the entire process group (we set Setpgid in Connect) so that
	// any grandchildren spawned by the MCP server are also reaped.
	if cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		// Negative PID == kill the whole pgid we set up at start.
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			// Fall back to direct kill if pgid signalling fails
			// (e.g. permission denied on some restricted setups).
			if err2 := cmd.Process.Kill(); err2 != nil {
				errs = append(errs, fmt.Errorf("failed to kill process: %w (pgid kill: %v)", err2, err))
			}
		}
	}

	// Wait for monitorProcess to reap the child (bounded so a wedged child
	// cannot block shutdown forever).
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			errs = append(errs, fmt.Errorf("timed out waiting for process exit"))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors closing transport: %v", errs)
	}

	return nil
}

// IsConnected checks if the transport is connected
func (t *StdioTransport) IsConnected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}

func trimLineEnding(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
