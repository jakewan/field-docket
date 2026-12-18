package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestUnsafeStoreErrorTellsTheOperatorWhatToDo covers the message an operator
// reads in a tool result with no other context around it.
//
// The half that is easy to lose is the middle one. Being handed a mode and a
// chmod invites reading the whole thing as a question of who may read the file;
// what actually stops the tools is that the record may have been written to, and
// an operator who misses that repairs the permissions and carries on trusting a
// corpus they had reason to doubt.
func TestUnsafeStoreErrorTellsTheOperatorWhatToDo(t *testing.T) {
	path := "/state/field-docket/field-docket.db"
	err := UnsafeStoreError(UnsafeStore{Path: path, Header: HeaderMarked, Issues: []PermissionIssue{
		{Path: path, Mode: 0o644},
		{Path: path + "-wal", Mode: 0o640},
	}})

	for _, want := range []struct{ fragment, why string }{
		{path, "names the offending database"},
		{path + "-wal", "names the offending sidecar"},
		{"0644", "reports the mode found"},
		{"0640", "reports each mode found, not just the first"},
		{"chmod 0600 " + path + " " + path + "-wal", "repairs every file in one command"},
		{"modified", "says the record itself may have been altered, not merely read"},
		{"copy the database", "offers a way to copy the docket without opening it"},
		// The snapshot is offered by store path, because the store a server
		// refused may have been chosen by --store, and a snapshot run without it
		// would copy whatever its own config or the default names instead.
		{"field-docket snapshot --store " + path + " <destination>", "snapshots this docket, however it was chosen"},
		{"allow_unsafe_permissions", "names the way to proceed deliberately"},
	} {
		if !strings.Contains(err.Error(), want.fragment) {
			t.Errorf("message %s; it read:\n%s", want.why, err)
		}
	}
}

// TestUnsafeStoreErrorRendersOneRunnableRepair covers the message as a shell
// user meets it: as something to select and paste.
//
// The operator reading this is mid-incident and acting on a single string, so a
// remedy that looks runnable and is not costs them more than no remedy at all —
// they run it, part of it fails, they restart, and the docket refuses again on a
// file they believe they just repaired. One command, one sentence, and no
// punctuation touching a path.
func TestUnsafeStoreErrorRendersOneRunnableRepair(t *testing.T) {
	path := "/state/field-docket/field-docket.db"
	issues := []PermissionIssue{
		{Path: path, Mode: 0o644},
		{Path: path + "-wal", Mode: 0o644},
		{Path: path + "-shm", Mode: 0o640},
	}
	msg := UnsafeStoreError(UnsafeStore{Path: path, Header: HeaderMarked, Issues: issues}).Error()

	if n := strings.Count(msg, "chmod"); n != 1 {
		t.Errorf("message names chmod %d times, want one command covering every file:\n%s", n, msg)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if !strings.Contains(msg, p) {
			t.Errorf("message omits %s:\n%s", p, msg)
		}
		if strings.Contains(msg, p+".") {
			t.Errorf("a sentence-ending period abuts %s, so a pasted path is wrong:\n%s", p, msg)
		}
	}
}

// TestUnsafeStoreErrorDoesNotSuggestChmodOnASymlink guards a remedy that would
// be wrong rather than merely unhelpful: chmod follows the link, so obeying it
// would change the mode of whatever the link points at — a file the operator may
// not have intended to touch — while leaving the sidecar still redirected.
func TestUnsafeStoreErrorDoesNotSuggestChmodOnASymlink(t *testing.T) {
	path := "/state/field-docket/field-docket.db"
	link := path + "-wal"
	msg := UnsafeStoreError(UnsafeStore{Path: path, Header: HeaderMarked, Issues: []PermissionIssue{
		{Path: path, Mode: 0o644}, {Path: link, Symlink: true},
	}}).Error()

	// Asserted against the repair command rather than the whole message: the
	// prose does mention chmod, to explain why it is the wrong tool here.
	for line := range strings.SplitSeq(msg, "\n") {
		if !strings.Contains(line, "chmod ") {
			continue
		}
		if strings.Contains(line, link) {
			t.Errorf("the repair command chmods a symbolic link, which would change "+
				"whatever it points at; the line read:\n%s", line)
		}
	}
	if !strings.Contains(msg, "symbolic link") {
		t.Errorf("message does not say the sidecar is a symbolic link; it read:\n%s", msg)
	}
}

