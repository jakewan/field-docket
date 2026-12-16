package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// envHoldDB switches the test binary into a child that opens the store at the
// path it names, records one observation, says so on stdout, and holds the
// store open until its stdin closes.
const envHoldDB = "FIELD_DOCKET_TEST_HOLD_DB"

// runHoldChild is the child envHoldDB selects. A separate process is the
// point: reading the header of a file this process holds open through SQLite
// would drop this process's locks on it, so the case a header read meets in
// practice — another session's store — can only be built from another process.
func runHoldChild(path string) int {
	ctx := context.Background()
	st, err := Open(ctx, path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "holder: open: %v\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			fmt.Fprintf(os.Stderr, "holder: close: %v\n", cerr)
		}
	}()
	if _, aerr := st.Append(ctx, Observation{Class: "held", Text: "held open", ScopeKind: "user"}); aerr != nil {
		fmt.Fprintf(os.Stderr, "holder: append: %v\n", aerr)
		return 1
	}
	fmt.Println("ready")
	if _, rerr := io.Copy(io.Discard, os.Stdin); rerr != nil {
		fmt.Fprintf(os.Stderr, "holder: waiting: %v\n", rerr)
		return 1
	}
	return 0
}

// holdStoreOpen starts a child process that creates the store at path and
// keeps it open until the test ends.
func holdStoreOpen(t *testing.T, path string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(childEnv(), envHoldDB+"="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("holder stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("holder stdout: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if serr := cmd.Start(); serr != nil {
		t.Fatalf("start holder: %v", serr)
	}
	t.Cleanup(func() {
		if cerr := stdin.Close(); cerr != nil {
			t.Errorf("release holder: %v", cerr)
		}
		if werr := cmd.Wait(); werr != nil {
			t.Errorf("holder: %v\n%s", werr, stderr.String())
		}
	})
	line, rerr := bufio.NewReader(stdout).ReadString('\n')
	if rerr != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("holder did not become ready (%q, %v):\n%s", line, rerr, stderr.String())
	}
}

// writeFileAt writes content to path at 0600.
func writeFileAt(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// noMagicFileAt writes a file long enough to carry a database header, without
// SQLite's magic string and with nothing at the application ID's offset, so
// only the magic comparison can tell it from a database.
func noMagicFileAt(t *testing.T, path string) {
	t.Helper()
	content := bytes.Repeat([]byte("x"), 200)
	copy(content[68:72], []byte{0, 0, 0, 0})
	writeFileAt(t, path, content)
}

// headerFixtures are the files ReadHeader is asked about, with what it should
// conclude. Those it refuses are also the agreement spec's inputs.
var headerFixtures = []struct {
	name  string
	setup func(t *testing.T, path string)
	want  HeaderKind
	// refusal is a fragment of the not-a-store reason, or empty when the file
	// is not refused.
	refusal string
}{
	{"nothing at the path", func(*testing.T, string) {}, HeaderAbsent, ""},
	{"an empty file", func(t *testing.T, path string) { writeFileAt(t, path, nil) }, HeaderEmpty, ""},
	{"a closed store", closedStoreAt, HeaderMarked, ""},
	{"another program's unmarked database", func(t *testing.T, path string) {
		foreignDatabaseAt(t, path, 0)
	}, HeaderUnmarked, ""},
	{"a short text file", textFileAt, 0, "not an SQLite database"},
	{"a long file without SQLite's magic string", noMagicFileAt, 0, "not an SQLite database"},
	{"a short file that starts like a database", func(t *testing.T, path string) {
		writeFileAt(t, path, append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte{1}, 40)...))
	}, 0, "not an SQLite database"},
	{"another program's database carrying its application ID", func(t *testing.T, path string) {
		rawDatabaseAt(t, path, "CREATE TABLE notes (body TEXT)", "PRAGMA application_id = 1196444487")
	}, 0, "another program's application ID (0x47504b47)"},
	// The ID is a signed 32-bit integer, as SQLite's pragma reports it.
	{"another program's database carrying a negative application ID", func(t *testing.T, path string) {
		rawDatabaseAt(t, path, "CREATE TABLE notes (body TEXT)", "PRAGMA application_id = -2")
	}, 0, "another program's application ID (-0x2)"},
	{"a directory", func(t *testing.T, path string) {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}, 0, "it is a directory, not a regular file"},
}

