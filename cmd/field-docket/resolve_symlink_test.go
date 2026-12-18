package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/jakewan/field-docket/internal/store"
)

// resolvedTempDir is t.TempDir with its links resolved, so a spec can compare
// against the paths the permission check reports where the temporary
// directory is itself reached through a link.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

// loosenedLinkedStore sets up a store another session holds open at a target,
// reached through a link at the store path, with the target's -wal readable
// by others. It returns the link and the target.
func loosenedLinkedStore(t *testing.T) (link, target string) {
	t.Helper()
	dir := resolvedTempDir(t)
	target = filepath.Join(dir, "real.db")
	holdStoreOpen(t, target)
	if err := os.Chmod(target+"-wal", 0o644); err != nil {
		t.Fatalf("chmod -wal: %v", err)
	}
	link = filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	return link, target
}

// TestResolveStoreRefusesALinkedStoreByTheFilesItLeadsTo covers the refusal an
// operator reads for a store path that is a symbolic link. The repair has to
// land on the files SQLite uses, beside the target; the snapshot takes the
// store path as the operator gave it, since a snapshot run without --store
// would copy whichever store the config names; the exemption names the
// target, the docket the operator was shown; and the message says where that
// path leads, so the operator can tell why the files it names are not the
// ones they typed.
func TestResolveStoreRefusesALinkedStoreByTheFilesItLeadsTo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	link, target := loosenedLinkedStore(t)

	resolved, err := resolveStore(context.Background(), storeFlags{store: link})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if resolved.unusable == nil {
		t.Fatal("served a store whose -wal is readable by others")
	}
	msg := resolved.unusable.Error()

	for _, want := range []struct{ fragment, why string }{
		{"chmod 0600 " + target + "-wal", "repairs the -wal SQLite uses, beside the target"},
		{"field-docket snapshot --store " + link + " <destination>", "snapshots by the store path as given"},
		{"list " + target + " under allow_unsafe_permissions", "names the docket the exemption is for, not the link"},
		{"The store path leads to " + target + " and", "says where the store path leads"},
		{"copy " + target + " and any -wal/-shm/-journal files", "names the files to copy, not the link"},
	} {
		if !strings.Contains(msg, want.fragment) {
			t.Errorf("refusal %s (want %q); it read:\n%s", want.why, want.fragment, msg)
		}
	}
	if strings.Contains(msg, link+"-wal") {
		t.Errorf("refusal names a -wal beside the link, which SQLite never opens:\n%s", msg)
	}
}

// TestResolveStoreSaysNothingOfWhereAnUnlinkedStorePathLeads guards the other
// side: for a store path that is the file itself, the refusal reads as it
// always has.
func TestResolveStoreSaysNothingOfWhereAnUnlinkedStorePathLeads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	path := filepath.Join(resolvedTempDir(t), "field-docket.db")
	seedStore(t, path)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod store: %v", err)
	}

	resolved, err := resolveStore(context.Background(), storeFlags{store: path})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if resolved.unusable == nil {
		t.Fatal("served a store readable by others")
	}
	msg := resolved.unusable.Error()
	if strings.Contains(msg, "leads to") {
		t.Errorf("refusal says where a store path leads that is no link:\n%s", msg)
	}
	if !strings.Contains(msg, "copy the database and any -wal/-shm/-journal files beside it") {
		t.Errorf("copy advice changed for an unlinked store:\n%s", msg)
	}
}

// TestResolveStoreExemptsALinkedStoreByThePathItsRefusalNames is the round
// trip the exemption exists for: an operator lists exactly the path the
// refusal tells them to, and the store is served. The refusal names resolved
// files elsewhere, so this is what keeps the escape hatch working for a store
// reached through a link.
func TestResolveStoreExemptsALinkedStoreByThePathItsRefusalNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	link, _ := loosenedLinkedStore(t)

	refused, err := resolveStore(context.Background(), storeFlags{store: link})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if refused.unusable == nil {
		t.Fatal("served a store whose -wal is readable by others")
	}
	msg := refused.unusable.Error()
	_, after, found := strings.Cut(msg, "list ")
	listed, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
	if !found || !ok {
		t.Fatalf("refusal names no path to list for the exemption:\n%s", msg)
	}

	configPath := writeConfigFor(t, link, "allow_unsafe_permissions:\n  - "+listed+"\n")
	exempted, err := resolveStore(context.Background(), storeFlags{config: configPath})
	if err != nil {
		t.Fatalf("resolve exempted store: %v", err)
	}
	if exempted.unusable != nil {
		t.Errorf("listing %q, the path the refusal named, did not exempt the store: %v", listed, exempted.unusable)
	}
}