func TestInspectPermissionsReportsLooseStoreFiles(t *testing.T) {
	requirePOSIXModes(t)

	cases := []struct {
		name string
		// heldOpen selects the fixture: a store another session is holding, so
		// its sidecars exist, versus one sitting closed on disk.
		heldOpen bool
		// loosen mutates the store on disk and returns the paths that should
		// then be reported.
		loosen func(t *testing.T, path string) []string
	}{
		{
			name: "world-readable database",
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path, 0o644)
				return []string{path}
			},
		},
		{
			name: "group-readable database",
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path, 0o640)
				return []string{path}
			},
		},
		{
			name: "world-writable database",
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path, 0o666)
				return []string{path}
			},
		},
		{
			name:     "loose write-ahead log beside a sound database",
			heldOpen: true,
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path+"-wal", 0o644)
				return []string{path + "-wal"}
			},
		},
		{
			name:     "loose shared-memory file beside a sound database",
			heldOpen: true,
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path+"-shm", 0o644)
				return []string{path + "-shm"}
			},
		},
		{
			// This server runs in WAL mode and never writes a rollback journal.
			// The point is that something else did: an out-of-band sqlite3
			// session in the default journal mode leaves one behind, holding
			// page images of the store's contents, and that is exactly the
			// premise the check exists on.
			name: "rollback journal left by an out-of-band session",
			loosen: func(t *testing.T, path string) []string {
				if err := os.WriteFile(path+"-journal", []byte("page images"), 0o644); err != nil {
					t.Fatalf("write journal: %v", err)
				}
				return []string{path + "-journal"}
			},
		},
		{
			name:     "every file loose at once",
			heldOpen: true,
			loosen: func(t *testing.T, path string) []string {
				chmod(t, path, 0o644)
				chmod(t, path+"-wal", 0o644)
				chmod(t, path+"-shm", 0o644)
				return []string{path, path + "-wal", path + "-shm"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(realTempDir(t), "field-docket.db")
			if tc.heldOpen {
				openStoreAt(t, path)
			} else {
				closedStoreAt(t, path)
			}

			want := tc.loosen(t, path)

			issues, err := checkPermissions(path)
			if err != nil {
				t.Fatalf("check permissions: %v", err)
			}

			got := make([]string, 0, len(issues))
			for _, issue := range issues {
				got = append(got, issue.Path)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("reported %v, want %v", got, want)
			}
		})
	}
}

// TestInspectPermissionsReportsASymlinkedSidecar covers the case os.Stat cannot
// see: a sidecar replaced by a link reports the *target's* mode, so a link
// pointing at a 0600 file passes while the real -wal contents sit wherever the
// link leads. SQLite treats this as hostile too — it opens -shm with O_NOFOLLOW.
func TestInspectPermissionsReportsASymlinkedSidecar(t *testing.T) {
	requirePOSIXModes(t)

	dir := realTempDir(t)
	path := filepath.Join(dir, "field-docket.db")
	closedStoreAt(t, path)

	// The link target is 0600, so following it — which os.Stat would do —
	// clears the check while the -wal contents live wherever the link leads.
	elsewhere := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(elsewhere, nil, 0o600); err != nil {
		t.Fatalf("write link target: %v", err)
	}
	if err := os.Symlink(elsewhere, path+"-wal"); err != nil {
		t.Fatalf("symlink sidecar: %v", err)
	}

	issues, err := checkPermissions(path)
	if err != nil {
		t.Fatalf("check permissions: %v", err)
	}
	if len(issues) != 1 || issues[0].Path != path+"-wal" {
		t.Fatalf("reported %v, want the symlinked -wal", issues)
	}
	if !issues[0].Symlink {
		t.Error("issue does not record that the sidecar is a symlink")
	}
}

