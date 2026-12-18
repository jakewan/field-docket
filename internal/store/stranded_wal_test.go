package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// strandedWALBytes returns the bytes of a -wal holding a committed
// observation that has not been checkpointed into its database: what a store
// path is left with when something outside field-docket truncates or removes
// the database file while its -wal stays.
func strandedWALBytes(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open source store: %v", err)
	}
	if _, aerr := st.Append(context.Background(), sample("stranded")); aerr != nil {
		t.Fatalf("append: %v", aerr)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatalf("read source -wal: %v", err)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close source store: %v", cerr)
	}
	if len(wal) == 0 {
		t.Fatal("the source store's -wal is empty; the fixture holds nothing to lose")
	}
	return wal
}

// assertUnchanged fails the test unless the file at path still holds want.
func assertUnchanged(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s was changed (%d bytes, was %d)", path, len(got), len(want))
	}
}

// TestStrandedWALRefusesWhatSQLiteWouldDelete pins the check to SQLite's own
// rule: opening a database with no pages deletes a -wal that stat shows to be
// non-empty or not a regular file (pager.c pagerOpenWalIfPresent, os_unix.c
// unixAccess). Each refusal must leave the -wal as it found it, and each pass
// is a state SQLite opens without deleting anything.
func TestStrandedWALRefusesWhatSQLiteWouldDelete(t *testing.T) {
	type strandedCase struct {
		name string
		// setup arranges the files in dir and returns the store path and the
		// -wal a refusal must name and leave alone.
		setup  func(t *testing.T, dir string) (path, wal string)
		refuse bool
		// unchecked marks a refusal for files that could not be inspected,
		// which must not claim that observations are at risk.
		unchecked bool
		want      []string
		wantNot   []string
	}
	stranded := strandedWALBytes(t)

	tests := []strandedCase{
		{
			name: "no database and no -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				return filepath.Join(dir, "field-docket.db"), ""
			},
		},
		{
			name: "an empty database and an empty -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				writeFileAt(t, path, nil)
				writeFileAt(t, path+"-wal", nil)
				return path, ""
			},
		},
		{
			// SQLite reports a one-byte file's size as zero (os_unix.c,
			// unixFileSize), so to the pager it has no pages.
			name: "a one-byte database beside a -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				writeFileAt(t, path, []byte{0})
				writeFileAt(t, path+"-wal", stranded)
				return path, path + "-wal"
			},
			refuse: true,
			want:   []string{"a single byte", "deletes that -wal", "moving them aside"},
		},
		{
			name: "a closed store beside a -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				seedClosedStore(t, path)
				writeFileAt(t, path+"-wal", stranded)
				return path, ""
			},
		},
		{
			name: "a missing database beside a -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				writeFileAt(t, path+"-wal", stranded)
				return path, path + "-wal"
			},
			refuse: true,
			want:   []string{"is missing", "deletes that -wal", "moving it aside"},
		},
		{
			name: "an empty database beside a -wal",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				writeFileAt(t, path, nil)
				writeFileAt(t, path+"-wal", stranded)
				return path, path + "-wal"
			},
			refuse: true,
			want:   []string{"is empty", "deletes that -wal", "copy", "moving them aside"},
		},
		{
			name: "an empty database beside a directory where the -wal goes",
			setup: func(t *testing.T, dir string) (string, string) {
				path := filepath.Join(dir, "field-docket.db")
				writeFileAt(t, path, nil)
				if err := os.Mkdir(path+"-wal", 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return path, ""
			},
			refuse:  true,
			want:    []string{"is empty", "a directory", "holds no observations", "moving it aside"},
			wantNot: []string{"copy"},
		},
	}

	if runtime.GOOS != "windows" {
		tests = append(tests, []strandedCase{
			{
				name: "an empty database beside a link to a -wal",
				setup: func(t *testing.T, dir string) (string, string) {
					path := filepath.Join(dir, "field-docket.db")
					writeFileAt(t, path, nil)
					elsewhere := filepath.Join(dir, "kept.wal")
					writeFileAt(t, elsewhere, stranded)
					symlink(t, elsewhere, path+"-wal")
					return path, elsewhere
				},
				refuse: true,
				want:   []string{"is empty"},
			},
			{
				name: "an empty database beside a dangling link where the -wal goes",
				setup: func(t *testing.T, dir string) (string, string) {
					path := filepath.Join(dir, "field-docket.db")
					writeFileAt(t, path, nil)
					symlink(t, filepath.Join(dir, "nowhere"), path+"-wal")
					return path, ""
				},
			},
			{
				name: "a link to an empty database whose -wal sits beside the target",
				setup: func(t *testing.T, dir string) (string, string) {
					target := filepath.Join(dir, "real", "field-docket.db")
					if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
						t.Fatalf("mkdir: %v", err)
					}
					writeFileAt(t, target, nil)
					writeFileAt(t, target+"-wal", stranded)
					link := filepath.Join(dir, "field-docket.db")
					symlink(t, target, link)
					return link, target + "-wal"
				},
				refuse: true,
				want: []string{
					filepath.Join("real", "field-docket.db-wal"), "is empty",
					"and the link at",
				},
			},
			{
				name: "a link and .. on the way to a missing database",
				setup: func(t *testing.T, dir string) (string, string) {
					deep := filepath.Join(dir, "p", "q")
					if err := os.MkdirAll(deep, 0o700); err != nil {
						t.Fatalf("mkdir: %v", err)
					}
					symlink(t, deep, filepath.Join(dir, "a"))
					wal := filepath.Join(dir, "p", "field-docket.db-wal")
					writeFileAt(t, wal, stranded)
					// Joined by hand: filepath.Join would clean "a/.." away
					// before the link is followed, as the kernel does not.
					return dir + "/a/../field-docket.db", wal
				},
				refuse: true,
				want:   []string{filepath.Join("p", "field-docket.db-wal"), "is missing"},
			},
			{
				name: "a link at the store path that leads nowhere",
				setup: func(t *testing.T, dir string) (string, string) {
					path := filepath.Join(dir, "field-docket.db")
					symlink(t, filepath.Join(dir, "nowhere.db"), path)
					return path, ""
				},
				refuse:    true,
				unchecked: true,
				want:      []string{"could not check"},
				wantNot:   []string{"may have observations"},
			},
			{
				name: "a link to an empty database with a -wal only beside the link",
				setup: func(t *testing.T, dir string) (string, string) {
					target := filepath.Join(dir, "real", "field-docket.db")
					if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
						t.Fatalf("mkdir: %v", err)
					}
					writeFileAt(t, target, nil)
					link := filepath.Join(dir, "field-docket.db")
					symlink(t, target, link)
					writeFileAt(t, link+"-wal", stranded)
					return link, ""
				},
			},
		}...)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, wal := tt.setup(t, t.TempDir())
			var before []byte
			if wal != "" {
				b, err := os.ReadFile(wal)
				if err != nil {
					t.Fatalf("read -wal: %v", err)
				}
				before = b
			}

			err := StrandedWAL(path)
			if !tt.refuse {
				if err != nil {
					t.Fatalf("StrandedWAL = %v, want nil", err)
				}
				return
			}
			want, other := ErrStrandedWAL, ErrWALUnchecked
			if tt.unchecked {
				want, other = other, want
			}
			if !errors.Is(err, want) || errors.Is(err, other) {
				t.Fatalf("StrandedWAL = %v, want %v and not %v", err, want, other)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("refusal does not mention %q: %v", w, err)
				}
			}
			for _, w := range tt.wantNot {
				if strings.Contains(err.Error(), w) {
					t.Errorf("refusal mentions %q: %v", w, err)
				}
			}
			if wal != "" {
				assertUnchanged(t, wal, before)
			}
		})
	}
}