// TestResolveStoreGivesOneAccountOfALinkLeadingNowhere covers a store path
// that is a link with nothing at its end. That is refused because its files
// cannot be inspected; the permission check has no files to judge there
// either, and saying so as well would repeat the same fault in other words.
func TestResolveStoreGivesOneAccountOfALinkLeadingNowhere(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(filepath.Join(dir, "nowhere.db"), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	resolved, err := resolveStore(context.Background(), storeFlags{store: link})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	refusal := resolved.refusal()
	if !errors.Is(refusal, store.ErrWALUnchecked) {
		t.Fatalf("refusal = %v, want the uncheckable-files refusal", refusal)
	}
	if strings.Contains(refusal.Error(), "could not all be checked") {
		t.Errorf("refusal repeats the fault as a permission-check failure:\n%s", refusal)
	}
}

// TestResolveStoreBridgesALinkInTheNoteOnAnotherRefusal covers the permission
// findings carried into a refusal that stands in place of the permission one,
// here a store path that is a link to a file that is no store. The findings
// name the file the link leads to, so the note says where that is.
func TestResolveStoreBridgesALinkInTheNoteOnAnotherRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	target := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(target, []byte("not a database, and long enough to have a header to read"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	resolved, err := resolveStore(context.Background(), storeFlags{store: link})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	refusal := resolved.refusal()
	if !errors.Is(refusal, store.ErrNotAStore) {
		t.Fatalf("refusal = %v, want the not-a-store refusal", refusal)
	}
	msg := refusal.Error()
	if !strings.Contains(msg, target+" has mode 0644") {
		t.Fatalf("note does not carry the target's loose mode:\n%s", msg)
	}
	if !strings.Contains(msg, "The store path leads to "+target+" and") {
		t.Errorf("note names the target's files without saying the store path leads there:\n%s", msg)
	}
}

// TestResolveStoreRefusesAPathItsMissingDirectoryWouldRedirect covers a store
// path holding a ".." whose directory is missing, where making the directory
// would turn it through a link toward a docket the permission check never
// saw. It is refused at startup, before anything is made, as files that could
// not be inspected, and the permission check failing on the same path is not
// reported as a second fault.
func TestResolveStoreRefusesAPathItsMissingDirectoryWouldRedirect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	for _, d := range []string{filepath.Join(dir, "real", "sub"), filepath.Join(dir, "real", "new")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	docket := filepath.Join(dir, "real", "new", "field-docket.db")
	seedStore(t, docket)
	if err := os.Chmod(docket, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	// Joined by hand, since filepath.Join would clean the ".." away.
	path := dir + "/new/../link/../new/field-docket.db"
	target, err := resolveStore(context.Background(), storeFlags{store: path})
	if err != nil {
		t.Fatalf("resolveStore: %v", err)
	}
	refusal := target.refusal()
	if !errors.Is(refusal, store.ErrWALUnchecked) {
		t.Fatalf("refusal = %v, want the uncheckable-files refusal", refusal)
	}
	if strings.Contains(refusal.Error(), "could not all be checked") {
		t.Errorf("refusal repeats the fault as a permission-check failure:\n%s", refusal)
	}
	if !strings.Contains(refusal.Error(), "without \"..\"") {
		t.Errorf("refusal does not say how to name the store instead:\n%s", refusal)
	}
	if _, serr := os.Stat(filepath.Join(dir, "new")); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("startup made the missing directory (stat: %v)", serr)
	}
}

// TestResolveStoreExemptsAStoreWhosePathYAMLWouldMisread covers the same round
// trip for a store path the config's YAML would read as something else if it
// were pasted bare: a ": " or a ":" and a tab makes a mapping, a " #" starts
// a comment, and a line break folds into a space. The
// path the refusal names is the one to paste, so it has to come out in a form
// the config reads back as that path. The names with quotes, brackets and a
// backslash are literal where they sit in an absolute path, and are here so
// that quoting the path does not break them. The invisible and bidirectional
// characters, and the spaces at a name's ends, are here because a YAML reader
// may treat any of them as layout rather than as part of the name.
func TestResolveStoreExemptsAStoreWhosePathYAMLWouldMisread(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	for _, name := range []string{"a: b", "notes #draft", "tab:\tafter", "line\nbreak", "&anchor", "[set]", "'quoted'", `back\slash "dq"`,
		"zero\u200bwidth", "bom\ufeff", "line\u2028sep", "para\u2029sep", "nb\u00a0sp", "soft\u00adhyphen",
		"rtl\u202eoverride", "non\ufffechar", "nel\u0085line", " lead", "trail "} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			dir := filepath.Join(resolvedTempDir(t), name)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			path := filepath.Join(dir, "field-docket.db")
			seedStore(t, path)
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatalf("chmod: %v", err)
			}

			refused, err := resolveStore(context.Background(), storeFlags{store: path})
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if refused.unusable == nil {
				t.Fatal("served a store readable by others")
			}
			msg := refused.unusable.Error()
			_, after, found := strings.Cut(msg, "list ")
			listed, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
			if !found || !ok {
				t.Fatalf("refusal names no path to list for the exemption:\n%s", msg)
			}

			configPath := filepath.Join(t.TempDir(), "config.yml")
			body := "allow_unsafe_permissions:\n  - " + listed + "\n"
			if werr := os.WriteFile(configPath, []byte(body), 0o600); werr != nil {
				t.Fatalf("write config: %v", werr)
			}
			exempted, err := resolveStore(context.Background(), storeFlags{store: path, config: configPath})
			if err != nil {
				t.Fatalf("listing %s, as the refusal named it, broke the config: %v", listed, err)
			}
			if exempted.unusable != nil {
				t.Errorf("listing %s, as the refusal named it, did not exempt the store: %v", listed, exempted.unusable)
			}
		})
	}
}

