package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jakewan/field-docket/internal/store"
)

// strandedWAL returns the bytes of a -wal holding a committed observation not
// yet checkpointed into its database, taken from a store still open.
func strandedWAL(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open source store: %v", err)
	}
	if _, aerr := st.Append(context.Background(), store.Observation{
		Class: "stranded", Text: "An observation.", ScopeKind: "project", ScopeRef: "owner/repo",
	}); aerr != nil {
		t.Fatalf("append: %v", aerr)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatalf("read source -wal: %v", err)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close source store: %v", cerr)
	}
	return wal
}

// strandAt puts a -wal holding wal beside path, with an empty database at path
// when present is set and none otherwise: the two states in which opening the
// store would delete that -wal.
func strandAt(t *testing.T, path string, present bool, wal []byte) {
	t.Helper()
	if present {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("create database: %v", err)
		}
	}
	if err := os.WriteFile(path+"-wal", wal, 0o600); err != nil {
		t.Fatalf("write -wal: %v", err)
	}
}

// assertKept fails the test unless the file at path still holds want.
func assertKept(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s was changed", path)
	}
}

var strandedDatabases = []struct {
	name    string
	present bool
	// content overwrites a present database, which is otherwise left empty.
	content []byte
	state   string
}{
	{"an empty database", true, nil, "is empty"},
	{"a missing database", false, nil, "is missing"},
	// SQLite counts a one-byte file as having no pages, and the header check
	// refuses one as too short to be a database, so this is the case where
	// the stranded refusal has to win over the header's.
	{"a one-byte database", true, []byte{0}, "a single byte"},
}

// strandDatabase places d's database at path beside a -wal holding wal.
func strandDatabase(t *testing.T, path string, present bool, content, wal []byte) {
	t.Helper()
	strandAt(t, path, present, wal)
	if content != nil {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write database: %v", err)
		}
	}
}

// TestServeRefusesAStrandedWAL covers the server pointed at a store whose -wal
// opening it would delete. The refusal is served through both tools, like the
// other preconditions, so it reaches the calling agent; the startup report
// does not say a store will be created; and nothing is opened, so the -wal is
// still there to be copied.
func TestServeRefusesAStrandedWAL(t *testing.T) {
	wal := strandedWAL(t)
	for _, d := range strandedDatabases {
		t.Run(d.name, func(t *testing.T) {
			isolate(t)
			path := filepath.Join(t.TempDir(), "field-docket.db")
			strandDatabase(t, path, d.present, d.content, wal)

			target, err := resolveStore(context.Background(), storeFlags{store: path})
			if err != nil {
				t.Fatalf("resolveStore = %v, want a refusal to serve rather than an error", err)
			}
			refusal := target.refusal()
			if !errors.Is(refusal, store.ErrStrandedWAL) {
				t.Fatalf("refusal = %v, want the stranded -wal refusal", refusal)
			}
			for _, want := range []string{path, "named by --store", d.state, "copy", "not opened"} {
				if !strings.Contains(refusal.Error(), want) {
					t.Errorf("refusal does not mention %q: %v", want, refusal)
				}
			}
			if report := target.report(); strings.Contains(report, "will be created") {
				t.Errorf("report promises a new store: %s", report)
			}
			assertKept(t, path+"-wal", wal)
		})
	}
}

// TestServeRefusesAWALStrandedAfterResolution covers the window between
// resolving the store and opening it: a -wal stranded in it is refused in-band
// too, not as a startup exit.
func TestServeRefusesAWALStrandedAfterResolution(t *testing.T) {
	isolate(t)
	wal := strandedWAL(t)
	path := filepath.Join(t.TempDir(), "field-docket.db")
	strandAt(t, path, true, wal)

	st, refusal, err := openServed(context.Background(), storeTarget{path: path, source: sourceFlag})
	if st != nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}
	if err != nil {
		t.Fatalf("openServed failed instead of refusing: %v", err)
	}
	if !errors.Is(refusal, store.ErrStrandedWAL) || !strings.Contains(refusal.Error(), "named by --store") {
		t.Fatalf("refusal = %v, want the stranded -wal refusal naming where the path came from", refusal)
	}
	assertKept(t, path+"-wal", wal)
}

// TestServeRefusesFilesUncheckableAfterResolution covers the same window for
// files that could not be inspected when the store was opened, here a link at
// the store path that leads nowhere: the refusal is served, not a startup exit.
func TestServeRefusesFilesUncheckableAfterResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(filepath.Join(dir, "nowhere.db"), path); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	st, refusal, err := openServed(context.Background(), storeTarget{path: path, source: sourceFlag})
	if st != nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}
	if err != nil {
		t.Fatalf("openServed failed instead of refusing: %v", err)
	}
	if !errors.Is(refusal, store.ErrWALUnchecked) || !strings.Contains(refusal.Error(), "named by --store") {
		t.Fatalf("refusal = %v, want the uncheckable-files refusal naming where the path came from", refusal)
	}
}