// TestStrandedWALRefusesWhenItCannotLook covers an inspection that fails. A
// check that passed what it could not see would let the open go ahead and
// delete the very -wal it exists to keep, so it refuses instead.
func TestStrandedWALRefusesWhenItCannotLook(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX directory permissions that bind the test's user")
	}
	dir := filepath.Join(t.TempDir(), "sealed")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "field-docket.db")
	writeFileAt(t, path, nil)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("restore mode: %v", err)
		}
	})

	err := StrandedWAL(path)
	if !errors.Is(err, ErrWALUnchecked) || !strings.Contains(err.Error(), "could not check") {
		t.Fatalf("StrandedWAL = %v, want a refusal saying it could not check", err)
	}
}

// TestStrandedWALReadsTheWALBeforeTheDatabase covers a session starting while
// another is creating the store. The creator writes the database's first page
// before any -wal exists, and a database never shrinks, so reading the -wal
// first can never pair a non-empty -wal with an empty database that were not
// so together. Read the other way round, a database read as empty just before
// the creator's first page, and a -wal read just after its first frame, would
// refuse a store that is fine.
func TestStrandedWALReadsTheWALBeforeTheDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	writeFileAt(t, path, nil)
	stranded := strandedWALBytes(t)

	// The creator's first page lands, then its -wal, at whatever point the
	// check first looks at either.
	grown := false
	grow := func() {
		if grown {
			return
		}
		grown = true
		writeFileAt(t, path, make([]byte, 4096))
		writeFileAt(t, path+"-wal", stranded)
	}
	stat := func(name string) (os.FileInfo, error) {
		info, err := os.Stat(name)
		grow()
		return info, err
	}

	if err := strandedWAL(path, stat); err != nil {
		t.Fatalf("strandedWAL = %v, want nil for a store caught mid-creation", err)
	}
}

