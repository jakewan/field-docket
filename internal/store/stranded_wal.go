package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrStrandedWAL reports a store path whose -wal may hold observations its
// database does not.
var ErrStrandedWAL = errors.New("the store may have observations only in its -wal")

// ErrWALUnchecked reports a store path whose files could not be inspected, so
// whether opening it would delete a -wal is unknown. It claims no -wal is at
// risk, only that none could be ruled out.
var ErrWALUnchecked = errors.New("the store's files could not be inspected")

// StrandedWAL refuses a store path that SQLite's open would strip of its -wal.
//
// Committed observations can sit in a WAL-mode store's -wal until a checkpoint
// copies them into the database. When SQLite opens a database with no pages
// and finds a -wal beside it, it deletes that -wal rather than reading it
// (pager.c, pagerOpenWalIfPresent), so whatever the -wal held is gone, with no
// error to say so. A read-only open does the same: nothing in that branch
// looks at how the database was opened. Only an immutable open skips it, by
// ignoring the -wal altogether. So the check has to come before any SQLite
// connection to the path, and it is made on the same terms SQLite decides on:
//
//   - The page count is the file size rounded up to whole pages
//     (pagerPagecount), and the size of a one-byte file is reported as zero
//     (os_unix.c, unixFileSize, a workaround for a filesystem that writes that
//     byte itself). So a database of more than one byte is safe; an empty or
//     one-byte one, or a missing one that something then creates empty, is not.
//     The count is held in 32 bits, so for a large enough file it can wrap to
//     zero, depending on a page size this check does not read; a database
//     whose count wraps at any page size SQLite allows is refused as one it
//     could not rule on (pageCountCanWrap).
//   - A -wal counts as present when stat, which follows links, finds a file
//     that is non-empty or not a regular file (os_unix.c, unixAccess). An
//     empty -wal, or a link to nothing, is left alone.
//   - SQLite resolves symbolic links in the database path, its last component
//     included, and names the -wal from the result (unixFullPathname), so
//     the -wal judged is the one beside the database the path leads to.
//
// Only sizes and file types are read, never contents, so this decides nothing
// about the record: it is a precondition on the files, as the permission check
// is.
//
// The -wal is read before the database, and the order is what keeps a store
// being created by another session from being refused. field-docket writes a
// new database's first page before any -wal exists, and a database never
// shrinks, so a -wal found non-empty followed by a database found empty means
// the database was already empty while the -wal existed: a state field-docket
// never produces. Read the other way round, an empty database seen just
// before another session's first page and its -wal seen just after would pair
// two states that were never true together.
//
// Whatever cannot be inspected is refused rather than passed, with
// ErrWALUnchecked, since passing it would let the open delete the -wal this
// exists to keep. What the check cannot
// rule out is a database replaced by something outside field-docket between
// this check and the open. And if SQLite ever stopped deleting the -wal, this
// would go on refusing a state SQLite then handled: loudly, not silently.
func StrandedWAL(path string) error {
	return strandedWAL(path, os.Stat)
}

// pageCountCanWrap reports whether SQLite could count a database of size
// bytes as having no pages. It rounds the size up to whole pages and keeps the
// count in 32 bits (pager.c, pagerPagecount), and the page size, read from the
// database's header, is a power of two from 512 to 65536 (btree.c,
// sqlite3BtreeOpen). Testing each of those decides it from the size alone.
func pageCountCanWrap(size int64) bool {
	for page := int64(512); page <= 65536; page *= 2 {
		if uint32(1+(size-1)/page) == 0 {
			return true
		}
	}
	return false
}

// strandedWAL is StrandedWAL with the stat call supplied, so a spec can change
// the files between its two reads.
func strandedWAL(path string, stat func(string) (os.FileInfo, error)) error {
	abs, err := absolutePath(path)
	if err != nil {
		return uncheckable(path, err)
	}
	db, err := resolveDatabasePath(abs)
	if err != nil {
		return uncheckable(abs, err)
	}
	walPath := db + "-wal"
	wal, err := stat(walPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return uncheckable(abs, err)
	}
	if wal.Mode().IsRegular() && wal.Size() == 0 {
		return nil
	}

	info, err := stat(db)
	missing := errors.Is(err, os.ErrNotExist)
	switch {
	case missing:
	case err != nil:
		return uncheckable(abs, err)
	case info.Mode().IsRegular() && pageCountCanWrap(info.Size()):
		return uncheckable(abs, fmt.Errorf("the database %s is large enough that SQLite's page count for it "+
			"can wrap to zero, which reads as no pages", db))
	// Any other regular file of more than one byte has a page to SQLite.
	// Anything not a regular file is not a database at all, which the header
	// check refuses in its own terms.
	case !info.Mode().IsRegular() || info.Size() > 1:
		return nil
	}

	// A link at the store path leads to the files named; moving them aside
	// would leave it leading nowhere, which is refused in turn.
	link := ""
	if li, lerr := os.Lstat(abs); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
		link = abs
	}
	var size int64
	if !missing {
		size = info.Size()
	}
	return strandedError(db, missing, size, walPath, wal, link)
}

