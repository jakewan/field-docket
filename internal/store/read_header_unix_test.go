//go:build unix

package store

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestReadHeaderRefusesAFIFOWithoutOpeningIt covers a named pipe at the store
// path. Opening one for reading blocks until something writes to it, so a
// header read that opened before asking what the path is would hang startup
// with nothing said anywhere. Not part of the agreement spec, which opens each
// file through SQLite and could hang the same way.
func TestReadHeaderRefusesAFIFOWithoutOpeningIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	_, err := ReadHeader(path)
	if !errors.Is(err, ErrNotAStore) || !strings.Contains(err.Error(), "it is a named pipe, not a regular file") {
		t.Errorf("ReadHeader = %v, want a refusal saying it is not a regular file", err)
	}
}

// TestReadHeaderRefusesAFIFOSwappedInAfterTheCheck reads a named pipe through
// the open ReadHeader makes after its first check, as it would meet one put in
// the path's place between the two: the open must neither hang waiting for a
// writer nor read the pipe as an empty file.
func TestReadHeaderRefusesAFIFOSwappedInAfterTheCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	type result struct {
		kind HeaderKind
		err  error
	}
	done := make(chan result, 1)
	go func() {
		kind, err := readHeaderFile(path)
		done <- result{kind, err}
	}()
	select {
	case r := <-done:
		if !errors.Is(r.err, ErrNotAStore) || !strings.Contains(r.err.Error(), "it is a named pipe, not a regular file") {
			t.Errorf("readHeaderFile = (%v, %v), want a refusal saying it is a named pipe", r.kind, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readHeaderFile blocked opening a named pipe")
	}
}
