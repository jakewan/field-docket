package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// reportedPaths runs the permission check on path and returns the paths it named,
// sorted, failing the spec on an error.
func reportedPaths(t *testing.T, path string) ([]string, []PermissionIssue) {
	t.Helper()
	issues, err := checkPermissions(path)
	if err != nil {
		t.Fatalf("check permissions on %s: %v", path, err)
	}
	got := make([]string, 0, len(issues))
	for _, issue := range issues {
		got = append(got, issue.Path)
	}
	slices.Sort(got)
	return got, issues
}

// TestOpeningThroughALinkKeepsTheSidecarsBesideItsTarget is the premise the
// permission check rests on for a store reached through a symbolic link:
// SQLite resolves the link before naming its sidecars, so the files holding
// the docket's latest writes sit beside the file the link leads to, and none
// beside the link. It holds without any change to the check; if it ever
// stopped holding, the check would be inspecting the wrong files again.
func TestOpeningThroughALinkKeepsTheSidecarsBesideItsTarget(t *testing.T) {
	requirePOSIXModes(t)

	dir := realTempDir(t)
	target := filepath.Join(dir, "field-docket.db")
	link := filepath.Join(dir, "linked.db")
	closedStoreAt(t, target)
	symlink(t, target, link)

	st, err := Open(context.Background(), link)
	if err != nil {
		t.Fatalf("open through link: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	if _, aerr := st.Append(context.Background(), sample("premise")); aerr != nil {
		t.Fatalf("append: %v", aerr)
	}

	for _, suffix := range []string{"-wal", "-shm"} {
		if _, serr := os.Lstat(target + suffix); serr != nil {
			t.Errorf("no %s beside the link's target: %v", suffix, serr)
		}
		if _, serr := os.Lstat(link + suffix); !errors.Is(serr, os.ErrNotExist) {
			t.Errorf("found %s beside the link itself (%v); SQLite was expected to name it from the target", suffix, serr)
		}
	}
}

// TestInspectPermissionsInspectsTheFilesALinkedStorePathLeadsTo covers a store
// path that is a symbolic link to the database. The files that hold the
// docket are the ones beside the target, so those are what is judged, and the
// findings name them, since they are the files the operator has to repair.
func TestInspectPermissionsInspectsTheFilesALinkedStorePathLeadsTo(t *testing.T) {
	requirePOSIXModes(t)

	cases := []struct {
		name string
		// heldOpen selects a store another session holds, so its -wal and
		// -shm exist, over one sitting closed on disk.
		heldOpen bool
		// loosen alters the files beside target and returns the paths that
		// should then be reported.
		loosen func(t *testing.T, target string) []string
	}{
		{
			name: "loose database",
			loosen: func(t *testing.T, target string) []string {
				chmod(t, target, 0o644)
				return []string{target}
			},
		},
		{
			name:     "loose -wal beside the target",
			heldOpen: true,
			loosen: func(t *testing.T, target string) []string {
				chmod(t, target+"-wal", 0o644)
				return []string{target + "-wal"}
			},
		},
		{
			name:     "loose -shm beside the target",
			heldOpen: true,
			loosen: func(t *testing.T, target string) []string {
				chmod(t, target+"-shm", 0o644)
				return []string{target + "-shm"}
			},
		},
		{
			name: "-journal left beside the target by an out-of-band session",
			loosen: func(t *testing.T, target string) []string {
				if err := os.WriteFile(target+"-journal", []byte("page images"), 0o644); err != nil {
					t.Fatalf("write journal: %v", err)
				}
				return []string{target + "-journal"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			target := filepath.Join(dir, "field-docket.db")
			if tc.heldOpen {
				openStoreAt(t, target)
			} else {
				closedStoreAt(t, target)
			}
			link := filepath.Join(dir, "linked.db")
			symlink(t, target, link)

			want := tc.loosen(t, target)
			slices.Sort(want)

			if got, _ := reportedPaths(t, link); !slices.Equal(got, want) {
				t.Errorf("reported %v, want %v", got, want)
			}
		})
	}

	t.Run("sidecar beside the target replaced by a link", func(t *testing.T) {
		dir := realTempDir(t)
		target := filepath.Join(dir, "field-docket.db")
		closedStoreAt(t, target)
		link := filepath.Join(dir, "linked.db")
		symlink(t, target, link)

		elsewhere := filepath.Join(dir, "elsewhere")
		if err := os.WriteFile(elsewhere, nil, 0o600); err != nil {
			t.Fatalf("write link target: %v", err)
		}
		symlink(t, elsewhere, target+"-wal")

		_, issues := reportedPaths(t, link)
		if len(issues) != 1 || issues[0].Path != target+"-wal" || !issues[0].Symlink {
			t.Fatalf("reported %v, want the target's -wal as a symbolic link", issues)
		}
	})
}

// TestInspectPermissionsIgnoresFilesBesideALinkedStorePath is the accept-case to
// the spec above. SQLite never opens a sidecar beside the link, so a loose
// file there says nothing about the docket's own files, and refusing on it
// would refuse a store whose files are sound.
func TestInspectPermissionsIgnoresFilesBesideALinkedStorePath(t *testing.T) {
	requirePOSIXModes(t)

	dir := realTempDir(t)
	target := filepath.Join(dir, "field-docket.db")
	closedStoreAt(t, target)
	link := filepath.Join(dir, "linked.db")
	symlink(t, target, link)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.WriteFile(link+suffix, []byte("stray"), 0o644); err != nil {
			t.Fatalf("write stray %s: %v", suffix, err)
		}
	}

	if got, _ := reportedPaths(t, link); len(got) != 0 {
		t.Errorf("reported %v, files SQLite never opens for this store", got)
	}
}

// TestInspectPermissionsResolvesLinksAnywhereInTheStorePath covers links in a
// directory component, including a ".." after one, which the kernel resolves
// from wherever the link points rather than lexically. Every component exists
// here, which is the case in which the check and SQLite resolve alike; the
// findings name the resolved files.
func TestInspectPermissionsResolvesLinksAnywhereInTheStorePath(t *testing.T) {
	requirePOSIXModes(t)

	cases := []struct {
		name string
		// spell returns the store path to check, given the directory holding
		// the real store and a link "linked" to its "real" subdirectory.
		spell func(dir string) string
	}{
		{
			name:  "link in a directory component",
			spell: func(dir string) string { return filepath.Join(dir, "linked", "field-docket.db") },
		},
		{
			// dir/linked/.. is dir/parent, not dir: ".." is taken from where
			// the link leads, so a lexical reading names a path with nothing
			// at it.
			name: "parent of a linked directory",
			spell: func(dir string) string {
				return dir + "/linked/../real/field-docket.db"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := realTempDir(t)
			parent := filepath.Join(dir, "parent")
			real := filepath.Join(parent, "real")
			if err := os.MkdirAll(real, 0o700); err != nil {
				t.Fatalf("create directories: %v", err)
			}
			symlink(t, real, filepath.Join(dir, "linked"))
			target := filepath.Join(real, "field-docket.db")
			closedStoreAt(t, target)
			if err := os.WriteFile(target+"-journal", []byte("page images"), 0o644); err != nil {
				t.Fatalf("write journal: %v", err)
			}

			want := []string{target + "-journal"}
			if got, _ := reportedPaths(t, tc.spell(dir)); !slices.Equal(got, want) {
				t.Errorf("reported %v, want %v", got, want)
			}
		})
	}
}

// TestInspectPermissionsNamesFilesAbsolutelyForARelativeStorePath covers a store
// path given relative to the working directory, as a config or --store may.
// The findings are read by an operator elsewhere, so they name files by
// absolute path; and a relative name with nothing at it is a store not yet
// made, not an error.
func TestInspectPermissionsNamesFilesAbsolutelyForARelativeStorePath(t *testing.T) {
	requirePOSIXModes(t)

	t.Run("nothing at the path yet", func(t *testing.T) {
		t.Chdir(realTempDir(t))
		got, _ := reportedPaths(t, "field-docket.db")
		if len(got) != 0 {
			t.Errorf("reported %v before the store exists", got)
		}
	})

	t.Run("loose file beside a store", func(t *testing.T) {
		dir := realTempDir(t)
		closedStoreAt(t, filepath.Join(dir, "field-docket.db"))
		if err := os.WriteFile(filepath.Join(dir, "field-docket.db-journal"), []byte("page images"), 0o644); err != nil {
			t.Fatalf("write journal: %v", err)
		}
		t.Chdir(dir)

		want := []string{filepath.Join(dir, "field-docket.db-journal")}
		if got, _ := reportedPaths(t, "field-docket.db"); !slices.Equal(got, want) {
			t.Errorf("reported %v, want %v", got, want)
		}
	})
}

// TestInspectPermissionsPassesALinkLeadingNowhere is an accept-case: a link with
// nothing at its end has no files to judge. The store resolution refuses such
// a path on its own account before anything opens it, so failing here as well
// would add nothing but a second account of the same fault.
func TestInspectPermissionsPassesALinkLeadingNowhere(t *testing.T) {
	requirePOSIXModes(t)

	dir := realTempDir(t)
	link := filepath.Join(dir, "field-docket.db")
	symlink(t, filepath.Join(dir, "nowhere.db"), link)

	issues, err := checkPermissions(link)
	if err != nil {
		t.Fatalf("check permissions: %v", err)
	}
	if len(issues) != 0 {
		t.Errorf("reported %v for a link leading nowhere", issues)
	}
}

// TestUnsafeStoreErrorSaysWhereALinkedStorePathLeads covers the sentence
// bridging the store path an operator gave to the file its issues are beside.
// It appears whatever the header showed, since every branch names those
// files, and only where the two differ: a spelling that names the same file
// with no link, or a path that could not be resolved, reads as it always has.
func TestUnsafeStoreErrorSaysWhereALinkedStorePathLeads(t *testing.T) {
	const real = "/state/real/field-docket.db"
	headers := []HeaderKind{HeaderMarked, HeaderEmpty, HeaderAbsent, HeaderUnmarked, HeaderUnknown}

	cases := []struct {
		name     string
		path     string
		resolved string
		want     bool
	}{
		{name: "a link to another file", path: "/state/field-docket.db", resolved: real, want: true},
		{name: "the same file spelled uncleanly", path: "/state/real/./field-docket.db", resolved: real, want: false},
		// "..", unlike ".", is taken from wherever a link before it leads, so
		// a spelling that cleans to the resolved file can still reach other
		// sidecars: the kernel resolves "alias/../field-docket.db-wal" from
		// alias's target, not from /state/real.
		{name: "a parent of a link, cleaning to the file", path: "/state/real/alias/../field-docket.db", resolved: real, want: true},
		{name: "the file itself", path: real, resolved: real, want: false},
		{name: "a path that could not be resolved", path: "/state/field-docket.db", resolved: "", want: false},
	}

	for _, tc := range cases {
		for _, header := range headers {
			t.Run(tc.name+"/"+header.String(), func(t *testing.T) {
				msg := UnsafeStoreError(UnsafeStore{
					Path:       tc.path,
					Resolved:   tc.resolved,
					Header:     header,
					HeaderErr:  errors.New("unreadable"),
					PathAdvice: "check the store path",
					Issues:     []PermissionIssue{{Path: real + "-wal", Mode: 0o644}},
				}).Error()

				bridge := "The store path leads to " + real + " and these are its files."
				if got := strings.Contains(msg, bridge); got != tc.want {
					t.Errorf("bridge present = %v, want %v; it read:\n%s", got, tc.want, msg)
				}
			})
		}
	}
}

// TestUnsafeStoreErrorSaysASnapshotWaitsOnALinkedSidecar covers the snapshot
// advice where a sidecar has been replaced by a symbolic link. SQLite cannot
// be relied on to open the docket then, so offering the snapshot as working
// would send the operator to a command that fails with no reason they can act
// on.
func TestUnsafeStoreErrorSaysASnapshotWaitsOnALinkedSidecar(t *testing.T) {
	const path = "/state/field-docket.db"
	cases := []struct {
		name   string
		issues []PermissionIssue
		blocks bool
	}{
		{name: "linked -wal", issues: []PermissionIssue{{Path: path + "-wal", Symlink: true}}, blocks: true},
		{name: "linked -shm", issues: []PermissionIssue{{Path: path + "-shm", Symlink: true}}, blocks: true},
		{name: "linked -journal", issues: []PermissionIssue{{Path: path + "-journal", Symlink: true}}, blocks: true},
		{name: "loose -wal", issues: []PermissionIssue{{Path: path + "-wal", Mode: 0o644}}, blocks: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := UnsafeStoreError(UnsafeStore{Path: path, Header: HeaderMarked, Issues: tc.issues}).Error()
			if got := strings.Contains(msg, "also works"); got == tc.blocks {
				t.Errorf("offers the snapshot as working = %v with %v; it read:\n%s", got, tc.issues, msg)
			}
			for _, absolute := range []string{"will work until", "will not work", "will not serve"} {
				if strings.Contains(msg, absolute) {
					t.Errorf("says a remedy %q, which an empty linked -journal leaves working:\n%s", absolute, msg)
				}
			}
			if got := strings.Contains(msg, "cannot be relied on to open"); got != tc.blocks {
				t.Errorf("says the snapshot waits on the link = %v, want %v; it read:\n%s", got, tc.blocks, msg)
			}
		})
	}

	// Where no docket is at the path yet, the exemption is the only remedy
	// offered, and serving still goes through SQLite's open.
	for _, header := range []HeaderKind{HeaderEmpty, HeaderAbsent} {
		t.Run("exemption where "+header.String(), func(t *testing.T) {
			issues := []PermissionIssue{{Path: path + "-shm", Symlink: true}}
			msg := UnsafeStoreError(UnsafeStore{Path: path, Header: header, Issues: issues}).Error()
			if !strings.Contains(msg, "cannot be relied on to open") {
				t.Errorf("offers the exemption as working with a linked -shm; it read:\n%s", msg)
			}
			if strings.Contains(msg, "will not serve") {
				t.Errorf("says the exemption will not serve it, which an empty linked -journal leaves working:\n%s", msg)
			}
		})
	}
}

