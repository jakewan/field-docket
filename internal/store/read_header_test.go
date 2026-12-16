package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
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

// shiftingHeader is a database header whose application ID reads as first on
// the first read and as later on any read after, as a checkpoint copying the
// header's page back could make it look to a reader taking no locks.
type shiftingHeader struct {
	first, later int32
	reads        int
}

func (h *shiftingHeader) ReadAt(p []byte, off int64) (int, error) {
	id := h.later
	if h.reads == 0 {
		id = h.first
	}
	h.reads++
	header := make([]byte, headerSize)
	copy(header, sqliteMagic)
	binary.BigEndian.PutUint32(header[applicationIDOffset:], uint32(id))
	if off >= int64(len(header)) {
		return 0, io.EOF
	}
	n := copy(p, header[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// TestReadHeaderActsOnAForeignIDOnlyWhenTwoReadsAgree pins that a foreign
// application ID is refused only when it reads the same twice. A refusal on a
// torn read would turn a store mid-checkpoint away as another program's; left
// unrefused, SQLite reads the ID again under its locks and decides.
func TestReadHeaderActsOnAForeignIDOnlyWhenTwoReadsAgree(t *testing.T) {
	const foreign int32 = 1196444487
	tests := []struct {
		name        string
		later       int32
		wantRefusal bool
	}{
		{name: "two reads agree", later: foreign, wantRefusal: true},
		{name: "the second read differs", later: applicationID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, err := readHeader(&shiftingHeader{first: foreign, later: tt.later})
			if got := errors.Is(err, ErrNotAStore); got != tt.wantRefusal {
				t.Fatalf("readHeader refused = %v (%v), want %v", got, err, tt.wantRefusal)
			}
			// Either way the header settles nothing it can act on.
			if kind != HeaderUnknown || err == nil {
				t.Errorf("readHeader = (%v, %v), want HeaderUnknown with a reason", kind, err)
			}
		})
	}
}

// TestReadHeaderNeverRefusesAStoreBeingCreated pins the header read against the
// normal case of several sessions starting at once: while other processes race
// to create the store at the path, every read of its header must conclude
// something short of a refusal. A refusal there would turn a session away from
// its own docket over a file another session was half-way through making.
func TestReadHeaderNeverRefusesAStoreBeingCreated(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	const rounds, creators = 3, 3
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	for round := range rounds {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("field-docket-%d.db", round))
		var cmds []*exec.Cmd
		var stdins []io.WriteCloser
		ready := make(chan error, creators)
		for range creators {
			cmd := exec.Command(exe, "-test.run=^$")
			cmd.Env = append(childEnv(), envHoldDB+"="+path)
			stdin, serr := cmd.StdinPipe()
			if serr != nil {
				t.Fatalf("creator stdin: %v", serr)
			}
			stdout, serr := cmd.StdoutPipe()
			if serr != nil {
				t.Fatalf("creator stdout: %v", serr)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if serr := cmd.Start(); serr != nil {
				t.Fatalf("start creator: %v", serr)
			}
			cmds, stdins = append(cmds, cmd), append(stdins, stdin)
			go func() {
				line, rerr := bufio.NewReader(stdout).ReadString('\n')
				if rerr == nil && strings.TrimSpace(line) != "ready" {
					rerr = fmt.Errorf("creator said %q", line)
				}
				ready <- rerr
			}()
		}

		var reads int
		seen := map[HeaderKind]int{}
		for pending := creators; pending > 0; {
			select {
			case rerr := <-ready:
				if rerr != nil {
					t.Errorf("creator did not become ready: %v", rerr)
				}
				pending--
			default:
				kind, herr := ReadHeader(path)
				reads++
				seen[kind]++
				if errors.Is(herr, ErrNotAStore) {
					t.Errorf("round %d, read %d: ReadHeader refused a store being created: %v", round, reads, herr)
				}
			}
		}
		for i, stdin := range stdins {
			if cerr := stdin.Close(); cerr != nil {
				t.Errorf("release creator: %v", cerr)
			}
			if werr := cmds[i].Wait(); werr != nil {
				t.Errorf("creator: %v", werr)
			}
		}
		t.Logf("round %d: %d reads, kinds seen %v", round, reads, seen)
	}
}
