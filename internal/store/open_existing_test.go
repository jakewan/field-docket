package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"modernc.org/sqlite"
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
			foreignDatabaseAt(t, path, 0)
		}, "not a field-docket store"},
		// Schema versions are small integers every program numbers from one, so
		// a version that matches this store's is no evidence it is a store.
		{"another program's database at a store's version", func(t *testing.T, path string) {
			foreignDatabaseAt(t, path, schemaVersion)
		}, "not a field-docket store"},
		{"another program's database at an older store's version", func(t *testing.T, path string) {
			foreignDatabaseAt(t, path, 1)
		}, "not a field-docket store"},
		// Below the first migration the reference schema is empty, so a
		// version no store can have must be refused before it is built.
		{"another program's database at a negative version", func(t *testing.T, path string) {
			foreignDatabaseAt(t, path, -1)
		}, "not a field-docket store"},
		// A table name is no more evidence than a version: another program can
		// keep a table called observation too, and migrating would add this
		// store's columns to it.
		{"another program's observation table", func(t *testing.T, path string) {
			rawDatabaseAt(t, path,
				"CREATE TABLE observation (station TEXT, temperature REAL)",
				"INSERT INTO observation VALUES ('north', 4.5)",
				"PRAGMA user_version = 1")
		}, "not a field-docket store"},
		// The header's application ID is how a program says a file is its own,
		// so one naming another program outranks a schema that looks right.
		{"a store-shaped database another program has claimed", func(t *testing.T, path string) {
			closedStoreAt(t, path)
			rawDatabaseAt(t, path, "PRAGMA application_id = 1196444487")
		}, "another program's application ID"},
		// A mistyped path can land on a file that is no database at all.
		{"a file that is not a database", textFileAt, "not an SQLite database"},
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
		// Dropping the append-only triggers is the documented redaction path,
		// so an unmarked store whose triggers are gone is still a store.
		{"a redacted store from an older binary", func(t *testing.T, path string) {
			versionOneStoreAt(t, path, 2)
			rawDatabaseAt(t, path,
				"DROP TRIGGER observation_no_update",
				"DROP TRIGGER observation_no_delete")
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

// foreignDatabaseAt writes a SQLite database another program might keep, with
// its own table and the given schema version.
func foreignDatabaseAt(t *testing.T, path string, version int) {
	t.Helper()
	rawDatabaseAt(t, path,
		"CREATE TABLE notes (body TEXT)",
		"INSERT INTO notes VALUES ('not an observation')",
		"PRAGMA user_version = "+strconv.Itoa(version))
}

// rawDatabaseAt runs stmts against the database at path through a plain
// connection, outside anything this package does on open.
func rawDatabaseAt(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			t.Fatalf("close raw database: %v", cerr)
		}
	}()
	for _, stmt := range stmts {
		if _, eerr := db.ExecContext(context.Background(), stmt); eerr != nil {
			t.Fatalf("%s: %v", stmt, eerr)
		}
	}
}

// applicationIDOf reads the application ID from the header of the database at
// path, without going through this package.
func applicationIDOf(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			t.Fatalf("close raw database: %v", cerr)
		}
	}()
	var id int
	if serr := db.QueryRowContext(context.Background(), "PRAGMA application_id").Scan(&id); serr != nil {
		t.Fatalf("read application ID: %v", serr)
	}
	return id
}

// TestStoresCarryTheApplicationID covers the mark SQLite designates for a
// program to say a database file is its own: Open sets it on a new store and
// on one written before the mark existed, and OpenExisting sets it on such a
// store once its schema shows it to be one, so a snapshot of it carries it too.
func TestStoresCarryTheApplicationID(t *testing.T) {
	tests := []struct {
		name string
		open func(t *testing.T, path string)
	}{
		{"a new store", func(t *testing.T, path string) { closedStoreAt(t, path) }},
		{"a store from before the mark, opened", func(t *testing.T, path string) {
			versionOneStoreAt(t, path, 1)
			closedStoreAt(t, path)
		}},
		{"a store from before the mark, opened for a snapshot", func(t *testing.T, path string) {
			versionOneStoreAt(t, path, 1)
			st, err := OpenExisting(context.Background(), path)
			if err != nil {
				t.Fatalf("OpenExisting: %v", err)
			}
			if cerr := st.Close(); cerr != nil {
				t.Fatalf("close: %v", cerr)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.open(t, path)
			if got := applicationIDOf(t, path); got != applicationID {
				t.Errorf("application ID = %#x, want %#x", got, applicationID)
			}
		})
	}
}

// TestSnapshotCopiesOnlyAStore covers the source changing between the open and
// the copy. The copy runs on a connection the open did not check, so a path
// whose directory is a symbolic link can be re-pointed in between at another
// program's database of the same name, and that database would replace the
// destination — usually the previous good backup.
func TestSnapshotCopiesOnlyAStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	root := t.TempDir()
	real, other := filepath.Join(root, "real"), filepath.Join(root, "other")
	for _, d := range []string{real, other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatalf("create %s: %v", d, err)
		}
	}
	closedStoreAt(t, filepath.Join(real, "field-docket.db"))
	foreignDatabaseAt(t, filepath.Join(other, "field-docket.db"), schemaVersion)
	link := filepath.Join(root, "current")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("link to the store: %v", err)
	}

	ctx := context.Background()
	st, err := OpenExisting(ctx, filepath.Join(link, "field-docket.db"))
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	})

	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatalf("re-point link: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup.db")
	previous := []byte("the previous good backup")
	if err := os.WriteFile(dest, previous, 0o600); err != nil {
		t.Fatalf("seed destination: %v", err)
	}
	if err := st.Snapshot(ctx, dest); err == nil || !strings.Contains(err.Error(), "not a field-docket store") {
		t.Errorf("snapshot = %v, want a refusal saying the copy is not a store", err)
	}
	if got, rerr := os.ReadFile(dest); rerr != nil || !bytes.Equal(got, previous) {
		t.Errorf("the previous backup was replaced (read error %v)", rerr)
	}
}

