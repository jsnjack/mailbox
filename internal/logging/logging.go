// Package logging centralizes structured-logging setup so every layer shares
// one trace level and one set of handlers. The entry point wires Init from the
// --debug/--trace flags; internal packages log via slog.Default().
package logging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
)

// LevelTrace is the most verbose level, below slog.LevelDebug. Trace output is
// written only to the trace file so wire-level detail never reaches the terminal.
const LevelTrace = slog.Level(-8)

// bodyCap bounds how many bytes of a large value (an email body, a MIME blob, a
// raw API payload) a single trace line may contain, so one log entry can't dump
// megabytes even though trace deliberately records full content.
const bodyCap = 2048

// Trace logs at LevelTrace via the default logger. slog exposes no Trace method,
// so this wraps Log(ctx, LevelTrace, …) to give every package one ergonomic,
// consistent call for the finest-grained "what is happening right now" detail.
// Keep the message "pkg: action" and pass structured key/value args (ids,
// counts, sizes, durations, errors) — see AGENTS.md "Tracing".
func Trace(msg string, args ...any) {
	slog.Default().Log(context.Background(), LevelTrace, msg, args...)
}

// TraceContext is Trace with an explicit context (carries cancellation/deadline
// into the handler and any future context-scoped log attributes).
func TraceContext(ctx context.Context, msg string, args ...any) {
	slog.Default().Log(ctx, LevelTrace, msg, args...)
}

// Enabled reports whether trace-level logging is currently active. Guard with it
// only around genuinely expensive arg construction (hashing, re-serialising) —
// slog already skips disabled levels, and eager arg evaluation for cheap values
// (ids, counts, Body of an already-in-hand string) is not worth guarding.
func Enabled() bool {
	return slog.Default().Enabled(context.Background(), LevelTrace)
}

// Body caps a possibly-large string (email body, MIME part, raw payload) to
// bodyCap bytes for a trace line, appending a "…(+N more bytes)" marker when it
// truncates. Use it for any value whose length is caller-controlled or unbounded.
func Body(s string) string {
	if len(s) <= bodyCap {
		return s
	}
	extra := len(s) - bodyCap
	return s[:bodyCap] + "…(+" + itoa(extra) + " more bytes)"
}

// itoa avoids pulling strconv into this leaf package for one small use.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// Init configures the global slog logger and returns a cleanup function that
// must be deferred. Stderr gets warnings and errors, or debug output when debug
// is set. A non-empty tracePath also gets every record at trace level; the
// file is truncated first and never opened through a symlink, because /tmp is
// shared.
//
// Under trace, fd 2 points at the trace file too, so GTK/GLib diagnostics
// (g_warning/g_critical, e.g. "failed to activate action") and Go panics land
// in the log instead of on a terminal nobody is watching. The stderr handler
// and os.Stderr keep writing to the terminal through a duplicate of the
// original fd 2, so --debug output still shows and no line is written twice.
func Init(debug bool, tracePath string) (func(), error) {
	stderrLevel := slog.LevelWarn
	if debug {
		stderrLevel = slog.LevelDebug
	}
	cleanup := func() {}
	var traceHandler slog.Handler
	if tracePath != "" {
		f, err := os.OpenFile(tracePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return cleanup, fmt.Errorf("open trace log: %w", err)
		}
		terminal, err := redirectStderr(f)
		if err != nil {
			_ = f.Close()
			return cleanup, err
		}
		os.Stderr = terminal
		traceHandler = slog.NewTextHandler(f, &slog.HandlerOptions{Level: LevelTrace, ReplaceAttr: nameTrace})
		cleanup = func() {
			if err := f.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "close trace log:", err)
			}
		}
	}
	handlers := fanout{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: stderrLevel})}
	if traceHandler != nil {
		handlers = append(handlers, traceHandler)
	}
	slog.SetDefault(slog.New(handlers))
	return cleanup, nil
}

// redirectStderr points fd 2 at f and returns a file for the original fd 2.
// fd 2 then shares f's open file description, so slog and GLib writes to the
// trace interleave in order.
func redirectStderr(f *os.File) (*os.File, error) {
	fd, err := syscall.Dup(int(os.Stderr.Fd()))
	if err != nil {
		return nil, fmt.Errorf("duplicate stderr: %w", err)
	}
	syscall.CloseOnExec(fd)
	if err := syscall.Dup2(int(f.Fd()), int(os.Stderr.Fd())); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("point stderr at trace log: %w", err)
	}
	return os.NewFile(uintptr(fd), "/dev/stderr"), nil
}

// nameTrace renders LevelTrace as "TRACE" instead of slog's default "DEBUG-4",
// so the trace file reads cleanly for a human or an agent.
func nameTrace(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.LevelKey {
		if lv, ok := a.Value.Any().(slog.Level); ok && lv == LevelTrace {
			a.Value = slog.StringValue("TRACE")
		}
	}
	return a
}

// fanout sends each record to every handler that accepts its level.
type fanout []slog.Handler

func (f fanout) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f fanout) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f fanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(fanout, len(f))
	for i, h := range f {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (f fanout) WithGroup(name string) slog.Handler {
	out := make(fanout, len(f))
	for i, h := range f {
		out[i] = h.WithGroup(name)
	}
	return out
}
