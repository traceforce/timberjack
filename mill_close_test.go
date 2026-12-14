package timberjack

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newMillTestLogger returns a gzip-compressing logger with RotateOnClose in a
// temp dir.
func newMillTestLogger(t *testing.T) *Logger {
	t.Helper()
	return &Logger{
		Filename:      filepath.Join(t.TempDir(), "mill.log"),
		MaxBackups:    10,
		Compression:   "gzip",
		RotateOnClose: true,
	}
}

// A rotation's background mill pass and Close's final pass must not compress
// at the same time: both would compress the same backup. The background
// compression is held until Close has had time to reach its own pass.
func TestCloseFinalPassDoesNotOverlapBackgroundCompression(t *testing.T) {
	l := newMillTestLogger(t)
	var inFlight, maxInFlight atomic.Int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	l.compressHook = func(src, dst string) error {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		return compressLogFile(src, dst)
	}

	if _, err := l.Write([]byte("before rotate\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil { // starts the background mill
		t.Fatal(err)
	}
	select {
	case <-started: // background pass is inside a compression
	case <-time.After(5 * time.Second):
		t.Fatal("background compression never started")
	}
	if _, err := l.Write([]byte("after rotate\n")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- l.Close() }() // RotateOnClose: Close's own pass
	select {
	case <-started: // a second compression started while the first is held
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if got := maxInFlight.Load(); got > 1 {
		t.Fatalf("%d compressions ran at once, want 1", got)
	}
}

// Without RotateOnClose, Close runs no final pass, so a mill pass still queued
// when Close is called must run: otherwise its backup is never compressed or
// reported to Callback.
func TestCloseKeepsQueuedPassWithoutRotateOnClose(t *testing.T) {
	l := newMillTestLogger(t)
	l.RotateOnClose = false
	var calls atomic.Int32
	firstIn := make(chan struct{})
	release := make(chan struct{})
	l.Callback = func(string, []string) {
		if calls.Add(1) == 1 {
			close(firstIn)
			<-release
		}
	}
	if _, err := l.Write([]byte("a\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil { // backup A, pass 1
		t.Fatal(err)
	}
	<-firstIn
	if _, err := l.Write([]byte("b\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil { // backup B, pass 2 queued
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("Callback ran %d times, want 2: the queued pass was dropped", got)
	}
	raw, err := filepath.Glob(filepath.Join(filepath.Dir(l.Filename), "mill-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		t.Fatalf("uncompressed backups left: %v", raw)
	}
}

// Close's final pass waits for a background pass to finish compressing, but
// not for its Callback (which may be a slow upload): Close must not take
// longer because of it.
func TestCloseDoesNotWaitForBackgroundCallback(t *testing.T) {
	l := newMillTestLogger(t)
	var calls atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	l.Callback = func(string, []string) {
		if calls.Add(1) == 1 { // the background pass's Callback
			<-release
		}
	}
	if _, err := l.Write([]byte("x\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("the background mill pass never reached its Callback")
	}

	done := make(chan error, 1)
	go func() { done <- l.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the background pass's Callback")
	}
}

// A Callback that writes to the same logger (e.g. to report an upload
// error) must not deadlock Close's final pass, and its write must land.
func TestCloseCallbackWritingToLoggerDoesNotDeadlock(t *testing.T) {
	l := newMillTestLogger(t)
	l.Callback = func(string, []string) {
		_, _ = l.Write([]byte("from callback\n"))
	}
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
	b, err := os.ReadFile(l.Filename)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "from callback") {
		t.Fatalf("the Callback's write is missing from %s: %q", l.Filename, b)
	}
}

// A second Close while the first is still in its final pass returns only
// after the first one, so "Close returned" still means the logger is done.
func TestSecondCloseWaitsForFirst(t *testing.T) {
	l := newMillTestLogger(t)
	inCallback := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	l.Callback = func(string, []string) {
		once.Do(func() { close(inCallback) })
		<-release
	}
	if _, err := l.Write([]byte("x\n")); err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() { first <- l.Close() }()
	select {
	case <-inCallback:
	case <-time.After(5 * time.Second):
		t.Fatal("the final pass never reached its Callback")
	}

	second := make(chan error, 1)
	go func() { second <- l.Close() }()
	select {
	case <-second:
		t.Fatal("the second Close returned while the first was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Close never returned")
	}
}
