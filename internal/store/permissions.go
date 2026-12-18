package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml"
)

// PermissionIssue names one store file reachable by someone other than its
// owner. Symlink distinguishes the two ways that happens, because the remedy
// differs: a loose mode is repaired with chmod, a replaced sidecar is not.
type PermissionIssue struct {
	// Path is the file's absolute path, through any links at the store path:
	// the file SQLite uses and the operator repairs, which for a store path
	// that is a link is not the one the operator named.
	Path string

	// Mode holds the file's permission bits, and is zero when Symlink is set —
	// a link's own mode says nothing about what it exposes, and the type bits
	// that would otherwise ride along here render as nonsense in octal.
	Mode fs.FileMode

	Symlink bool
}

// String renders an issue for an operator-facing message.
func (p PermissionIssue) String() string {
	if p.Symlink {
		return fmt.Sprintf("%s is a symbolic link", ShowPath(p.Path))
	}
	return fmt.Sprintf("%s has mode %04o", ShowPath(p.Path), p.Mode.Perm())
}

// UnsafeStore is a store path whose files are reachable beyond their owner,
// with what is known about the file there.
type UnsafeStore struct {
	// Path is the store path, as the operator should read it.
	Path string

	// Header is what ReadHeader concluded about the file at Path.
	Header HeaderKind

	// HeaderErr is why the header could not be read, for HeaderUnknown.
	HeaderErr error

	// Resolved is the database InspectPermissions named alongside the
	// issues, which are beside it, or empty where it named none. Where it is
	// not Path the message says so.
	Resolved string

	// PathAdvice tells the operator how to check that Path is the store they
	// meant, in the terms of whatever named it, as a clause beginning with a
	// lowercase verb. Only the store package's caller knows what named it.
	PathAdvice string

	Issues []PermissionIssue
}