// TestSnapshotFailsThroughALinkedSidecar pins what the refusal's advice rests
// on: SQLite opens its sidecars without following links, and so fails to open
// a docket whose -wal or -shm is a symbolic link, or whose -journal is one
// leading to a non-empty file, which it takes as a journal to roll back. If
// this changes, the refusal is withholding a snapshot and an exemption that
// would work.
func TestSnapshotFailsThroughALinkedSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			isolate(t)
			dir := t.TempDir()
			src := filepath.Join(dir, "field-docket.db")
			seedStore(t, src)
			elsewhere := filepath.Join(dir, "elsewhere")
			if err := os.WriteFile(elsewhere, []byte("anything at all"), 0o600); err != nil {
				t.Fatalf("write link target: %v", err)
			}
			if err := os.Symlink(elsewhere, src+suffix); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			if err := runSnapshot(context.Background(), []string{"--store", src, filepath.Join(dir, "out.db")}); err == nil {
				t.Errorf("snapshot succeeded through a linked %s", suffix)
			}
		})
	}
}

// TestResolveStoreExemptsOnlyTheDocketAParentTraversalReaches covers an
// exemption for a store path holding a ".." after a link. The kernel takes
// that ".." from wherever the link leads, so "state/alias/../docket.db" names
// a docket under the link's target, not "state/docket.db"; an entry for the
// latter is another docket's, and must leave this one refused, while the
// spelling itself, or the docket it reaches, exempts it.
func TestResolveStoreExemptsOnlyTheDocketAParentTraversalReaches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := resolvedTempDir(t)
	for _, d := range []string{filepath.Join(dir, "state"), filepath.Join(dir, "archive", "current")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "archive", "current"), filepath.Join(dir, "state", "alias")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	reached := filepath.Join(dir, "archive", "docket.db")
	isolate(t)
	seedStore(t, reached)
	if err := os.Chmod(reached, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// Joined by hand, since filepath.Join would clean the ".." away.
	path := dir + "/state/alias/../docket.db"

	for _, tc := range []struct {
		entry  string
		served bool
	}{
		{entry: filepath.Join(dir, "state", "docket.db"), served: false},
		{entry: path, served: true},
		// The docket the spelling reaches, named directly.
		{entry: reached, served: true},
		// Through the link without the "..": a file beside the target, not
		// the docket.
		{entry: dir + "/state/alias/docket.db", served: false},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.yml")
			body := "allow_unsafe_permissions:\n  - " + tc.entry + "\n"
			if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			target, err := resolveStore(context.Background(), storeFlags{store: path, config: configPath})
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if served := target.unusable == nil; served != tc.served {
				t.Errorf("listing %s: served = %v, want %v (refusal: %v)", tc.entry, served, tc.served, target.unusable)
			}
		})
	}
}

// TestSnapshotWarningSaysWhereALinkedStorePathLeads covers the warning snapshot
// gives for a docket with loose modes. Through a link, the files that are
// loose are beside the file the link leads to, not beside the link, so the
// warning names both, as the served refusal does; for a store path that is
// not a link it names the path alone.
func TestSnapshotWarningSaysWhereALinkedStorePathLeads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, tc := range []struct{ linked, relative bool }{
		{linked: true}, {linked: false}, {linked: true, relative: true}, {linked: false, relative: true},
	} {
		linked := tc.linked
		t.Run(fmt.Sprintf("linked=%v,relative=%v", tc.linked, tc.relative), func(t *testing.T) {
			dir := resolvedTempDir(t)
			isolate(t)
			target := filepath.Join(dir, "real", "field-docket.db")
			if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			seedStore(t, target)
			if err := os.Chmod(target, 0o644); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			source := target
			if linked {
				source = filepath.Join(dir, "link.db")
				if err := os.Symlink(target, source); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
			// A relative store path is made absolute against the working
			// directory before it is compared with where it leads, so it
			// names a link only where it is one.
			if tc.relative {
				t.Chdir(dir)
				rel, rerr := filepath.Rel(dir, source)
				if rerr != nil {
					t.Fatalf("rel: %v", rerr)
				}
				source = rel
			}
			logged := captureLog(t)
			if err := runSnapshot(context.Background(), []string{"--store", source, filepath.Join(dir, "out.db")}); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			got := logged.String()
			if !strings.Contains(got, source) {
				t.Errorf("the warning does not name the store path %s:\n%s", source, got)
			}
			if says := strings.Contains(got, "leads to "+target); says != linked {
				t.Errorf("says the path leads to %s = %v, want %v:\n%s", target, says, linked, got)
			}
		})
	}
}

