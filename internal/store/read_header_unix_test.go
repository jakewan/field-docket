//go:build unix

package store

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