// UnsafeStoreError explains why a store path whose files carry these issues is
// not served, and what to do about it.
//
// The message has to carry three things, because the operator sees it in a tool
// result with nothing else around it. Which files are wrong, so the finding can
// be checked. What refusing means — not merely that someone could read the
// docket, but that something could have written to it, which is what decides
// whether the record already stored can be trusted. And two ways forward, since
// repairing the modes and deciding the corpus is sound are different judgments:
// the chmod, and the snapshot that captures the store as it stands for
// examination first.
//
// All of that is an account of a docket, and only a header carrying this
// store's mark shows the file is one. Anything else is said in terms of what
// the header did show. An unmarked database may be another program's at a
// mistyped path, where the advice to chmod or exempt a file is advice to change
// one that is not the operator's to change; but a docket whose mark has not yet
// been checkpointed into the file carries it only in its -wal, so the missing
// mark is no proof either way and the message gives both readings. An empty
// file holds no record to have been altered, and files beside a path with no
// database describe no file at the path. A -wal beside either that could hold
// observations is refused before this, by StrandedWAL, so none is at risk here.
//
// The snapshot is offered by u.Path because the operator may have chosen the
// store with --store, and a snapshot run without it would copy whichever store
// its own config or the default names — a different docket, with nothing saying
// so.
func UnsafeStoreError(u UnsafeStore) error {
	var b strings.Builder
	single := len(u.Issues) == 1
	switch {
	case u.Header == HeaderMarked && single:
		b.WriteString("this docket is not being served because one of its files is reachable by more than its owner: ")
	case u.Header == HeaderMarked:
		b.WriteString("this docket is not being served because some of its files are reachable by more than their owner: ")
	case u.Header == HeaderAbsent && single:
		b.WriteString("the store path is not being served because a file beside it is reachable by more than its owner: ")
	case u.Header == HeaderAbsent:
		b.WriteString("the store path is not being served because files beside it are reachable by more than their owner: ")
	case single:
		b.WriteString("the store path is not being served because a file at it is reachable by more than its owner: ")
	default:
		b.WriteString("the store path is not being served because files at it are reachable by more than their owner: ")
	}
	b.WriteString(DescribeIssues(u.Issues))
	b.WriteString(".")
	b.WriteString(PathBridge(u.Path, u.Resolved))

	switch u.Header {
	case HeaderEmpty:
		b.WriteString(" The file is empty; a store made from it would keep this mode, and so would the " +
			"-wal and -shm files beside it.")
		writeRepair(&b, u.Issues, repairLead)
		b.WriteString(exemptNotYetAStore(u.Path, u.Resolved, u.Issues))
		return errors.New(b.String())
	case HeaderAbsent:
		b.WriteString(" There is no database at the path itself, only these files beside it.")
		writeRepair(&b, u.Issues, repairLead)
		b.WriteString(exemptNotYetAStore(u.Path, u.Resolved, u.Issues))
		return errors.New(b.String())
	case HeaderUnmarked:
		fmt.Fprintf(&b, " Its header does not carry field-docket's application ID. A docket can lack it here: "+
			"a newly made one carries it only in its -wal until a checkpoint, and one written before "+
			"field-docket marked its dockets gains it only once opened. Otherwise it may not be a docket at all, "+
			"and if the store path names another program's database, the path is what is wrong: %s, and leave "+
			"this file's permissions alone. If it is a docket:", u.PathAdvice)
	case HeaderUnknown:
		fmt.Fprintf(&b, " Its header could not be read (%v), so it may not be a docket at all; if the store "+
			"path names another program's file, the path is what is wrong: %s, and leave this file's "+
			"permissions alone. If it is a docket:", u.HeaderErr, u.PathAdvice)
	}

	// The modes say something happened, not what. This server creates the docket
	// 0600, so any other mode means something outside it touched the files — and
	// a mode describes only the present, so one that is 0644 now may have been
	// 0666 an hour ago. Since the append-only triggers bind callers coming
	// through this server rather than anything holding the file, that is enough
	// to put the stored record in question.
	opening := " This"
	if u.Header != HeaderMarked {
		opening = " this"
	}
	b.WriteString(opening + " server creates a docket 0600, so another mode means something " +
		"outside it has touched these files, and a mode carries no history of what it was " +
		"before. The record may have been modified, not merely read, so the observations " +
		"already stored cannot be assumed intact.")
	lead := repairLead
	if u.Header != HeaderMarked {
		lead = repairLeadIfADocket
	}
	writeRepair(&b, u.Issues, lead)

	database := "the database"
	if LeadsElsewhere(u.Path, u.Resolved) && intact(u.Resolved) {
		database = u.Resolved
	}
	// The snapshot is deliberately not offered as a way to capture the docket
	// untouched: taking one opens the store, which creates its -wal/-shm
	// sidecars beside it, and on a docket written by an older build would
	// bring the schema forward. An operator wanting an unaltered image should
	// copy the files first.
	//
	// Both the snapshot and the exemption go through SQLite's open, which
	// opens its sidecars with O_NOFOLLOW (unixOpen, and the -shm open), so
	// neither is offered as working while one is a symbolic link. A linked
	// -journal can stop the open too (hasHotJournal): on a database with
	// pages, where what it leads to is a non-empty file or anything but a
	// regular file, SQLite takes it as a journal to roll back and cannot open
	// it through the link. It passes over a link to an empty file or to
	// nothing, and on a database with no pages deletes the link instead.
	// TestSnapshotFailsThroughALinkedSidecar pins the failing cases; were they
	// to stop failing, the refusal would only be withholding remedies that work.
	fmt.Fprintf(&b, "To copy the docket before touching it, copy %s and any -wal/-shm/-journal files beside it", database)
	// The snapshot is run by the store path, so a store path that cannot be
	// listed is one this message cannot carry intact either, and the snapshot
	// is named without a command to paste. The entry is chosen apart from it
	// (exemptionEntry), since it can name a file the store path cannot.
	snapshot := "`field-docket snapshot`, run with --store naming this store,"
	if listable(u.Path) {
		snapshot = "`field-docket snapshot --store " + shellQuote(u.Path) + " <destination>`"
	}
	entry, canList := exemptionEntry(u.Path, u.Resolved)
	switch {
	case blocksOpen(u.Issues) && !canList:
		fmt.Fprintf(&b, ". SQLite cannot be relied on to open a docket while a sidecar is a symbolic link, so "+
			"%s cannot be relied on until each link named above is replaced. %s", snapshot, unlistable)
	case blocksOpen(u.Issues):
		fmt.Fprintf(&b, ". SQLite cannot be relied on to open a docket while a sidecar is a symbolic link, so neither "+
			"%s nor listing %s under allow_unsafe_permissions "+
			"can be relied on until each link named above is replaced.", snapshot, entry)
	case !canList:
		fmt.Fprintf(&b, "; %s also works, but it opens the docket to do so. %s", snapshot, unlistable)
	default:
		fmt.Fprintf(&b, "; %s also works, "+
			"but it opens the docket to do so. To keep using this docket as it is, list %s under "+
			"allow_unsafe_permissions in the config file.", snapshot, entry)
	}

	return errors.New(b.String())
}

