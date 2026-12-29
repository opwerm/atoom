package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const socketOfChild = "SERVE_CHILD_SOCKET"

// TestServeChild is the program, run by the test below in a process of its own.
func TestServeChild(t *testing.T) {
	socket := os.Getenv(socketOfChild)
	if socket == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	run(ctx, []string{"serve", "--socket", socket, "--address", "http://127.0.0.1:1", "--model", "m", "--engine-version", "1",
		"--service", "local", "--reach", "machine", "--layout-address", "http://127.0.0.1:1", "--layout-reach", "machine",
		"--layout-build", "b"}, io.Discard, os.Stderr)
}

// The program that serves holds files of the host: another process of its user cannot read its memory, environment or open files.
func TestTheServingProgramIsNotDumpable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads the memory of any process")
	}
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	c := exec.Command(os.Args[0], "-test.run=^TestServeChild$") //nolint:gosec // this binary
	c.Env = append(os.Environ(), socketOfChild+"="+socket)
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no socket")
		}
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/environ", c.Process.Pid))
	if err == nil {
		_ = f.Close()
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the environment of the program: %v", err)
	}
}