// TestOpenRefusesAnotherProgramsDatabase covers the server's open of a path
// that already holds a database field-docket did not make, as a mistyped
// --store or config can name. Serving it would migrate this store's tables
// into another program's file and mark it as a store, after which a snapshot
// would trust the mark. The open must refuse instead, with the error the
// composition root serves as a refusal, and leave the file as it found it.
func TestOpenRefusesAnotherProgramsDatabase(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"one with no schema version", func(t *testing.T, path string) { foreignDatabaseAt(t, path, 0) }},
		{"one at a store's version", func(t *testing.T, path string) { foreignDatabaseAt(t, path, schemaVersion) }},
		{"one at a negative version", func(t *testing.T, path string) { foreignDatabaseAt(t, path, -1) }},
		{"one with its own observation table", func(t *testing.T, path string) {
			rawDatabaseAt(t, path,
				"CREATE TABLE observation (station TEXT, temperature REAL)",
				"PRAGMA user_version = 1")
		}},
		{"a store-shaped one another program has claimed", func(t *testing.T, path string) {
			closedStoreAt(t, path)
			rawDatabaseAt(t, path, "PRAGMA application_id = 1196444487")
		}},
		{"a file that is not a database", textFileAt},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.setup(t, path)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read before: %v", err)
			}

			st, err := Open(context.Background(), path)
			if err == nil {
				if cerr := st.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
				t.Fatal("Open served a database that is not a store")
			}
			if !errors.Is(err, ErrNotAStore) {
				t.Errorf("refusal is not ErrNotAStore, so it would not be served as a refusal: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read after: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("refusing changed the file (%d bytes before, %d after)", len(before), len(after))
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, serr := os.Stat(path + suffix); serr == nil {
					t.Errorf("refusing left a %s file beside it", suffix)
				}
			}

			// The sequence that mattered: once the server has been pointed at
			// it, a snapshot must still refuse it.
			if st, oerr := OpenExisting(context.Background(), path); oerr == nil {
				if cerr := st.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
				t.Error("after the server's open, a snapshot accepted it")
			}
		})
	}
}

// TestOpenStillMakesAStoreOfAnEmptyFile covers what the server must keep
// doing: an empty file at the store path — left by an earlier open that was
// interrupted before writing the schema — is a store not yet made, not
// another program's database.
func TestOpenStillMakesAStoreOfAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create empty file: %v", err)
	}
	closedStoreAt(t, path)
	if got := applicationIDOf(t, path); got != applicationID {
		t.Errorf("application ID = %#x, want %#x", got, applicationID)
	}
}

// TestMigrateAdmitsUnderTheWriteLock covers the check migrate repeats after
// Open's probe. A file replaced between the probe and the migration — by
// another program, or through a re-pointed directory link — reaches migrate
// without having been probed, so migrate must refuse it on its own.
func TestMigrateAdmitsUnderTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	foreignDatabaseAt(t, path, schemaVersion)

	db, err := sql.Open("sqlite", dsn(path, true, false))
	if err != nil {
		t.Fatalf("open handle: %v", err)
	}
	t.Cleanup(func() {
		if cerr := db.Close(); cerr != nil {
			t.Errorf("close handle: %v", cerr)
		}
	})
	if merr := migrate(context.Background(), db, false); !errors.Is(merr, ErrNotAStore) {
		t.Errorf("migrate = %v, want ErrNotAStore", merr)
	}
	if got := applicationIDOf(t, path); got != 0 {
		t.Errorf("migrate marked another program's database as a store (application ID %#x)", got)
	}
}

// textFileAt writes a file that is not an SQLite database: what a mistyped
// store path lands on when it names someone's notes rather than a database.
func textFileAt(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("shopping list: eggs, flour, milk\n"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}
}

// TestNotADatabaseRefusalKeepsItsCause covers the refusal of a file that is
// not a database: classifying it must not discard SQLite's own error, or
// anything joined to it on the way out, such as a failure to close the
// inspection connection.
func TestNotADatabaseRefusalKeepsItsCause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	textFileAt(t, path)

	st, err := Open(context.Background(), path)
	if err == nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
		t.Fatal("Open served a file that is not a database")
	}
	if !errors.Is(err, ErrNotAStore) {
		t.Errorf("refusal is not ErrNotAStore: %v", err)
	}
	serr, ok := errors.AsType[*sqlite.Error](err)
	if !ok || serr.Code() != sqliteNotADB {
		t.Errorf("refusal dropped SQLite's error: %v", err)
	}
}