// TestOpeningAStrandedWALLeavesIt covers the opens themselves: each refuses
// before SQLite sees the path, so the -wal is kept, no -shm is made and, on the
// creating path, no database file is created for SQLite to find empty.
func TestOpeningAStrandedWALLeavesIt(t *testing.T) {
	stranded := strandedWALBytes(t)
	opens := []struct {
		name string
		open func(context.Context, string, ...Option) (*Store, error)
	}{
		{"Open", Open},
		{"OpenExisting", OpenExisting},
	}
	databases := []struct {
		name    string
		present bool
	}{
		{"an empty database", true},
		{"a missing database", false},
	}

	for _, o := range opens {
		for _, d := range databases {
			t.Run(o.name+" on "+d.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "field-docket.db")
				if d.present {
					writeFileAt(t, path, nil)
				}
				writeFileAt(t, path+"-wal", stranded)

				st, err := o.open(context.Background(), path)
				if st != nil {
					if cerr := st.Close(); cerr != nil {
						t.Errorf("close: %v", cerr)
					}
				}
				if !errors.Is(err, ErrStrandedWAL) {
					t.Fatalf("%s = %v, want ErrStrandedWAL", o.name, err)
				}
				assertUnchanged(t, path+"-wal", stranded)
				if _, serr := os.Stat(path + "-shm"); !errors.Is(serr, os.ErrNotExist) {
					t.Errorf("a -shm was created (stat: %v)", serr)
				}
				if !d.present {
					if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
						t.Errorf("a database file was created (stat: %v)", serr)
					}
				}
			})
		}
	}
}

// seedClosedStore makes a store at path and closes it.
func seedClosedStore(t *testing.T, path string) {
	t.Helper()
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close seeded store: %v", cerr)
	}
}

// symlink links newname to oldname, failing the test where it cannot.
func symlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

// TestStrandedWALNamesFilesByAbsolutePath covers a store path given relative
// to the directory the server started in. The operator reading the refusal is
// elsewhere, so a relative name would not say which files to copy.
func TestStrandedWALNamesFilesByAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFileAt(t, "field-docket.db", nil)
	writeFileAt(t, "field-docket.db-wal", strandedWALBytes(t))

	err := StrandedWAL("field-docket.db")
	if !errors.Is(err, ErrStrandedWAL) {
		t.Fatalf("StrandedWAL = %v, want ErrStrandedWAL", err)
	}
	real, rerr := filepath.EvalSymlinks(dir)
	if rerr != nil {
		t.Fatalf("resolve temp dir: %v", rerr)
	}
	if want := filepath.Join(real, "field-docket.db-wal"); !strings.Contains(err.Error(), want) {
		t.Errorf("refusal does not name %s: %v", want, err)
	}
}

// TestStrandedWALNamesAnUncheckablePathAbsolutely covers a relative store path
// whose files could not be inspected: the refusal is read away from the
// directory the server started in, so it names the path in full.
func TestStrandedWALNamesAnUncheckablePathAbsolutely(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	symlink(t, "nowhere.db", "field-docket.db")

	err := StrandedWAL("field-docket.db")
	if !errors.Is(err, ErrWALUnchecked) {
		t.Fatalf("StrandedWAL = %v, want ErrWALUnchecked", err)
	}
	real, rerr := filepath.EvalSymlinks(dir)
	if rerr != nil {
		t.Fatalf("resolve temp dir: %v", rerr)
	}
	msg := err.Error()
	if !strings.Contains(msg, filepath.Join(dir, "field-docket.db")) && !strings.Contains(msg, filepath.Join(real, "field-docket.db")) {
		t.Errorf("refusal does not name the store path in full: %v", err)
	}
}