// The lead-ins for the chmod remedy. Where the header does not show a docket,
// the remedy is offered only for the case it is one, since the operator has
// just been told the file may be another program's.
const (
	repairLead          = " To repair the permissions and start again, run:"
	repairLeadIfADocket = " If it is a docket, repair its permissions and start again with:"
)

// listable reports whether path can be listed under allow_unsafe_permissions
// at all. A POSIX file name need not be valid UTF-8, but a YAML config file
// cannot hold anything else, so any entry printed for such a path would read
// back as another one, with U+FFFD or another character where an invalid
// byte was: an entry that could exempt a different store while this one
// stays refused. Such a path is offered no entry.
func listable(path string) bool {
	return intact(path)
}

// unlistable stands in for the exemption where no entry can be offered: the
// store path is not listable, and the database it leads to cannot be offered
// in its place (exemptionEntry).
const unlistable = "This store path is not valid UTF-8, which a YAML config file cannot hold, so it cannot be " +
	"listed under allow_unsafe_permissions; repair the permissions instead, or move the store to a path that " +
	"is valid UTF-8."

// exemptNotYetAStore offers the exemption where no docket is at the path yet,
// so there is no record whose integrity the exemption would be vouching for.
//
// Serving such a store still goes through SQLite's open, so where a sidecar
// is a symbolic link the exemption is not offered as working.
func exemptNotYetAStore(path, resolved string, issues []PermissionIssue) string {
	entry, ok := exemptionEntry(path, resolved)
	if !ok {
		return unlistable
	}
	if blocksOpen(issues) {
		return "SQLite cannot be relied on to open a store while a sidecar is a symbolic link, so listing " + entry +
			" under allow_unsafe_permissions cannot be relied on to serve it until each link named above is replaced."
	}
	return "To serve a store at this path with these permissions, list " + entry + " under " +
		"allow_unsafe_permissions in the config file."
}

// exemptionEntry is the entry a refusal offers for the store at path, whose
// database is resolved, written as the config reads it back (configEntry).
//
// It names the database, the docket the operator was shown, rather than the
// store path: an entry names whichever docket it resolves to when the server
// starts, so one naming a link would go on exempting whatever the link was
// later pointed at, a docket nobody looked at. Where the config cannot hold
// the database's name it falls back to the store path, which names this
// docket only while its links lead here; where it can hold neither, ok is
// false and no entry is offered.
func exemptionEntry(path, resolved string) (entry string, ok bool) {
	switch {
	case resolved != "" && readsBack(resolved):
		return configEntry(resolved), true
	case readsBack(path):
		return configEntry(path), true
	}
	return "", false
}

// readsBack reports whether an entry naming path would be read from the
// config as path. Beyond being listable, it must not end in white space:
// config.Load trims every entry, so one naming a file whose name ends in a
// space would be read back as another file, and never match.
func readsBack(path string) bool {
	return listable(path) && strings.TrimSpace(path) == path
}

// configEntry writes path as it is to be pasted into the config's list, so
// that it reads back as path: bare where it can be, quoted where YAML would
// take part of it for syntax, such as a ": " or a " #". It is rendered by the
// library the config is read with, so the two agree on what needs quoting —
// except a character that does not show, which goccy/go-yaml's IsNeedQuoted
// does not test for. A control character breaks the entry: a tab is left
// bare, where after a ":" the config reads a mapping, and a line break turns
// the value into a block scalar that cannot be pasted as one list entry. One
// that is not a control character, such as a zero-width space or a
// bidirectional override, reads back intact but cannot be seen, so the entry
// looks like a path without it, and an override can reorder the line. A path
// holding any of them is written double-quoted with Go's escapes, \x, \u and
// \U among them, which YAML's double-quoted style shares. path must be valid
// UTF-8 (listable).
func configEntry(path string) string {
	if strings.ContainsFunc(path, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return strconv.Quote(path)
	}
	out, err := yaml.Marshal(path)
	if err != nil {
		return path
	}
	return strings.TrimSuffix(string(out), "\n")
}

