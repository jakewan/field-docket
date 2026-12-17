package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jakewan/field-docket/internal/store"
)

// envHoldStore switches the test binary into a child that holds a store open:
// see holdStoreOpen.
const envHoldStore = "FIELD_DOCKET_TEST_HOLD_STORE"

// TestMain re-enters the test binary as a store-holding child when
// envHoldStore is set, and otherwise runs the tests.
func TestMain(m *testing.M) {
	if path := os.Getenv(envHoldStore); path != "" {
		os.Exit(holdChild(path))
	}
	os.Exit(m.Run())
}

// holdChild opens the store at path, records one observation, says so on
// stdout, and keeps the store open until stdin closes.
func holdChild(path string) int {
	ctx := context.Background()
	st, err := store.Open(ctx, path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "holder: open: %v\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			fmt.Fprintf(os.Stderr, "holder: close: %v\n", cerr)
		}
	}()
	if _, aerr := st.Append(ctx, store.Observation{Class: "held", Text: "held open", ScopeKind: "user"}); aerr != nil {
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

// holdStoreOpen has another process create the store at path and hold it open
// until the test ends: the store another session is serving. It is built in a
// separate process because the header read this spec exercises must never run
// beside an SQLite connection of its own process to the same file.
func holdStoreOpen(t *testing.T, path string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOCOVERDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, envHoldStore+"="+path)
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

// rawDatabase writes an SQLite database at path through a plain connection.
func rawDatabase(t *testing.T, path string, stmts ...string) {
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

// File makers for the store path, each what a mistyped or misdirected store
// path can land on.
func stampedForeignDB(t *testing.T, path string) {
	rawDatabase(t, path, "CREATE TABLE notes (body TEXT)", "PRAGMA application_id = 1196444487")
}

func unmarkedForeignDB(t *testing.T, path string) {
	rawDatabase(t, path, "CREATE TABLE notes (body TEXT)", "INSERT INTO notes VALUES ('kept elsewhere')")
}

func longTextFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte("shopping list: eggs, flour, milk\n"), 8), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}
}

func emptyFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
}

func directory(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
}