// realTempDir is t.TempDir with any link in its path resolved, for a spec
// that compares a path with one the check resolved, as it resolves the
// store path the way SQLite does.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

// fakeInfo is a regular file of a given size, for sizes no test can write.
type fakeInfo struct{ size int64 }

func (f fakeInfo) Name() string       { return "field-docket.db" }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() os.FileMode  { return 0o600 }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return nil }

// TestStrandedWALRefusesASizeWhosePageCountWraps covers a database so large
// that SQLite's page count, held in 32 bits, can wrap to zero, which the pager
// reads as no pages (pager.c, pagerPagecount). The count depends on a page
// size this check does not read, so a size that wraps at any page size SQLite
// allows is refused, and a size that wraps at none is not.
func TestStrandedWALRefusesASizeWhosePageCountWraps(t *testing.T) {
	const smallestPage = 512
	tests := []struct {
		name   string
		size   int64
		refuse bool
	}{
		{"the largest size that cannot wrap", (1<<32 - 1) * smallestPage, false},
		{"a size that wraps at no page size", 2<<40 + 4096, false},
		{"the smallest size that wraps", (1<<32-1)*smallestPage + 1, true},
		{"a size that wraps at 4096-byte pages", (1 << 32) * 4096, true},
		{"a size that wraps only at the largest page", (1<<32-1)*65536 + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(realTempDir(t), "field-docket.db")
			writeFileAt(t, path, nil)
			writeFileAt(t, path+"-wal", strandedWALBytes(t))
			stat := func(p string) (os.FileInfo, error) {
				if p == path {
					return fakeInfo{tt.size}, nil
				}
				return os.Stat(p)
			}

			err := strandedWAL(path, stat)
			switch {
			case !tt.refuse && err != nil:
				t.Fatalf("strandedWAL = %v, want nil", err)
			case tt.refuse && !errors.Is(err, ErrWALUnchecked):
				t.Fatalf("strandedWAL = %v, want ErrWALUnchecked", err)
			}
		})
	}
}

// TestOpenRefusesBeforeMakingADirectoryThatWouldRevealAWAL covers a path
// whose meaning would change were Open to make its directory: a missing
// component hides a -wal further along, which the same spelling, through a
// link and "..", would reach once it existed. Open must not create a database
// beside it, and refuses before making the directory, since where the path
// leads cannot be checked until then.
func TestOpenRefusesBeforeMakingADirectoryThatWouldRevealAWAL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "real", "new"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	symlink(t, filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link"))
	wal := filepath.Join(dir, "real", "new", "field-docket.db-wal")
	stranded := strandedWALBytes(t)
	writeFileAt(t, wal, stranded)

	// Joined by hand, since filepath.Join would clean the ".." away.
	path := dir + "/new/../link/../new/field-docket.db"
	st, err := Open(context.Background(), path)
	if err == nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}
	if !errors.Is(err, ErrWALUnchecked) {
		t.Fatalf("Open = %v, want ErrWALUnchecked", err)
	}
	assertUnchanged(t, wal, stranded)
	if _, serr := os.Stat(filepath.Join(dir, "real", "new", "field-docket.db")); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("a database was created beside the -wal (stat: %v)", serr)
	}
}

// TestOpenKeepsToTheDirectoryItWasOpenedIn covers a relative store path and
// a caller that changes directory after Open returns. The read handle
// connects on first use, so a path left relative would reach another
// directory's files, unchecked.
func TestOpenKeepsToTheDirectoryItWasOpenedIn(t *testing.T) {
	ctx := context.Background()
	first, second := t.TempDir(), t.TempDir()
	stranded := strandedWALBytes(t)
	writeFileAt(t, filepath.Join(second, "field-docket.db"), nil)
	writeFileAt(t, filepath.Join(second, "field-docket.db-wal"), stranded)

	t.Chdir(first)
	st, err := Open(ctx, "field-docket.db")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	})
	if _, aerr := st.Append(ctx, sample("kept")); aerr != nil {
		t.Fatalf("Append: %v", aerr)
	}

	t.Chdir(second)
	page, err := st.List(ctx, Filter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if page.Total != 1 {
		t.Errorf("List found %d observations, want the one recorded where the store was opened", page.Total)
	}
	assertUnchanged(t, filepath.Join(second, "field-docket.db-wal"), stranded)
}

