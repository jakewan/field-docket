//go:build unix

package store

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestStrandedWALLeavesANonRegularDatabaseToTheHeaderCheck covers a named pipe
// at the store path beside a -wal. It reports a size of zero, but it is no
// empty database: the header check refuses it as not a regular file, and
// calling it empty here would give the operator a second, wrong account of it.
func TestStrandedWALLeavesANonRegularDatabaseToTheHeaderCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	writeFileAt(t, path+"-wal", strandedWALBytes(t))

	if err := StrandedWAL(path); err != nil {
		t.Fatalf("StrandedWAL = %v, want nil, leaving the pipe to the header check", err)
	}
}

// TestStrandedWALRefusesANonRegularWAL covers a named pipe where the -wal goes,
// beside an empty database. It reports a size of zero, but SQLite counts any
// file that is not regular as a -wal to delete, so it is no empty -wal.
func TestStrandedWALRefusesANonRegularWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	writeFileAt(t, path, nil)
	if err := syscall.Mkfifo(path+"-wal", 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	err := StrandedWAL(path)
	if !errors.Is(err, ErrStrandedWAL) || !strings.Contains(err.Error(), "a named pipe") {
		t.Fatalf("StrandedWAL = %v, want a refusal naming the pipe", err)
	}
	// Copying a pipe reads from it, which waits for a writer that never comes,
	// and it holds nothing to keep.
	if strings.Contains(err.Error(), "copy") {
		t.Errorf("refusal says to copy the pipe: %v", err)
	}
}