// PathBridge is the sentence a refusal adds after naming permission issues,
// saying where the store path leads, for a path that leads elsewhere through
// a link; otherwise it is empty. path is the store path as the refusal names
// it, and resolved the database InspectPermissions named, empty for none.
//
// Without it, an operator who named a link reads a list of files they never
// typed, and the copy they make by the name they know takes the link's target
// but none of the sidecars beside it.
func PathBridge(path, resolved string) string {
	if !LeadsElsewhere(path, resolved) {
		return ""
	}
	return " The store path leads to " + ShowPath(resolved) + " and these are its files."
}

// LeadsElsewhere reports whether the store path names its files through a
// link, so the files SQLite uses for it are not beside the path as written.
// Compared after cleaning, since "a/./b" names the same file with no link
// involved — but only where the path has no "..", which the kernel takes from
// wherever a link before it leads: "alias/../x.db" can clean to the resolved
// file while its sidecars, spelled that way, are beside another one.
func LeadsElsewhere(path, resolved string) bool {
	if resolved == "" {
		return false
	}
	if !slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		path = filepath.Clean(path)
	}
	return path != resolved
}

// blocksOpen reports whether a sidecar among issues has been replaced by a
// symbolic link. Only a sidecar is ever reported as one.
func blocksOpen(issues []PermissionIssue) bool {
	return slices.ContainsFunc(issues, func(issue PermissionIssue) bool { return issue.Symlink })
}

// DescribeIssues renders issues for an operator-facing message, one clause
// each, so every message naming them names them the same way.
func DescribeIssues(issues []PermissionIssue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.String())
	}
	return strings.Join(parts, "; ")
}

// ShowPath is path as a refusal names it: as it is where it is intact, and
// otherwise written with Go's escapes and said to be, so that a byte the
// message cannot carry arrives as an escape rather than as U+FFFD, which would
// make it another name, perhaps another file's. It is for printing only: a
// path compared, listed or opened stays as it is.
func ShowPath(path string) string {
	if intact(path) {
		return path
	}
	return strconv.Quote(path) + " (escaped, since the name is not valid UTF-8)"
}

// ShowText is the text of an error a refusal carries, such as one from the
// file system, which can name a file anywhere in it: as it is where it is
// valid UTF-8, and otherwise with each byte that is not written as \xNN and
// said to be, for the reason ShowPath gives.
func ShowText(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	var b strings.Builder
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", text[0])
		} else {
			b.WriteString(text[:size])
		}
		text = text[size:]
	}
	return b.String() + " (escaped: each byte that is not valid UTF-8 is written as \\xNN)"
}

// intact reports whether path reaches the operator as it is. A refusal
// travels to the calling agent as JSON text, and encoding/json carries a byte
// that is not valid UTF-8 as U+FFFD, so a command naming such a path would act
// on another name, which may be another file. Such a path is never put in a
// command to paste.
func intact(path string) bool {
	return utf8.ValidString(path)
}

// writeRepair appends the remedy for issues: one chmod for every file whose
// mode is loose, and a note for each symbolic link, which chmod must not touch.
// A loose file that is not intact is left out of the chmod and said to need
// repairing by hand, so the command holds only what it can carry.
func writeRepair(b *strings.Builder, issues []PermissionIssue, lead string) {
	var repair []string
	var links []string
	withheld := false
	for _, issue := range issues {
		switch {
		case issue.Symlink:
			links = append(links, issue.Path)
		case !intact(issue.Path):
			withheld = true
		default:
			repair = append(repair, shellQuote(issue.Path))
		}
	}

	// One command, ending the sentence before the paths so no punctuation abuts
	// one. An operator mid-incident pastes this; a remedy that looks runnable
	// and is not costs more than none, because they act on it, part of it fails,
	// and the next refusal names a file they believe they repaired.
	if len(repair) > 0 {
		fmt.Fprintf(b, "%s\n    chmod 0600 %s\n", lead, strings.Join(repair, " "))
	}
	if withheld {
		hedge := "Give"
		if lead == repairLeadIfADocket {
			hedge = "If it is a docket, give"
		}
		also := ""
		if len(repair) > 0 {
			also = " as well"
		}
		fmt.Fprintf(b, " %s mode 0600 by hand%s to each loose file named above whose name is not valid UTF-8, "+
			"then start again: this message cannot carry such a name intact, so none is printed in a command to paste.\n",
			hedge, also)
	}
	for _, link := range links {
		fmt.Fprintf(b, " %s is a symbolic link and needs replacing by hand with the file it "+
			"stands in for; changing its mode would affect whatever it points at instead.\n", ShowPath(link))
	}
}