// TestInspectPermissionsAcceptsASoundStore is the accept-case, and it is load
// bearing in the opposite direction from the refusal table above: it exists so
// that a later tightening of the bar — ownership, the ancestor chain, the
// directory — cannot start refusing stores that must keep working without
// turning a test red first.
func TestInspectPermissionsAcceptsASoundStore(t *testing.T) {
	requirePOSIXModes(t)

	t.Run("store the server created itself", func(t *testing.T) {
		path := filepath.Join(realTempDir(t), "field-docket.db")
		closedStoreAt(t, path)

		issues, err := checkPermissions(path)
		if err != nil {
			t.Fatalf("check permissions: %v", err)
		}
		if len(issues) != 0 {
			t.Errorf("reported %v on a store it created at 0600", issues)
		}
	})

	t.Run("no store on disk yet", func(t *testing.T) {
		path := filepath.Join(realTempDir(t), "field-docket.db")

		issues, err := checkPermissions(path)
		if err != nil {
			t.Fatalf("check permissions on an absent store: %v", err)
		}
		if len(issues) != 0 {
			t.Errorf("reported %v before the store exists", issues)
		}
	})

	t.Run("loose directory holding a sound database", func(t *testing.T) {
		// The operator may site the store anywhere, including a directory they
		// did not create for it — a 0755 home directory is the ordinary case.
		// The file's own mode is the boundary, so this must pass.
		dir := filepath.Join(realTempDir(t), "sited")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("create directory: %v", err)
		}
		path := filepath.Join(dir, "field-docket.db")
		closedStoreAt(t, path)
		chmod(t, dir, 0o755)

		issues, err := checkPermissions(path)
		if err != nil {
			t.Fatalf("check permissions: %v", err)
		}
		if len(issues) != 0 {
			t.Errorf("reported %v for a directory the operator chose", issues)
		}
	})
}

// checkPermissions is InspectPermissions for a spec that asserts only on the
// findings.
func checkPermissions(path string) ([]PermissionIssue, error) {
	_, issues, err := InspectPermissions(path)
	return issues, err
}

// TestUnsafeStoreErrorPrintsTheDatabaseTheStorePathLeadsTo covers which path
// the refusal offers as the exemption entry for a store path that leads
// elsewhere through a link. The database it leads to is the docket the
// operator was shown, and an entry naming it stays with that docket if the
// link is later pointed elsewhere, so it is offered wherever the config can
// hold it. Where it cannot, the store path is offered instead, which the
// config can hold and which still names this docket today; where neither can
// be held, no entry is offered.
func TestUnsafeStoreErrorPrintsTheDatabaseTheStorePathLeadsTo(t *testing.T) {
	for _, tc := range []struct {
		name, path, resolved string
		want                 string // the entry printed, or "" for none
	}{
		{name: "both listable", path: "/srv/link.db", resolved: "/srv/real/docket.db", want: "/srv/real/docket.db"},
		{name: "the database not listable", path: "/srv/link.db", resolved: "/srv/real\xff/docket.db", want: "/srv/link.db"},
		{name: "the store path not listable", path: "/srv/link\xff.db", resolved: "/srv/real/docket.db", want: "/srv/real/docket.db"},
		{name: "neither listable", path: "/srv/link\xff.db", resolved: "/srv/real\xff/docket.db", want: ""},
		// The config trims each entry, so a name ending in white space would
		// read back as another file.
		{name: "the database ending in a space", path: "/srv/link.db", resolved: "/srv/real/docket.db ", want: "/srv/link.db"},
		{name: "the database ending in a no-break space", path: "/srv/link.db", resolved: "/srv/real/docket.db ", want: "/srv/link.db"},
	} {
		for _, header := range []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent} {
			t.Run(fmt.Sprintf("%s, header %v", tc.name, header), func(t *testing.T) {
				msg := UnsafeStoreError(UnsafeStore{Path: tc.path, Resolved: tc.resolved, Header: header,
					Issues: []PermissionIssue{{Path: tc.resolved, Mode: 0o644}}}).Error()
				_, after, found := strings.Cut(msg, "list ")
				entry, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
				if tc.want == "" {
					if found && ok {
						t.Errorf("offers the entry %q, which the config cannot hold:\n%s", entry, msg)
					}
					return
				}
				if !found || !ok {
					t.Fatalf("offers no entry, want %q:\n%s", tc.want, msg)
				}
				if entry != tc.want {
					t.Errorf("offers the entry %q, want %q:\n%s", entry, tc.want, msg)
				}
			})
		}
	}
}

