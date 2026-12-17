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

// TestStrandedWALSaysToMoveWhatItCannotCopy covers the files beside a stranded
// -wal that are no regular file: a named pipe at the -shm, which copying would
// wait on forever, and a one-byte database beside a named pipe at the -wal,
// which the header check refuses if it is left where it is. Each must be moved
// aside, and only regular files copied.
func TestStrandedWALSaysToMoveWhatItCannotCopy(t *testing.T) {
	t.Run("a named pipe at the -shm", func(t *testing.T) {
		path := filepath.Join(realTempDir(t), "field-docket.db")
		writeFileAt(t, path, nil)
		writeFileAt(t, path+"-wal", strandedWALBytes(t))
		if err := syscall.Mkfifo(path+"-shm", 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}

		err := StrandedWAL(path)
		if !errors.Is(err, ErrStrandedWAL) {
			t.Fatalf("StrandedWAL = %v, want ErrStrandedWAL", err)
		}
		msg := err.Error()
		copyPart, movePart, ok := strings.Cut(msg, "once the copy is safe")
		if !ok {
			t.Fatalf("refusal gives no copy-then-move remedy: %v", err)
		}
		if strings.Contains(copyPart, path+"-shm") {
			t.Errorf("refusal says to copy the pipe at the -shm: %v", err)
		}
		if !strings.Contains(movePart, path+"-shm") {
			t.Errorf("refusal does not say to move the pipe at the -shm aside: %v", err)
		}
	})

	t.Run("a one-byte database beside a named pipe at the -wal", func(t *testing.T) {
		path := filepath.Join(realTempDir(t), "field-docket.db")
		writeFileAt(t, path, []byte{0})
		if err := syscall.Mkfifo(path+"-wal", 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}

		err := StrandedWAL(path)
		if !errors.Is(err, ErrStrandedWAL) {
			t.Fatalf("StrandedWAL = %v, want ErrStrandedWAL", err)
		}
		_, movePart, _ := strings.Cut(err.Error(), "so moving")
		if !strings.Contains(movePart, path+" ") && !strings.HasSuffix(strings.TrimSpace(movePart), path) {
			t.Errorf("refusal does not say to move the one-byte database aside: %v", err)
		}
	})
}