// TestOpenRefusesAPathItsMissingDirectoryWouldRedirect covers a path holding
// a ".." whose directory is missing. Once that directory exists, whoever
// makes it, the same spelling can turn through a link toward files no check
// could see beforehand: an existing docket, or loose sidecars SQLite
// would adopt for a database created beside them. So Open refuses before it
// makes anything.
func TestOpenRefusesAPathItsMissingDirectoryWouldRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, far string)
	}{
		{name: "an existing docket", plant: func(t *testing.T, far string) {
			closedStoreAt(t, filepath.Join(far, "field-docket.db"))
		}},
		{name: "a loose -wal and no docket", plant: func(t *testing.T, far string) {
			writeFileAt(t, filepath.Join(far, "field-docket.db-wal"), nil)
			chmod(t, filepath.Join(far, "field-docket.db-wal"), 0o644)
		}},
		{name: "a loose -shm and no docket", plant: func(t *testing.T, far string) {
			writeFileAt(t, filepath.Join(far, "field-docket.db-shm"), nil)
			chmod(t, filepath.Join(far, "field-docket.db-shm"), 0o644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			far := filepath.Join(dir, "real", "new")
			if err := os.MkdirAll(far, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.Mkdir(filepath.Join(dir, "real", "sub"), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			symlink(t, filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link"))
			tc.plant(t, far)
			before := snapshotDir(t, far)

			// Joined by hand, since filepath.Join would clean the ".." away.
			path := dir + "/new/../link/../new/field-docket.db"
			st, err := Open(context.Background(), path)
			if err == nil {
				if cerr := st.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
			}
			if !errors.Is(err, ErrWALUnchecked) {
				t.Fatalf("Open = %v, want ErrWALUnchecked", err)
			}
			if _, serr := os.Stat(filepath.Join(dir, "new")); !errors.Is(serr, os.ErrNotExist) {
				t.Errorf("Open made the missing directory before refusing (stat: %v)", serr)
			}
			if after := snapshotDir(t, far); !maps.Equal(before, after) {
				t.Errorf("the files the path would reach changed: before %v, after %v", before, after)
			}
		})
	}
}

// TestOpenServesALinkThenDotDotWhoseDirectoriesExist is the accept case to
// the refusal above: a ".." after a link, with every directory there already,
// leads where it leads before anything is made, so the checks see the files
// SQLite will use and nothing is refused, for the session that creates the
// store or one that opens it after.
func TestOpenServesALinkThenDotDotWhoseDirectoriesExist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "x"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	symlink(t, filepath.Join(dir, "a", "b"), filepath.Join(dir, "x", "link"))

	path := dir + "/x/link/../field-docket.db"
	for _, session := range []string{"first", "second"} {
		st, err := Open(context.Background(), path)
		if err != nil {
			t.Fatalf("%s session: Open = %v, want the store served", session, err)
		}
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "field-docket.db")); err != nil {
		t.Errorf("the store is not where the link and \"..\" lead: %v", err)
	}
}

// snapshotDir records the name, size and mode of each file in dir.
func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	got := make(map[string]string, len(entries))
	for _, e := range entries {
		info, ierr := e.Info()
		if ierr != nil {
			t.Fatalf("stat %s: %v", e.Name(), ierr)
		}
		got[e.Name()] = fmt.Sprintf("%d %v", info.Size(), info.Mode())
	}
	return got
}

// TestOpenMakesNoDirectoryTheKernelDoesNotReach covers a store path holding a
// link then a "..", whose directory exists where the kernel resolves it but
// not where the path is cleaned as text. The kernel takes the ".." from where
// the link leads, so the store's directory is the one under the link's
// target; the cleaned spelling names an unrelated directory, which Open must
// neither create nor be stopped by.
func TestOpenMakesNoDirectoryTheKernelDoesNotReach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, tc := range []struct {
		name string
		// atCleaned is what stands at the cleaned spelling's directory.
		atCleaned func(t *testing.T, p string)
	}{
		{name: "nothing", atCleaned: func(*testing.T, string) {}},
		{name: "a regular file", atCleaned: func(t *testing.T, p string) {
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			for _, d := range []string{filepath.Join(dir, "a", "b"), filepath.Join(dir, "a", "state"), filepath.Join(dir, "x")} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			}
			symlink(t, filepath.Join(dir, "a", "b"), filepath.Join(dir, "x", "link"))
			cleaned := filepath.Join(dir, "x", "state")
			tc.atCleaned(t, cleaned)
			before := snapshotDir(t, filepath.Join(dir, "x"))

			// Concatenated, since filepath.Join would clean the ".." away.
			st, err := Open(context.Background(), dir+"/x/link/../state/field-docket.db")
			if err != nil {
				t.Fatalf("Open = %v, want the store served where the kernel leads", err)
			}
			if cerr := st.Close(); cerr != nil {
				t.Errorf("close: %v", cerr)
			}
			if _, serr := os.Stat(filepath.Join(dir, "a", "state", "field-docket.db")); serr != nil {
				t.Errorf("the store is not where the link and \"..\" lead: %v", serr)
			}
			if after := snapshotDir(t, filepath.Join(dir, "x")); !maps.Equal(before, after) {
				t.Errorf("the directory the cleaned spelling names changed: before %v, after %v", before, after)
			}
		})
	}
}