// TestResolveStoreExemptsOnlyTheDocketATildeEntryReaches covers an exemption
// entry written with a leading "~" and a ".." after a link. Expanding the "~"
// must not clean the rest of the entry: the kernel takes the ".." from where
// the link leads, so "~/alias/../docket.db" names a docket under the link's
// target, and an entry cleaned to "~/docket.db" would exempt another one. The
// entry still exempts the store named by the same spelling.
func TestResolveStoreExemptsOnlyTheDocketATildeEntryReaches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := resolvedTempDir(t)
	isolate(t)
	home := filepath.Join(dir, "home")
	for _, d := range []string{home, filepath.Join(dir, "archive", "current")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "archive", "current"), filepath.Join(home, "alias")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Setenv("HOME", home)
	for _, p := range []string{filepath.Join(home, "docket.db"), filepath.Join(dir, "archive", "docket.db")} {
		seedStore(t, p)
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, []byte("allow_unsafe_permissions:\n  - ~/alias/../docket.db\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	for _, tc := range []struct {
		store  string
		served bool
	}{
		// The docket the entry's spelling would clean to, which it does not name.
		{store: filepath.Join(home, "docket.db"), served: false},
		// The same spelling as the entry, with the "~" written out.
		{store: home + "/alias/../docket.db", served: true},
	} {
		t.Run(tc.store, func(t *testing.T) {
			target, err := resolveStore(context.Background(), storeFlags{store: tc.store, config: configPath})
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if served := target.unusable == nil; served != tc.served {
				t.Errorf("served = %v, want %v (refusal: %v)", served, tc.served, target.unusable)
			}
		})
	}
}

// TestRefusalsNameEveryPathUnambiguouslyThroughJSON covers a store path, and
// a config path, whose names are not valid UTF-8, in the refusals that name
// them. A refusal reaches the caller as JSON text, which carries such a byte
// as U+FFFD, so a path printed as it is would arrive as another path.
func TestRefusalsNameEveryPathUnambiguouslyThroughJSON(t *testing.T) {
	const (
		storePath  = "/srv/docket\xff/field-docket.db"
		configPath = "/srv/config\xfe/config.yml"
	)
	for _, tc := range []struct {
		name    string
		err     error
		want    []string
		escaped []string
	}{
		{name: "not a store, named by the config",
			err:  storeTarget{path: storePath, source: sourceConfig, configPath: configPath, configFound: true}.notAStoreError(errors.New("cause"), "that is not a store"),
			want: []string{storePath, configPath}},
		{name: "not a store, named by --store",
			err:  storeTarget{path: storePath, source: sourceFlag, configPath: configPath}.notAStoreError(errors.New("cause"), "that is not a store"),
			want: []string{storePath}},
		{name: "stranded, at the default location",
			err:  storeTarget{path: storePath, configPath: configPath}.strandedError(errors.New("cause")),
			want: []string{storePath, configPath}},
		{name: "a permission check stopped by a name it cannot carry",
			err: storeTarget{path: "/srv/plain/field-docket.db", source: sourceFlag,
				permErr: fmt.Errorf("inspecting %s: %w", storePath, &fs.PathError{Op: "lstat", Path: storePath + "-wal", Err: syscall.EACCES})}.strandedError(errors.New("cause")),
			want: nil, escaped: []string{`docket\xff/field-docket.db-wal`}},
		{name: "nothing names the store",
			err:  unnamedStoreError(storeTarget{path: storePath, configPath: configPath, configFound: true}),
			want: []string{storePath, configPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := json.Marshal(tc.err.Error())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got string
			if uerr := json.Unmarshal(wire, &got); uerr != nil {
				t.Fatalf("unmarshal: %v", uerr)
			}
			if strings.ContainsRune(got, utf8.RuneError) {
				t.Errorf("a path arrives with U+FFFD in it, so as another path:\n%s", got)
			}
			for _, w := range tc.escaped {
				if !strings.Contains(got, w) {
					t.Errorf("does not show %s:\n%s", w, got)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(got, strconv.Quote(w)) {
					t.Errorf("does not show %s escaped:\n%s", strconv.Quote(w), got)
				}
			}
		})
	}
}
