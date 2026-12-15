package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogFileRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.log")
	log := &logFile{path: path, limit: 10}
	for _, text := range []string{"aaaa\n", "bbbb\n", "cccc\n", "a line over the limit\n", "dddd\n"} {
		if n, err := log.Write([]byte(text)); err != nil || n != len(text) {
			t.Fatalf("Write(%q) = %d, %v", text, n, err)
		}
		if text == "cccc\n" {
			expectFile(t, path, "cccc\n")
			expectFile(t, path+".1", "aaaa\nbbbb\n")
		}
	}
	expectFile(t, path, "dddd\n")
	expectFile(t, path+".1", "a line over the limit\n")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("back\n")); err != nil {
		t.Fatal(err)
	}
	expectFile(t, path, "back\n")
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", filepath.Base(path), got, err, want)
	}
}

// stopWriter ends the watch after n writes.
type stopWriter struct {
	io.Writer
	n    int
	stop func()
}

func (w *stopWriter) Write(p []byte) (int, error) {
	if w.n--; w.n <= 0 {
		w.stop()
	}
	return w.Writer.Write(p)
}

func TestWatchNeverSplitsARoundAcrossLogs(t *testing.T) {
	_, agy := newFakeAgy(t, `cat "$D/usage.json"`)
	path := filepath.Join(t.TempDir(), "quota.log")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := &stopWriter{Writer: &logFile{path: path, limit: 1}, n: 2, stop: cancel}
	(&app{out: out, agy: agy}).watch(ctx, time.Millisecond)
	for _, name := range []string{path, path + ".1"} {
		raw, err := os.ReadFile(name)
		text := string(raw)
		if err != nil || !strings.HasPrefix(text, "Antigravity quota") || !strings.HasSuffix(text, "Ctrl-C to quit.\n\n") {
			t.Errorf("%s = %q, %v", filepath.Base(name), text, err)
		}
	}
}

func TestLogUsage(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"--log", filepath.Join(dir, "quota.log")},
		{"--watch", "5m", "--log", ""},
		{"--watch", "5m", "--log", filepath.Join(dir, "missing", "quota.log")},
	} {
		if code := run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit = %d", args, code)
		}
	}
}
