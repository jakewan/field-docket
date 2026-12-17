//go:build unix

package store

import (
	"path/filepath"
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