// TestReadHeaderTellsWhatTheFileIs covers each conclusion a header read can
// reach without SQLite, and the reason it gives for a file that is not a store.
func TestReadHeaderTellsWhatTheFileIs(t *testing.T) {
	for _, tt := range headerFixtures {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.setup(t, path)

			kind, err := ReadHeader(path)
			if tt.refusal == "" {
				if err != nil {
					t.Fatalf("ReadHeader = %v, want %v", err, tt.want)
				}
				if kind != tt.want {
					t.Errorf("ReadHeader = %v, want %v", kind, tt.want)
				}
				return
			}
			if !errors.Is(err, ErrNotAStore) {
				t.Fatalf("ReadHeader = (%v, %v), want a not-a-store refusal", kind, err)
			}
			if !strings.Contains(err.Error(), tt.refusal) {
				t.Errorf("refusal does not say %q: %v", tt.refusal, err)
			}
		})
	}
}

// TestReadHeaderAgreesWithOpen covers the header read never refusing a file
// the server would have served: every file it refuses, opening refuses too.
// Asserted fixture by fixture, since the two can only be compared where both
// are run.
func TestReadHeaderAgreesWithOpen(t *testing.T) {
	for _, tt := range headerFixtures {
		if tt.refusal == "" {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			for _, open := range []struct {
				name string
				fn   func(context.Context, string) (*Store, error)
			}{
				{"Open", func(ctx context.Context, p string) (*Store, error) { return Open(ctx, p) }},
				{"OpenExisting", func(ctx context.Context, p string) (*Store, error) { return OpenExisting(ctx, p) }},
			} {
				path := filepath.Join(t.TempDir(), "field-docket.db")
				tt.setup(t, path)
				st, err := open.fn(context.Background(), path)
				if err == nil {
					if cerr := st.Close(); cerr != nil {
						t.Errorf("close: %v", cerr)
					}
					t.Errorf("%s served a file ReadHeader refuses", open.name)
				}
			}
		})
	}
}

// TestReadHeaderNeverRefusesALiveStore covers the store another session holds
// open. Until a checkpoint its application ID lives in the -wal, not in the
// header the file starts with, so the header reads as unmarked; refusing it
// would turn every session started beside a running one into a refusal.
func TestReadHeaderNeverRefusesALiveStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	holdStoreOpen(t, path)

	kind, err := ReadHeader(path)
	if err != nil {
		t.Fatalf("ReadHeader refused a store another process holds open: %v", err)
	}
	if kind != HeaderUnmarked {
		t.Errorf("ReadHeader = %v, want %v: the ID of a store held open is expected only in its -wal", kind, HeaderUnmarked)
	}
}

// TestReadHeaderOfAnUnreadableFileIsUnknown covers a file this process may not
// read. It is not refused as not a store, since nothing about it is known, so
// the permission check still decides, and its refusal still reaches the agent.
func TestReadHeaderOfAnUnreadableFileIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this process cannot read")
	}
	path := filepath.Join(t.TempDir(), "field-docket.db")
	closedStoreAt(t, path)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o600); err != nil {
			t.Errorf("restore mode: %v", err)
		}
	})

	kind, err := ReadHeader(path)
	if kind != HeaderUnknown || err == nil || errors.Is(err, ErrNotAStore) {
		t.Errorf("ReadHeader = (%v, %v), want %v with the read error", kind, err, HeaderUnknown)
	}
}