// absolutePath makes path absolute so a refusal names files an operator
// elsewhere can find. The working directory is prefixed rather than
// filepath.Abs used, which would clean "a/.." lexically before the links are
// resolved, when the kernel resolves ".." from wherever a link "a" points.
func absolutePath(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + path, nil
}

// resolveDatabasePath names the database SQLite would open for path, through
// any symbolic links. Where nothing is at path, the directory is resolved
// instead, since the -wal SQLite would find is beside the file it would create
// there; where the directory is missing too, there is nothing to find. A link
// that leads nowhere is an error, and so refused.
func resolveDatabasePath(path string) (string, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Split at the last separator rather than with filepath.Dir, which
		// cleans "a/.." away before EvalSymlinks can follow the link "a".
		i := strings.LastIndex(path, string(filepath.Separator))
		dir, base := path[:i], path[i+1:]
		// A file at the root leaves only the volume name: "" here, "C:" on
		// Windows, which would name the working directory, not the root.
		if dir == filepath.VolumeName(path) {
			dir += string(filepath.Separator)
		}
		resolved, derr := filepath.EvalSymlinks(dir)
		if errors.Is(derr, os.ErrNotExist) {
			return path, nil
		}
		if derr != nil {
			return "", derr
		}
		return filepath.Join(resolved, base), nil
	}
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// uncheckable refuses a path whose files could not be inspected.
func uncheckable(path string, cause error) error {
	return fmt.Errorf("%w: could not check whether opening %s would delete a -wal beside it (%w)",
		ErrWALUnchecked, path, cause)
}

// strandedError describes a -wal SQLite would delete, and names the files to
// copy before anything is changed and the files to move aside after: a copy
// is the only way back, and the -shm goes with the -wal because the -wal is
// read through it. link, where the store path is a link to db, has to go too,
// or it is left leading nowhere.
func strandedError(db string, missing bool, size int64, walPath string, wal os.FileInfo, link string) error {
	state := "is empty"
	switch {
	case missing:
		state = "is missing"
	case size == 1:
		state = "holds a single byte, which SQLite counts as no pages"
	}
	// Everything beside the database that SQLite would use is moved aside;
	// only regular files are copied, since copying a named pipe waits forever
	// on a writer, and only a -wal that is a regular file can hold anything.
	move := []string{walPath}
	keep := []string{walPath}
	if shm, err := os.Lstat(db + "-shm"); err == nil {
		move = append(move, db+"-shm")
		if shm.Mode().IsRegular() {
			keep = append(keep, db+"-shm")
		}
	}
	// The database is kept with a -wal that may hold observations. Beside a
	// -wal that holds none, an empty one is fine to leave, since it is made
	// into a new store, but a one-byte one would be refused as too short.
	if !missing {
		if wal.Mode().IsRegular() {
			keep = append(keep, db)
		}
		if wal.Mode().IsRegular() || size == 1 {
			move = append(move, db)
		}
	}
	moved := joinFiles(move)
	pronoun := "them"
	if len(move) == 1 {
		pronoun = "it"
	}
	alsoLink := ""
	if link != "" {
		alsoLink = ", and the link at " + link + " with " + pronoun + ","
	}

	if !wal.Mode().IsRegular() {
		if len(move) == 1 {
			moved = "it"
		}
		return fmt.Errorf("%w: the database %s %s, but the -wal beside it, %s, is %s, which opening the "+
			"database with SQLite would try to delete. It holds no observations, so moving %s aside%s lets "+
			"field-docket create a new store at the store path", ErrStrandedWAL, db, state, walPath,
			describeType(wal.Mode()), moved, alsoLink)
	}

	if len(move) == len(keep) {
		moved = pronoun
	}
	return fmt.Errorf("%w: the database %s %s, but the -wal beside it, %s, holds %d bytes, which may be "+
		"observations not yet written into the database; opening the database with SQLite — the sqlite3 "+
		"shell, another tool, or a field-docket build older than this one — deletes that -wal. Before "+
		"changing anything, copy %s somewhere safe; once the copy is safe, moving %s aside%s lets "+
		"field-docket create a new store at the store path", ErrStrandedWAL, db, state, walPath, wal.Size(),
		joinFiles(keep), moved, alsoLink)
}

// joinFiles lists paths as a reader would: "a", "a and b", "a, b and c".
func joinFiles(files []string) string {
	if len(files) == 1 {
		return files[0]
	}
	return strings.Join(files[:len(files)-1], ", ") + " and " + files[len(files)-1]
}