// TestSnapshotRefusesAStrandedWAL covers snapshot, the command meant to
// protect the record. It refuses before opening the source, so the -wal is
// kept and the destination, commonly the last good backup, is untouched; and
// for a missing database it says why the -wal matters rather than only that
// no store exists.
func TestSnapshotRefusesAStrandedWAL(t *testing.T) {
	wal := strandedWAL(t)
	for _, d := range strandedDatabases {
		t.Run(d.name, func(t *testing.T) {
			isolate(t)
			source := filepath.Join(t.TempDir(), "field-docket.db")
			strandDatabase(t, source, d.present, d.content, wal)
			dest := filepath.Join(t.TempDir(), "backup.db")
			previous := []byte("the previous good backup")
			if err := os.WriteFile(dest, previous, 0o600); err != nil {
				t.Fatalf("seed destination: %v", err)
			}

			serr := runSnapshot(context.Background(), []string{"--store", source, dest})
			if !errors.Is(serr, store.ErrStrandedWAL) {
				t.Fatalf("snapshot = %v, want the stranded -wal refusal", serr)
			}
			if strings.Contains(serr.Error(), "no store exists") {
				t.Errorf("snapshot says only that no store exists: %v", serr)
			}
			assertKept(t, source+"-wal", wal)
			assertKept(t, dest, previous)
		})
	}
}

// TestStrandedWALRefusalOutranksPermissions covers a stranded -wal whose files
// are also loose, or cannot all be inspected. The -wal is what is at risk, so
// its refusal stands, carrying the permission findings with it; an exemption
// for loose modes does not lift it; and an inspection that stops short does
// not end startup with the reason only on stderr.
func TestStrandedWALRefusalOutranksPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	wal := strandedWAL(t)

	t.Run("loose modes, exempted", func(t *testing.T) {
		isolate(t)
		path := filepath.Join(t.TempDir(), "field-docket.db")
		strandAt(t, path, true, wal)
		if err := os.Chmod(path+"-wal", 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		config := writeConfigFor(t, path, "allow_unsafe_permissions:\n  - "+path+"\n")

		target, err := resolveStore(context.Background(), storeFlags{config: config})
		if err != nil {
			t.Fatalf("resolveStore = %v, want a refusal", err)
		}
		refusal := target.refusal()
		if !errors.Is(refusal, store.ErrStrandedWAL) {
			t.Fatalf("refusal = %v, want the stranded -wal refusal", refusal)
		}
		if !strings.Contains(refusal.Error(), "has mode 0644") {
			t.Errorf("refusal drops the mode finding: %v", refusal)
		}
	})

	t.Run("an inspection that stops short", func(t *testing.T) {
		isolate(t)
		path := longestNamePath(t)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Skipf("cannot create a file with a %d-byte name here: %v", 255, err)
		}

		target, err := resolveStore(context.Background(), storeFlags{store: path})
		if err != nil {
			t.Fatalf("resolveStore = %v, want the refusal served rather than a startup exit", err)
		}
		refusal := target.refusal()
		if !errors.Is(refusal, store.ErrWALUnchecked) || !strings.Contains(refusal.Error(), "could not check") {
			t.Fatalf("refusal = %v, want the refusal for files that could not be inspected", refusal)
		}
		if errors.Is(refusal, store.ErrStrandedWAL) {
			t.Errorf("refusal claims a -wal at risk that was never seen: %v", refusal)
		}
	})

	t.Run("a stranded -wal whose permissions cannot all be read", func(t *testing.T) {
		isolate(t)
		// Short enough that its -wal can be inspected and found stranded,
		// and long enough that its -journal cannot, so the permission
		// inspection stops short.
		path := filepath.Join(t.TempDir(), strings.Repeat("x", 255-len("-wal")))
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Skipf("cannot create a file with a %d-byte name here: %v", len(filepath.Base(path)), err)
		}
		strandAt(t, path, true, wal)

		target, err := resolveStore(context.Background(), storeFlags{store: path})
		if err != nil {
			t.Fatalf("resolveStore = %v, want the refusal served rather than a startup exit", err)
		}
		refusal := target.refusal()
		if !errors.Is(refusal, store.ErrStrandedWAL) {
			t.Fatalf("refusal = %v, want the stranded -wal refusal", refusal)
		}
		if !strings.Contains(refusal.Error(), "could not all be checked") {
			t.Errorf("refusal drops the incomplete permission inspection: %v", refusal)
		}
	})
}

// TestServeStillCreatesAndOpensStores covers the states the check must pass:
// a path with nothing at it, and an empty database whose -wal holds nothing.
func TestServeStillCreatesAndOpensStores(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"nothing at the path", func(*testing.T, string) {}},
		{"an empty database beside an empty -wal", func(t *testing.T, path string) {
			strandAt(t, path, true, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.setup(t, path)

			target, err := resolveStore(context.Background(), storeFlags{store: path})
			if err != nil || target.refusal() != nil {
				t.Fatalf("resolveStore = (%v, refusal %v), want a store to serve", err, target.refusal())
			}
			st, refusal, err := openServed(context.Background(), target)
			if err != nil || refusal != nil || st == nil {
				t.Fatalf("openServed = (%v, %v, %v), want an open store", st, refusal, err)
			}
			if cerr := st.Close(); cerr != nil {
				t.Errorf("close: %v", cerr)
			}
		})
	}
}
