package logging

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// helperEnv makes the test binary act as a logging child process: Init rewires
// fd 2 for the whole process, so each case runs in a fresh one.
const helperEnv = "MAILBOX_LOGGING_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		os.Exit(runHelper())
	}
	os.Exit(m.Run())
}

// runHelper logs one line through each path the app uses and returns the exit
// status: slog at every level, os.Stderr as main's error print uses it, and a
// raw write to fd 2 as GLib makes it.
func runHelper() int {
	cleanup, err := Init(os.Getenv("HELPER_DEBUG") == "1", os.Getenv("HELPER_TRACE"))
	if err != nil {
		if _, werr := os.Stdout.WriteString("init: " + err.Error()); werr != nil {
			return 3
		}
		return 2
	}
	Trace("trace-line")
	slog.Debug("debug-line")
	slog.Warn("warn-line")
	if _, err := os.Stderr.WriteString("stderr-line\n"); err != nil {
		return 4
	}
	if _, err := syscall.Write(2, []byte("fd2-line\n")); err != nil {
		return 5
	}
	cleanup()
	return 0
}

func TestInitRoutesEachLine(t *testing.T) {
	cases := []struct {
		name         string
		debug, trace bool
		stderr, file []string // lines that must appear exactly once
		notOnStderr  []string
	}{
		{name: "default", stderr: []string{"warn-line", "stderr-line", "fd2-line"},
			notOnStderr: []string{"debug-line", "trace-line"}},
		{name: "debug", debug: true, stderr: []string{"debug-line", "warn-line", "stderr-line", "fd2-line"},
			notOnStderr: []string{"trace-line"}},
		{name: "trace", trace: true, stderr: []string{"warn-line", "stderr-line"},
			file:        []string{"trace-line", "debug-line", "warn-line", "fd2-line"},
			notOnStderr: []string{"debug-line", "trace-line", "fd2-line"}},
		{name: "debug and trace", debug: true, trace: true, stderr: []string{"debug-line", "warn-line", "stderr-line"},
			file:        []string{"trace-line", "debug-line", "warn-line", "fd2-line"},
			notOnStderr: []string{"trace-line", "fd2-line"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tracePath := ""
			if tc.trace {
				tracePath = filepath.Join(t.TempDir(), "trace.log")
			}
			debug := "0"
			if tc.debug {
				debug = "1"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), helperEnv+"=1", "HELPER_TRACE="+tracePath, "HELPER_DEBUG="+debug)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("helper: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
			}
			for _, line := range tc.stderr {
				if n := strings.Count(stderr.String(), line); n != 1 {
					t.Errorf("stderr has %q %d times, want 1:\n%s", line, n, stderr.String())
				}
			}
			for _, line := range tc.notOnStderr {
				if strings.Contains(stderr.String(), line) {
					t.Errorf("stderr has %q:\n%s", line, stderr.String())
				}
			}
			if !tc.trace {
				return
			}
			data, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatalf("read trace: %v", err)
			}
			for _, line := range tc.file {
				if n := strings.Count(string(data), line); n != 1 {
					t.Errorf("trace has %q %d times, want 1:\n%s", line, n, data)
				}
			}
			if strings.Contains(string(data), "stderr-line") {
				t.Errorf("trace has the os.Stderr line, which belongs on the terminal:\n%s", data)
			}
			if !strings.Contains(string(data), "level=TRACE") {
				t.Errorf("trace lines are not labelled TRACE:\n%s", data)
			}
		})
	}
}

func TestInitRefusesSymlinkedTraceFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "trace.log")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(false, link); err == nil {
		t.Fatal("Init opened a trace file through a symlink")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" {
		t.Errorf("symlink target was truncated to %q", data)
	}
}