// TestUnsafeStoreErrorPrintsNoEntryItCannotWrite covers a store path that is
// not valid UTF-8, which a POSIX file name may be and a YAML config cannot
// hold. Any entry printed for it would read back as another path, with U+FFFD
// or another character where the invalid byte was, which may name a different
// store, so the message offers no entry and says why. A path that genuinely
// contains U+FFFD is offered one like any other.
func TestUnsafeStoreErrorPrintsNoEntryItCannotWrite(t *testing.T) {
	const offered = "under allow_unsafe_permissions in the config file"
	for _, path := range []string{"/srv/docket\xff/field-docket.db", "/srv/docket\xff\t/field-docket.db"} {
		for _, header := range []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent, HeaderUnmarked, HeaderUnknown} {
			for _, issue := range []PermissionIssue{{Path: path, Mode: 0o644}, {Path: path + "-wal", Symlink: true}} {
				msg := UnsafeStoreError(UnsafeStore{Path: path, Header: header, Issues: []PermissionIssue{issue}}).Error()
				if strings.Contains(msg, offered) || strings.Contains(msg, "nor listing") || strings.Contains(msg, "so listing") {
					t.Errorf("%q, header %v, %v: offers an entry YAML cannot hold:\n%s", path, header, issue, msg)
				}
				if !strings.Contains(msg, "not valid UTF-8") {
					t.Errorf("%q, header %v, %v: does not say why no entry is offered:\n%s", path, header, issue, msg)
				}
			}
		}
	}

	replaced := "/srv/docket\uFFFD/field-docket.db"
	for _, header := range []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent, HeaderUnmarked, HeaderUnknown} {
		msg := UnsafeStoreError(UnsafeStore{Path: replaced, Header: header, Issues: []PermissionIssue{
			{Path: replaced, Mode: 0o644},
		}}).Error()
		if !strings.Contains(msg, offered) || strings.Contains(msg, "not valid UTF-8") {
			t.Errorf("header %v: a path holding U+FFFD itself gets no entry:\n%s", header, msg)
		}
	}
}

// TestUnsafeStoreErrorPrintsNoCommandItCannotCarry covers a refusal naming a
// file whose name is not valid UTF-8. The refusal reaches the operator as
// JSON text, which carries such a byte as U+FFFD, so a pasted chmod or
// snapshot command would act on another name, which may be another file. The
// commands keep their shape with a placeholder for the path they cannot
// carry, and say why. That holds where the store path itself is valid and
// only the file a link leads to is not.
func TestUnsafeStoreErrorPrintsNoCommandItCannotCarry(t *testing.T) {
	const bad = "/srv/docket\xff/field-docket.db"
	for _, tc := range []struct {
		name, path, resolved string
		// carried is a loose file whose name arrives intact, which still gets
		// a chmod to paste.
		carried string
	}{
		{name: "the store path", path: bad},
		{name: "the file a valid link leads to", path: "/srv/linked.db", resolved: bad},
		{name: "beside an intact loose file", path: bad, carried: "/srv/intact.db-wal"},
	} {
		for _, header := range []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent, HeaderUnmarked, HeaderUnknown} {
			t.Run(tc.name+"/"+header.String(), func(t *testing.T) {
				issues := []PermissionIssue{{Path: bad, Mode: 0o644}}
				if tc.carried != "" {
					issues = append(issues, PermissionIssue{Path: tc.carried, Mode: 0o644})
				}
				msg := UnsafeStoreError(UnsafeStore{Path: tc.path, Resolved: tc.resolved, Header: header, Issues: issues}).Error()
				var chmods []string
				for _, line := range strings.Split(msg, "\n") {
					if strings.Contains(line, "chmod 0600") && strings.Contains(line, "\xff") {
						t.Errorf("prints a chmod JSON cannot carry: %q", line)
					}
					if strings.HasPrefix(line, "    chmod") {
						chmods = append(chmods, line)
					}
				}
				// A command line holds only what a shell can run: a
				// placeholder there would be read as a redirection.
				for _, line := range chmods {
					if strings.ContainsAny(line, "<>") {
						t.Errorf("prints a command that cannot run: %q", line)
					}
				}
				if tc.carried != "" && !slices.Contains(chmods, "    chmod 0600 "+tc.carried) {
					t.Errorf("withholds the chmod for the intact file %s; command lines: %q", tc.carried, chmods)
				}
				if strings.Contains(msg, "--store "+shellQuote(bad)) {
					t.Errorf("prints a snapshot command JSON cannot carry:\n%s", msg)
				}
				// Nor one with a placeholder for it, which a shell reads as
				// a redirection, and which the operator cannot type.
				if strings.Contains(msg, "--store <") {
					t.Errorf("prints a snapshot command with a placeholder for the store path:\n%s", msg)
				}
				if strings.Contains(msg, "copy "+bad) {
					t.Errorf("names a file to copy by a name JSON cannot carry:\n%s", msg)
				}
				if !strings.Contains(msg, "not valid UTF-8") {
					t.Errorf("does not say why the path is left out:\n%s", msg)
				}
			})
		}
	}
}

