//go:build linux || darwin

package manage

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWrapperScriptCleansTempFileOnSignal(t *testing.T) {
	dir := t.TempDir()
	wrapperPath, tempPath, readyPath := prepareWrapperTest(t, dir)
	payload := base64.StdEncoding.EncodeToString([]byte(`: > "$FAKE_READY_PATH"; exec sleep 30`))
	cmd := exec.Command("/bin/sh", wrapperPath, payload)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start wrapper: %v", err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wrapper payload did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if !waitForExit(cmd, 3*time.Second) {
		t.Fatal("wrapper did not stop after SIGTERM")
	}
	if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file still exists after SIGTERM: %v", err)
	}
}

func TestWrapperScriptPreservesExitCode(t *testing.T) {
	dir := t.TempDir()
	wrapperPath, tempPath, _ := prepareWrapperTest(t, dir)
	payload := base64.StdEncoding.EncodeToString([]byte("exit 7"))
	cmd := exec.Command("/bin/sh", wrapperPath, payload)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("wrapper error = %v, want exit code 7", err)
	}
	if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file still exists after non-zero exit: %v", err)
	}
}

func prepareWrapperTest(t *testing.T, dir string) (string, string, string) {
	t.Helper()
	wrapperPath := filepath.Join(dir, "wrapper.sh")
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeMktemp := "#!/bin/sh\n: > \"$FAKE_MKTEMP_PATH\"\nprintf '%s\\n' \"$FAKE_MKTEMP_PATH\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "mktemp"), []byte(fakeMktemp), 0o700); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(dir, "diaglite.test-temp")
	readyPath := filepath.Join(dir, "wrapper.ready")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_MKTEMP_PATH", tempPath)
	t.Setenv("FAKE_READY_PATH", readyPath)
	return wrapperPath, tempPath, readyPath
}

func waitForExit(cmd *exec.Cmd, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return false
	}
}