// shellQuote renders path as a single shell word.
//
// The paths come from a config file and from the filesystem, so a space or a
// quote in one is the operator's business rather than an error — but it would
// silently split the repair command into the wrong arguments, and this string
// exists to be pasted.
func shellQuote(path string) string {
	if !strings.ContainsAny(path, " \t\n'\"\\$`*?[]{}()|&;<>#~!") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// InspectPermissions reports the files of the store at path that are
// reachable beyond their owner: the database itself and, when they exist, its
// -wal, -shm and -journal sidecars. It also names the database the path led
// to when they were inspected, which the findings are beside: "" for a link
// that leads nowhere and on Windows, where nothing is inspected, and the
// path as given, made absolute, where no directory is there yet. A refusal that says where the
// path leads takes it from here rather than resolving the path again, since a
// link pointed elsewhere in between would have it name one file and list
// another's findings.
//
// Those are the files beside the database the path resolves to, through any
// symbolic links, because SQLite resolves the path before it names its
// sidecars; the findings name them by that resolved absolute path, since they
// are the files the operator repairs. Files beside a link at the store path
// are not inspected: the SQLite field-docket runs never opens them, so a
// loose one there does not refuse a store whose own files are sound. One may
// still hint that something outside this program has been at work nearby —
// an sqlite3 build that does not resolve links would leave its -journal
// there — and that hint is given up for not refusing sound stores. A link
// that leads nowhere has no files to judge and reports nothing; the caller
// refuses that path on its own account before anything opens it. A path
// holding a ".." whose directory is missing is an error, since where it leads
// cannot be known until the directory is made; StrandedWAL refuses it too.
//
// An error comes back with the findings made before it, so a caller that can
// act without the rest still reports what was found.
//
// A store the server created is 0600 and reports nothing, as does a path with
// no store on it yet. Findings therefore mean something outside this program
// touched the files — which is why the caller treats them as a question about
// the record's provenance and not only about who can read it.
//
// The store's *directory* is deliberately not inspected. The operator may site
// the store anywhere, including a directory they did not create for it, and a
// 0600 file inside a 0755 directory is not readable by others. Refusing on the
// directory would fire on an ordinary `store: ~/field-docket.db` — whose
// directory is the home directory — and the repair it implied would be one no
// operator should run.
//
// On Windows there are no POSIX mode bits to read: Go synthesises a mode from
// the read-only attribute, so every writable file reports 0666 and every
// directory 0777. The check would refuse every store on that platform while
// carrying no information, so it does not run there.
//
// No Windows binary is published, and this branch is not an attempt to support
// the platform — it is what keeps `go install` on Windows from producing a tool
// that refuses every store on a fresh run. The confidentiality boundary this
// package rests on does not exist there; the README says so under "Platforms".
func InspectPermissions(path string) (database string, issues []PermissionIssue, err error) {
	if runtime.GOOS == "windows" {
		return "", nil, nil
	}

	db, err := resolvePath(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("inspecting %s: %w", path, err)
	}

	// -journal belongs here even though this server never produces one: it runs
	// in WAL mode, but the premise of the check is that something else touched
	// the files, and an out-of-band sqlite3 session in the default rollback mode
	// leaves a -journal holding page images of the store's contents. Keep the
	// database first — the sidecar branch below is keyed on position.
	issues = make([]PermissionIssue, 0, 4)
	for i, p := range []string{db, db + "-wal", db + "-shm", db + "-journal"} {
		// Lstat, not Stat, for the sidecars: a sidecar replaced by a link
		// reports its target's mode, so following the link would clear a store
		// whose -wal contents live wherever the link leads. SQLite guards the
		// same case, opening -shm with O_NOFOLLOW. The database was resolved
		// through its links above, since pointing the store path at another
		// file is an operator's choice; Stat still follows one, which is
		// there only if the path was relinked since.
		stat := os.Lstat
		if i == 0 {
			stat = os.Stat
		}
		info, err := stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return db, issues, fmt.Errorf("inspecting %s: %w", p, err)
		}

		if info.Mode()&os.ModeSymlink != 0 {
			issues = append(issues, PermissionIssue{Path: p, Symlink: true})
			continue
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			issues = append(issues, PermissionIssue{Path: p, Mode: perm})
		}
	}
	return db, issues, nil
}