// TestResolveStoreSaysWhatTheFileAtTheStorePathIs is the issue's evidence
// table: what the operator is told about the file at the store path must
// depend on what the file is, not on which check reached it first.
//
// A file whose header proves it is not a store is refused as not a store at
// any mode, naming the path and what named it, and a loose mode adds that
// something outside field-docket put it there, since that may be a docket
// overwritten in place. A file whose header cannot settle it gets the
// permission refusal, worded for what the header did show.
func TestResolveStoreSaysWhatTheFileAtTheStorePathIs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}

	const (
		modeNote      = "never loosens a mode"
		tamperWording = "this docket is not being served"
		unmarked      = "does not carry field-docket's application ID"
	)
	tests := []struct {
		name string
		make func(t *testing.T, path string)
		mode os.FileMode
		// notAStore is a fragment the not-a-store refusal must carry; empty
		// means the file is not refused as not a store.
		notAStore string
		// unusable lists fragments the permission refusal must carry; nil
		// means there is none.
		unusable []string
		wantNot  []string
	}{
		{name: "another program's database carrying its ID, loose", make: stampedForeignDB, mode: 0o644,
			notAStore: "another program's application ID", wantNot: []string{tamperWording}},
		{name: "a text file, loose", make: longTextFile, mode: 0o644,
			notAStore: "not an SQLite database", wantNot: []string{tamperWording}},
		{name: "a directory, loose", make: directory, mode: 0o755,
			notAStore: "not a regular file", wantNot: []string{tamperWording}},
		{name: "a directory, private", make: directory, mode: 0o700,
			notAStore: "not a regular file", wantNot: []string{modeNote}},
		{name: "another program's database carrying its ID, private", make: stampedForeignDB, mode: 0o600,
			notAStore: "another program's application ID", wantNot: []string{modeNote}},
		{name: "a text file, private", make: longTextFile, mode: 0o600,
			notAStore: "not an SQLite database", wantNot: []string{modeNote}},
		{name: "another program's unmarked database, loose", make: unmarkedForeignDB, mode: 0o644,
			unusable: []string{unmarked, "may not be a docket at all", "check that --store names"},
			wantNot:  []string{tamperWording}},
		{name: "a closed store, loose", make: seedStore, mode: 0o644,
			unusable: []string{tamperWording}, wantNot: []string{unmarked}},
		{name: "a store another session holds open, loose", make: holdStoreOpen, mode: 0o644,
			unusable: []string{unmarked, "-wal"}},
		{name: "an empty file, loose", make: emptyFile, mode: 0o644,
			unusable: []string{"empty"}, wantNot: []string{tamperWording, "modified"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			path := filepath.Join(t.TempDir(), "field-docket.db")
			tt.make(t, path)
			if err := os.Chmod(path, tt.mode); err != nil {
				t.Fatalf("chmod: %v", err)
			}

			target, err := resolveStore(context.Background(), storeFlags{store: path})
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			refusal := target.refusal()

			switch {
			case tt.notAStore != "":
				if target.notAStore == nil || refusal == nil {
					t.Fatalf("not refused as not a store (refusal %v)", refusal)
				}
				if target.unusable != nil {
					t.Errorf("a file that is not a store also carries a permission refusal: %v", target.unusable)
				}
				msg := refusal.Error()
				for _, want := range []string{tt.notAStore, path, "named by --store", "check that --store names", "no schema or application ID"} {
					if !strings.Contains(msg, want) {
						t.Errorf("refusal does not say %q:\n%s", want, msg)
					}
				}
				if tt.mode.Perm()&0o077 != 0 && !strings.Contains(msg, modeNote) {
					t.Errorf("refusal of a loose file drops the sign that something outside field-docket put it there:\n%s", msg)
				}
			case tt.unusable != nil:
				if target.notAStore != nil {
					t.Fatalf("refused as not a store, which its header cannot show: %v", target.notAStore)
				}
				if target.unusable == nil {
					t.Fatal("no permission refusal for a loose file")
				}
				for _, want := range append([]string{path}, tt.unusable...) {
					if !strings.Contains(target.unusable.Error(), want) {
						t.Errorf("permission refusal does not say %q:\n%s", want, target.unusable)
					}
				}
			}
			if refusal != nil {
				for _, w := range tt.wantNot {
					if strings.Contains(refusal.Error(), w) {
						t.Errorf("refusal says %q, which this file does not warrant:\n%s", w, refusal)
					}
				}
			}
		})
	}
}

// TestResolveStoreNamesWhereTheDefaultCameFrom covers a store path nothing
// named: the advice must not send the operator to a --store they never passed.
func TestResolveStoreNamesWhereTheDefaultCameFrom(t *testing.T) {
	defaultStore, _ := isolate(t)
	if err := os.MkdirAll(filepath.Dir(defaultStore), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stampedForeignDB(t, defaultStore)

	target, err := resolveStore(context.Background(), storeFlags{})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	refusal := target.refusal()
	if refusal == nil {
		t.Fatal("another program's database at the default location was not refused")
	}
	if !strings.Contains(refusal.Error(), "default location") || strings.Contains(refusal.Error(), "check that --store") {
		t.Errorf("refusal does not say the default location was used, or blames --store:\n%s", refusal)
	}
}

// TestResolveStoreNeverExemptsAFileThatIsNotAStore covers the exemption meeting
// a file it cannot apply to: allow_unsafe_permissions says a store's loose
// modes are acceptable, which is no reason to serve a file that is no store.
func TestResolveStoreNeverExemptsAFileThatIsNotAStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	path := filepath.Join(t.TempDir(), "other.db")
	stampedForeignDB(t, path)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	configPath := writeConfigFor(t, path, "allow_unsafe_permissions:\n  - "+path+"\n")

	target, err := resolveStore(context.Background(), storeFlags{config: configPath})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if target.notAStore == nil {
		t.Fatal("an exempted path holding another program's database was not refused as not a store")
	}
	if !strings.Contains(target.refusal().Error(), "never loosens a mode") {
		t.Errorf("the exemption suppressed the mode finding, which governs serving and not reporting:\n%s", target.refusal())
	}
}

