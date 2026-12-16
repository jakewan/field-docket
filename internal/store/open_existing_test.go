package store

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenExistingRefusesAnythingButAStore covers the open a snapshot reads its
// source through. A snapshot replaces its destination, which is usually the
// previous good backup, so opening must never be the step that makes a store
// up: an empty docket copied over a backup destroys it as surely as a delete.
func TestOpenExistingRefusesAnythingButAStore(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
		// want is a fragment the refusal must carry.
		want string
	}{
		{"no file at the path", func(*testing.T, string) {}, "no store"},
		// The leftover of a first open interrupted before the schema was
		// written, or a path made with touch.
		{"an empty file", func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatalf("create empty file: %v", err)
			}
		}, "not a field-docket store"},
		// A mistyped path that lands on another program's database.
		{"another program's database", func(t *testing.T, path string) {
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatalf("open foreign database: %v", err)
			}
			if _, eerr := db.ExecContext(context.Background(), "CREATE TABLE notes (body TEXT)"); eerr != nil {
				t.Fatalf("create foreign table: %v", eerr)
			}
			if cerr := db.Close(); cerr != nil {
				t.Fatalf("close foreign database: %v", cerr)
			}
		}, "not a field-docket store"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.setup(t, path)
			// Refusing must also leave what is there untouched: the file may be
			// another program's, and switching its journal mode or writing a
			// header into it is a change its owner never asked for.
			before, berr := os.ReadFile(path)
			if berr != nil && !os.IsNotExist(berr) {
				t.Fatalf("read before: %v", berr)
			}
			t.Cleanup(func() {
				after, aerr := os.ReadFile(path)
				if aerr != nil && !os.IsNotExist(aerr) {
					t.Fatalf("read after: %v", aerr)
				}
				if !bytes.Equal(before, after) {
					t.Errorf("refusing changed the file at the path (%d bytes before, %d after)", len(before), len(after))
				}
			})

			st, err := OpenExisting(context.Background(), path)
			if err == nil {
				if cerr := st.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
				t.Fatal("OpenExisting opened something that was not a store")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("refusal does not say %q: %v", tt.want, err)
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("refusal does not name %s: %v", path, err)
			}
		})
	}
}

// TestOpenExistingCreatesNoDirectory covers a source whose directory is gone,
// as after a mistyped path: refusing must leave the filesystem as it found it.
func TestOpenExistingCreatesNoDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "field-docket.db")

	if st, err := OpenExisting(context.Background(), path); err == nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
		t.Fatal("OpenExisting opened a store in a directory that did not exist")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("OpenExisting left %s behind (stat: %v)", dir, err)
	}
}

// TestExistingConnectionsCreateNoFile covers the window after OpenExisting has
// seen the file and before SQLite opens it. A source removed in between must
// fail to open rather than be created empty by the driver, which asks SQLite
// to create by default; both handles carry the setting that stops it.
func TestExistingConnectionsCreateNoFile(t *testing.T) {
	for _, writable := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "field-docket.db")
		db, err := sql.Open("sqlite", dsn(path, writable, true))
		if err != nil {
			t.Fatalf("open handle: %v", err)
		}
		if perr := db.PingContext(context.Background()); perr == nil {
			t.Errorf("a connection (writable=%v) to a missing store succeeded", writable)
		}
		if cerr := db.Close(); cerr != nil {
			t.Errorf("close handle: %v", cerr)
		}
		if _, serr := os.Stat(path); !os.IsNotExist(serr) {
			t.Errorf("a connection (writable=%v) created %s (stat: %v)", writable, path, serr)
		}
	}
}

// TestOpenExistingOpensRealStores covers what it must still accept: a store
// with no observations yet is a store, and one written by an older binary is
// upgraded as Open would upgrade it, so a backup of it opens under this one.
func TestOpenExistingOpensRealStores(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
		want  int
	}{
		{"a store with no observations", func(t *testing.T, path string) {
			if err := openAt(t, path).Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
		}, 0},
		{"a store from an older binary", func(t *testing.T, path string) {
			versionOneStoreAt(t, path, 2)
		}, 2},
		// The usual backup: a server is running, so the sidecars exist and
		// recent observations may sit in the WAL rather than the main file.
		{"a store a server holds open", func(t *testing.T, path string) {
			openStoreAt(t, path)
		}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.setup(t, path)

			st, err := OpenExisting(context.Background(), path)
			if err != nil {
				t.Fatalf("OpenExisting refused a real store: %v", err)
			}
			t.Cleanup(func() {
				if cerr := st.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
			})
			page, err := st.List(context.Background(), Filter{})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if page.Total != tt.want {
				t.Errorf("store holds %d observations, want %d", page.Total, tt.want)
			}
		})
	}
}
