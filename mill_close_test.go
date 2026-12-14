package timberjack

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// newMillTestLogger returns a gzip-compressing logger in a temp dir whose
// Callback runs cb for every mill pass that has files to report.
func newMillTestLogger(t *testing.T, cb func(l *Logger)) *Logger {
	t.Helper()
	l := &Logger{
		Filename:      filepath.Join(t.TempDir(), "mill.log"),
		MaxBackups:    10,
		Compression:   "gzip",
		RotateOnClose: true,
	}
	l.Callback = func(string, []string) { cb(l) }
	return l
}

// A rotation's background mill pass and Close's final pass must not run at
// the same time: both would compress the same backup.
func TestCloseDoesNotOverlapBackgroundMill(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	l := newMillTestLogger(t, func(*Logger) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
	})
	if _, err := l.Write([]byte("before rotate\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil { // starts the background mill
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("after rotate\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil { // RotateOnClose: Close's own mill pass
		t.Fatal(err)
	}
	if got := maxInFlight.Load(); got > 1 {
		t.Fatalf("%d mill passes ran at once, want 1", got)
	}
}

// After Close returns, no mill pass is still running in the background.
func TestCloseWaitsForBackgroundMill(t *testing.T) {
	var running atomic.Bool
	l := newMillTestLogger(t, func(*Logger) {
		running.Store(true)
		time.Sleep(100 * time.Millisecond)
		running.Store(false)
	})
	if _, err := l.Write([]byte("x\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // let the background pass start
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if running.Load() {
		t.Fatal("a mill pass was still running after Close returned")
	}
}

// A Callback that logs to the same logger (e.g. an upload that reports an
// error) must not deadlock Close's final mill pass.
func TestCloseCallbackWritingToLoggerDoesNotDeadlock(t *testing.T) {
	l := newMillTestLogger(t, func(l *Logger) {
		_, _ = l.Write([]byte("from callback\n"))
	})
	if _, err := l.Write([]byte("x\n")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close deadlocked: its mill pass's Callback wrote to the logger")
	}
	if _, err := os.Stat(l.Filename); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