// TestRefusalOrder covers which refusal stands when several apply: the
// operator's ruling out of the store comes first, then a -wal that opening
// would delete, since that refusal says what to copy before anything else is
// done, then what the file is, and only then its permissions, whose advice
// presumes a docket.
func TestRefusalOrder(t *testing.T) {
	unnamed := errors.New("unnamed")
	notAStore := fmt.Errorf("%w: it is not an SQLite database", store.ErrNotAStore)
	unusable := errors.New("unusable")
	stranded := fmt.Errorf("%w: the database is empty", store.ErrStrandedWAL)

	all := storeTarget{path: "/x.db", source: sourceFlag, unnamed: unnamed, stranded: stranded, notAStore: notAStore, unusable: unusable}
	if got := all.refusal(); !errors.Is(got, unnamed) {
		t.Errorf("with every reason present, refusal = %v, want the --require-store refusal", got)
	}
	all.unnamed = nil
	if got := all.refusal(); !errors.Is(got, store.ErrStrandedWAL) || errors.Is(got, store.ErrNotAStore) {
		t.Errorf("without --require-store, refusal = %v, want the stranded -wal refusal", got)
	}
	all.stranded = nil
	if got := all.refusal(); !errors.Is(got, store.ErrNotAStore) || errors.Is(got, unusable) {
		t.Errorf("without --require-store, refusal = %v, want the not-a-store refusal", got)
	}
	all.notAStore = nil
	if got := all.refusal(); !errors.Is(got, unusable) {
		t.Errorf("with only permissions, refusal = %v, want the permission refusal", got)
	}
}

// captureLog collects what the standard logger writes during the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// TestSnapshotSaysWhatTheSourceIs covers snapshot meeting a source with loose
// modes. A file that is not a store is refused in snapshot's own words and
// leaves the previous backup alone; the warning that the record may have been
// modified is for a docket, so a file that turns out not to be one is never
// described that way, while a docket still gets it.
func TestSnapshotSaysWhatTheSourceIs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	const warning = "may have been modified"
	tests := []struct {
		name string
		make func(t *testing.T, path string)
		// refusal is a fragment of the error; empty means the snapshot succeeds.
		refusal     string
		wantWarning bool
	}{
		{name: "a text file", make: longTextFile, refusal: "snapshot will not copy"},
		// SQLite meets a directory as a file it cannot open, which says nothing
		// of what is at the path; only the header check calls it not a store.
		{name: "a directory", make: directory, refusal: "not a regular file"},
		{name: "another program's unmarked database", make: unmarkedForeignDB, refusal: "not a field-docket store"},
		{name: "an empty file", make: emptyFile, refusal: "not a field-docket store"},
		{name: "a store", make: seedStore, wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			source := filepath.Join(t.TempDir(), "source.db")
			tt.make(t, source)
			if err := os.Chmod(source, 0o644); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			dest := filepath.Join(t.TempDir(), "backup.db")
			previous := []byte("the previous good backup")
			if err := os.WriteFile(dest, previous, 0o600); err != nil {
				t.Fatalf("seed destination: %v", err)
			}
			logged := captureLog(t)

			err := runSnapshot(context.Background(), []string{"--store", source, dest})
			if tt.refusal == "" {
				if err != nil {
					t.Fatalf("snapshot: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("snapshot = %v, want a refusal saying %q", err, tt.refusal)
				}
				if got, rerr := os.ReadFile(dest); rerr != nil || !bytes.Equal(got, previous) {
					t.Errorf("the previous backup was replaced (read error %v)", rerr)
				}
			}
			if got := strings.Contains(logged.String(), warning); got != tt.wantWarning {
				t.Errorf("warning logged = %v, want %v; the log read:\n%s", got, tt.wantWarning, logged)
			}
		})
	}
}