// TestOpenRefusesALastDotDotWhoseDirectoryIsMissing covers a store path that
// ends in ".." under a directory that does not exist. Where it leads cannot be
// known until that directory is made, as for a ".." earlier in the path, so it
// is refused before anything is created.
func TestOpenRefusesALastDotDotWhoseDirectoryIsMissing(t *testing.T) {
	dir := realTempDir(t)
	_, err := Open(context.Background(), dir+"/new/..")
	if !errors.Is(err, ErrWALUnchecked) {
		t.Errorf("Open = %v, want ErrWALUnchecked", err)
	}
	if _, serr := os.Lstat(filepath.Join(dir, "new")); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("a directory was made before the refusal: %v", serr)
	}
}

// TestStrandedWALNamesEveryFileUnambiguouslyThroughJSON covers a stranded
// -wal in a directory whose name is not valid UTF-8. The refusal reaches the
// caller as JSON text, which carries such a byte as U+FFFD, so a name printed
// as it is would arrive as another name, perhaps another file's, in the very
// sentence that says which files to copy before anything is changed.
func TestStrandedWALNamesEveryFileUnambiguouslyThroughJSON(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a file system that takes a name that is not valid UTF-8")
	}
	dir := filepath.Join(realTempDir(t), "docket\xff")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db := filepath.Join(dir, "field-docket.db")
	for name, content := range map[string]string{db: "", db + "-wal": "frames", db + "-shm": "index"} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{name: "stranded", err: StrandedWAL(db), want: []string{db, db + "-wal", db + "-shm"}},
		{name: "unchecked", err: uncheckable(db, errors.New("cause")), want: []string{db}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("no refusal")
			}
			wire, err := json.Marshal(tc.err.Error())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got string
			if uerr := json.Unmarshal(wire, &got); uerr != nil {
				t.Fatalf("unmarshal: %v", uerr)
			}
			if strings.ContainsRune(got, utf8.RuneError) {
				t.Errorf("a name arrives with U+FFFD in it, so as another name:\n%s", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, strconv.Quote(w)) {
					t.Errorf("does not show %s escaped:\n%s", strconv.Quote(w), got)
				}
			}
		})
	}
}

// TestStrandedWALShowsTheCauseItCouldNotCheckUnambiguouslyThroughJSON covers a
// store path that is a link to nothing, where the target's name is not valid
// UTF-8. The refusal carries the error that stopped the check, which names the
// target, and reaches the caller as JSON text, which carries such a byte as
// U+FFFD. The cause is still reachable with errors.As, so a caller can tell
// what failed.
func TestStrandedWALShowsTheCauseItCouldNotCheckUnambiguouslyThroughJSON(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a file system that takes a name that is not valid UTF-8")
	}
	dir := realTempDir(t)
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(filepath.Join(dir, "gone\xff", "field-docket.db"), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	serr := StrandedWAL(link)
	if !errors.Is(serr, ErrWALUnchecked) {
		t.Fatalf("StrandedWAL = %v, want ErrWALUnchecked", serr)
	}
	var pe *fs.PathError
	if !errors.As(serr, &pe) {
		t.Errorf("the cause is not reachable as a *fs.PathError: %#v", serr)
	}
	wire, err := json.Marshal(serr.Error())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got string
	if uerr := json.Unmarshal(wire, &got); uerr != nil {
		t.Fatalf("unmarshal: %v", uerr)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Errorf("a name arrives with U+FFFD in it, so as another name:\n%s", got)
	}
	if !strings.Contains(got, `gone\xff`) {
		t.Errorf("does not show the target's name escaped:\n%s", got)
	}
}
