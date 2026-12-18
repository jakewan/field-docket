package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// looseDocket seeds a store at path and makes it readable by others, so the
// permission check refuses it unless an entry exempts it.
func looseDocket(t *testing.T, path string) {
	t.Helper()
	seedStore(t, path)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// exemptedBy resolves the store at storePath with entries listed under
// allow_unsafe_permissions, and reports whether it is served, with the
// refusal's text where it is not. Served means what startup means by it: no
// refusal of any kind, not only none about permissions.
func exemptedBy(t *testing.T, storePath string, entries ...string) (served bool, refusal string) {
	t.Helper()
	body := "allow_unsafe_permissions:\n"
	for _, e := range entries {
		body += "  - " + e + "\n"
	}
	target, err := resolveStore(context.Background(), storeFlags{store: storePath, config: writeNamedConfig(t, body)})
	if err != nil {
		t.Fatalf("resolve store %s: %v", storePath, err)
	}
	if refusal := target.refusal(); refusal != nil {
		return false, refusal.Error()
	}
	return true, ""
}

// TestResolveStoreExemptsALinkedStoreByEitherName covers a store reached
// through a symbolic link to its database. The link and the file it leads to
// name the same docket, so an entry naming either exempts the store named by
// the other; an operator should not need an entry per spelling of one file.
func TestResolveStoreExemptsALinkedStoreByEitherName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(dir, "real", "docket.db")
	looseDocket(t, target)
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for _, tc := range []struct{ name, store, entry string }{
		{name: "store named by the link, entry by the file", store: link, entry: target},
		{name: "store named by the file, entry by the link", store: target, entry: link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if served, refusal := exemptedBy(t, tc.store, tc.entry); !served {
				t.Errorf("listing %s did not exempt %s, the same docket: %v", tc.entry, tc.store, refusal)
			}
		})
	}
}

// TestResolveStoreExemptsAStoreByAnEntryThroughALinkAndItsParent covers the
// direction TestResolveStoreExemptsOnlyTheDocketAParentTraversalReaches does
// not: the store named directly, the entry spelled through a directory link
// and "..". The link's target sits under another parent, so cleaning the
// entry as text would name a different file; only resolving it reaches the
// store.
func TestResolveStoreExemptsAStoreByAnEntryThroughALinkAndItsParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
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
	looseDocket(t, reached)
	// Joined by hand, since filepath.Join would clean the ".." away.
	spelled := dir + "/state/alias/../docket.db"

	if served, refusal := exemptedBy(t, reached, spelled); !served {
		t.Errorf("listing %s, which leads to %s, did not exempt it: %v", spelled, reached, refusal)
	}
}

// TestResolveStoreSkipsAnEntryThatCannotBeResolved covers entries that name
// no file this machine can resolve. Such an entry exempts nothing and is no
// error: one config may be shared across machines, so an entry for a path
// that resolves only elsewhere is not a fault here, and the entries after it
// are still read.
func TestResolveStoreSkipsAnEntryThatCannotBeResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	docket := filepath.Join(dir, "field-docket.db")
	looseDocket(t, docket)

	notADir := filepath.Join(dir, "plain")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	dangling := filepath.Join(dir, "dangling.db")
	if err := os.Symlink(filepath.Join(dir, "nowhere", "x.db"), dangling); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	loop := filepath.Join(dir, "loop.db")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// A chain longer than the kernel follows in one lookup, though each link
	// can be read on its own and the last leads to the docket.
	chain := docket
	for i := 49; i >= 0; i-- {
		link := filepath.Join(dir, fmt.Sprintf("chain%d.db", i))
		if err := os.Symlink(chain, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		chain = link
	}
	if _, err := os.Stat(chain); err == nil {
		t.Fatalf("the kernel followed every link from %s; this case needs a chain it gives up on", chain)
	}

	for _, tc := range []struct{ name, entry string }{
		{name: "a link that leads nowhere", entry: dangling},
		{name: "a component that is a file", entry: notADir + "/field-docket.db"},
		{name: "a link that leads to itself", entry: loop},
		{name: "a chain of links longer than the kernel follows", entry: chain},
		// Joined by hand, since filepath.Join would clean the ".." away.
		{name: "a missing directory before a ..", entry: dir + "/missing/../field-docket.db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if served, _ := exemptedBy(t, docket, tc.entry); served {
				t.Errorf("listing only %s exempted %s", tc.entry, docket)
			}
			if served, refusal := exemptedBy(t, docket, tc.entry, docket); !served {
				t.Errorf("an entry after %s was not read: %v", tc.entry, refusal)
			}
		})
	}
}

// TestResolveStorePinsTheExemptionItPrintsToTheDocketLookedAt covers the
// entry a refusal prints for a store reached through a link. The exemption
// vouches for the docket the operator was shown, so the entry names that
// docket's database rather than the link: pasted, it serves the store, and it
// stops serving once the link is pointed at another docket.
func TestResolveStorePinsTheExemptionItPrintsToTheDocketLookedAt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	first := filepath.Join(dir, "first.db")
	second := filepath.Join(dir, "second.db")
	looseDocket(t, first)
	looseDocket(t, second)
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(first, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	served, msg := exemptedBy(t, link)
	if served {
		t.Fatal("served a store readable by others")
	}
	_, after, found := strings.Cut(msg, "list ")
	listed, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
	if !found || !ok {
		t.Fatalf("refusal names no path to list for the exemption:\n%s", msg)
	}
	if listed != first {
		t.Errorf("refusal printed %q as the entry, want the database the link leads to, %q", listed, first)
	}

	if served, refusal := exemptedBy(t, link, listed); !served {
		t.Fatalf("listing %q, the entry the refusal printed, did not exempt the store: %v", listed, refusal)
	}

	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Symlink(second, link); err != nil {
		t.Fatalf("repoint link: %v", err)
	}
	if served, _ := exemptedBy(t, link, listed); served {
		t.Errorf("the entry %q, printed for %s, exempted %s once the link led there", listed, first, second)
	}
}

// TestResolveStoreServesTheEntryItPrintsForADatabaseNamedWithTrailingSpace
// covers a store path leading to a database whose name ends in white space.
// The config trims every entry, so an entry naming that database would read
// back as another file and never match; the refusal has to print an entry
// that, pasted, serves the store.
func TestResolveStoreServesTheEntryItPrintsForADatabaseNamedWithTrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	isolate(t)
	dir := resolvedTempDir(t)
	target := filepath.Join(dir, "docket.db ")
	looseDocket(t, target)
	link := filepath.Join(dir, "field-docket.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	served, msg := exemptedBy(t, link)
	if served {
		t.Fatal("served a store readable by others")
	}
	_, after, found := strings.Cut(msg, "list ")
	listed, _, ok := strings.Cut(after, " under allow_unsafe_permissions")
	if !found || !ok {
		t.Fatalf("refusal names no path to list for the exemption:\n%s", msg)
	}
	if served, refusal := exemptedBy(t, link, listed); !served {
		t.Errorf("listing %s, the entry the refusal printed, did not exempt the store: %s", listed, refusal)
	}
}