// TestUnsafeStoreErrorShowsEveryCharacterOfTheEntry covers an exemption entry
// for a store path holding a character that does not show on screen: a
// zero-width space, a byte-order mark, a bidirectional override, a
// non-breaking space. Printed as is, the entry looks like a path without it,
// which the operator may then type instead; a bidirectional override can also
// reorder how the line reads. Each is printed as an escape the config reads
// back as the same character.
func TestUnsafeStoreErrorShowsEveryCharacterOfTheEntry(t *testing.T) {
	for _, name := range []string{"zero\u200bwidth", "bom\ufeff", "rtl\u202eoverride", "nb\u00a0sp", "soft\u00adhyphen", "line\u2028sep", "non\ufffechar"} {
		t.Run(name, func(t *testing.T) {
			path := "/srv/" + name + "/field-docket.db"
			msg := UnsafeStoreError(UnsafeStore{Path: path, Header: HeaderMarked, Issues: []PermissionIssue{
				{Path: path, Mode: 0o644},
			}}).Error()
			_, after, found := strings.Cut(msg, "list ")
			entry, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
			if !found || !ok {
				t.Fatalf("no exemption entry in the refusal:\n%s", msg)
			}
			if i := strings.IndexFunc(entry, func(r rune) bool { return !strconv.IsPrint(r) }); i >= 0 {
				t.Errorf("the entry %q holds a character that does not show, at byte %d", entry, i)
			}
		})
	}
}

// TestUnsafeStoreErrorNamesEveryFileUnambiguouslyThroughJSON covers a refusal
// naming a file whose name is not valid UTF-8, reached through a store path
// that is. The refusal reaches the caller as JSON text, which carries such a
// byte as U+FFFD, so a name printed as it is would arrive as another name,
// perhaps another file's — in the list of findings, in where the path leads,
// and in the instruction to replace a link. Each such name is shown escaped,
// and said to be.
func TestUnsafeStoreErrorNamesEveryFileUnambiguouslyThroughJSON(t *testing.T) {
	const db = "/srv/docket\xff/field-docket.db"
	for _, tc := range []struct {
		name  string
		issue PermissionIssue
	}{
		{name: "a linked -shm", issue: PermissionIssue{Path: db + "-shm", Symlink: true}},
		{name: "a loose -wal", issue: PermissionIssue{Path: db + "-wal", Mode: 0o644}},
	} {
		for _, header := range []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent, HeaderUnmarked, HeaderUnknown} {
			t.Run(tc.name+"/"+header.String(), func(t *testing.T) {
				msg := UnsafeStoreError(UnsafeStore{Path: "/srv/alias.db", Resolved: db, Header: header,
					Issues: []PermissionIssue{tc.issue}}).Error()
				wire, err := json.Marshal(msg)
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
				if !strings.Contains(got, strconv.Quote(tc.issue.Path)) {
					t.Errorf("does not show %s escaped:\n%s", strconv.Quote(tc.issue.Path), got)
				}
			})
		}
	}
}