// TestInspectPermissionsNamesTheDatabaseItInspected covers the database the
// permission scan reports alongside its findings: the file the store path led
// to when the scan ran, so a refusal saying where the path leads names the
// same file its findings are beside, even if the link is pointed elsewhere
// afterwards.
func TestInspectPermissionsNamesTheDatabaseItInspected(t *testing.T) {
	requirePOSIXModes(t)

	dir := realTempDir(t)
	target := filepath.Join(dir, "field-docket.db")
	closedStoreAt(t, target)
	chmod(t, target, 0o644)
	link := filepath.Join(dir, "linked.db")
	symlink(t, target, link)

	database, issues, err := InspectPermissions(link)
	if err != nil {
		t.Fatalf("inspect permissions: %v", err)
	}
	if database != target {
		t.Errorf("database = %q, want the link's target %q", database, target)
	}
	if len(issues) != 1 || issues[0].Path != target {
		t.Errorf("issues = %v, want the target's loose mode", issues)
	}

	t.Run("a link leading nowhere", func(t *testing.T) {
		nowhere := filepath.Join(dir, "nowhere.db")
		symlink(t, filepath.Join(dir, "missing.db"), nowhere)
		database, issues, err := InspectPermissions(nowhere)
		if err != nil || len(issues) != 0 || database != "" {
			t.Errorf("got (%q, %v, %v), want no database, no findings and no error", database, issues, err)
		}
	})
}