// longestNamePath is a path whose final component is as long as most
// filesystems allow, so the store's sidecar paths, which extend it, are too
// long to inspect while the file itself can still be read.
func longestNamePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), strings.Repeat("x", 255))
}

// TestResolveStoreKeepsAHeaderRefusalWhenPermissionsCannotAllBeRead covers a
// permission inspection that fails part-way. Where the header has already
// shown the file is not a store, nothing will be served whatever the modes
// are, so that refusal is what the operator gets, with the findings collected
// before the failure and word that the inspection was incomplete. Where the
// file might still be served, an incomplete inspection is no basis to serve
// it, so the failure stays an error.
func TestResolveStoreKeepsAHeaderRefusalWhenPermissionsCannotAllBeRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	t.Run("a file the header refuses", func(t *testing.T) {
		isolate(t)
		path := longestNamePath(t)
		if err := os.WriteFile(path, []byte(strings.Repeat("a shopping list, not a database\n", 8)), 0o644); err != nil {
			t.Skipf("cannot create a file with a %d-byte name here: %v", 255, err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		target, err := resolveStore(context.Background(), storeFlags{store: path})
		if err != nil {
			t.Fatalf("resolveStore = %v, want the header's refusal kept", err)
		}
		if target.notAStore == nil {
			t.Fatal("notAStore is nil, want the header's refusal")
		}
		msg := target.refusal().Error()
		for _, want := range []string{"not an SQLite database", "has mode 0644", "could not all be checked"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal does not say %q:\n%s", want, msg)
			}
		}
	})
	t.Run("a file that might be served", func(t *testing.T) {
		isolate(t)
		// Short enough that its -wal and -shm can be inspected, so the
		// stranded -wal check has nothing to refuse, and long enough that
		// its -journal cannot, so the permission inspection stops short.
		path := filepath.Join(t.TempDir(), strings.Repeat("x", 255-len("-wal")))
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Skipf("cannot create a file with a %d-byte name here: %v", len(filepath.Base(path)), err)
		}
		if _, err := resolveStore(context.Background(), storeFlags{store: path}); err == nil {
			t.Error("resolveStore succeeded, want the incomplete permission inspection to stop it")
		}
	})
}

// TestSnapshotWarnsWithoutClaimingACopyItDidNotTake covers a loose source the
// snapshot cannot open: the permission finding is still worth reporting, but
// nothing has shown the file to be a docket, and no copy was taken.
func TestSnapshotWarnsWithoutClaimingACopyItDidNotTake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	isolate(t)
	source := filepath.Join(t.TempDir(), "source.db")
	seedStore(t, source)
	// Loose for group and others, and unreadable by the owner, so the header
	// cannot be read and the open fails for a reason other than its content.
	if err := os.Chmod(source, 0o044); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(source, 0o600); err != nil {
			t.Errorf("restore mode: %v", err)
		}
	})
	logged := captureLog(t)

	err := runSnapshot(context.Background(), []string{"--store", source, filepath.Join(t.TempDir(), "backup.db")})
	if err == nil {
		t.Fatal("snapshot of an unreadable source succeeded")
	}
	log := logged.String()
	if !strings.Contains(log, "reachable by more than its owner") {
		t.Errorf("the permission finding was not reported; the log read:\n%s", log)
	}
	// Nor does it say the file may not be a docket: a docket with a newer
	// schema fails to open after being recognized as one, and the open's own
	// error, returned beside this, says which failure it was.
	for _, claim := range []string{"this copy is", "may have been modified", "whether it holds a docket"} {
		if strings.Contains(log, claim) {
			t.Errorf("the log says %q of a source that was never opened:\n%s", claim, log)
		}
	}
}
