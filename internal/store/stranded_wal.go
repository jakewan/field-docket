package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrStrandedWAL reports a store path whose -wal may hold observations its
// database does not, or one where that could not be checked.
var ErrStrandedWAL = errors.New("the store may have observations only in its -wal")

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
//     (pagerPagecount), so any non-empty database is safe; only an empty one,
//     or a missing one that something then creates empty, is not.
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
// Whatever cannot be inspected is refused rather than passed, since passing it
// would let the open delete the -wal this exists to keep. What the check cannot
// rule out is a database replaced by something outside field-docket between
// this check and the open. And if SQLite ever stopped deleting the -wal, this
// would go on refusing a state SQLite then handled: loudly, not silently.
func StrandedWAL(path string) error {
	return strandedWAL(path, os.Stat)
}

// strandedWAL is StrandedWAL with the stat call supplied, so a spec can change
// the files between its two reads.
func strandedWAL(path string, stat func(string) (os.FileInfo, error)) error {
	db, err := resolveDatabasePath(path)
	if err != nil {
		return uncheckable(path, err)
	}
	walPath := db + "-wal"
	wal, err := stat(walPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return uncheckable(path, err)
	}
	if wal.Mode().IsRegular() && wal.Size() == 0 {
		return nil
	}

	info, err := stat(db)
	missing := errors.Is(err, os.ErrNotExist)
	switch {
	case missing:
	case err != nil:
		return uncheckable(path, err)
	// Anything but an empty regular file has a page to SQLite, or is not a
	// database at all, which the header check refuses in its own terms.
	case !info.Mode().IsRegular() || info.Size() > 0:
		return nil
	}
	return strandedError(db, missing, walPath, wal)
}

// resolveDatabasePath names the database SQLite would open for path, through
// any symbolic links. Where nothing is at path, the directory is resolved
// instead, since the -wal SQLite would find is beside the file it would create
// there; where the directory is missing too, there is nothing to find. A link
// that leads nowhere is an error, and so refused.
func resolveDatabasePath(path string) (string, error) {
	// Made absolute so the refusal names files an operator elsewhere can find.
	// The working directory is prefixed rather than filepath.Abs used, which
	// would clean "a/.." lexically before the links are resolved, when the
	// kernel resolves ".." from wherever a link "a" points.
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(filepath.Separator) + path
	}
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		dir, derr := filepath.EvalSymlinks(filepath.Dir(path))
		if errors.Is(derr, os.ErrNotExist) {
			return path, nil
		}
		if derr != nil {
			return "", derr
		}
		return filepath.Join(dir, filepath.Base(path)), nil
	}
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// uncheckable refuses a path whose files could not be inspected.
func uncheckable(path string, cause error) error {
	return fmt.Errorf("%w: could not check whether a -wal beside %s holds observations (%w)",
		ErrStrandedWAL, path, cause)
}

// strandedError describes a -wal SQLite would delete, and names the files to
// copy before anything is changed: a copy is the only way back, and the -shm
// goes with it because the -wal is read through it.
func strandedError(db string, missing bool, walPath string, wal os.FileInfo) error {
	state := "is empty"
	if missing {
		state = "is missing"
	}
	held := fmt.Sprintf("holds %d bytes, which may be observations not yet written into the database; "+
		"opening the database with SQLite — the sqlite3 shell, another tool, or a field-docket build older "+
		"than this one — deletes that -wal", wal.Size())
	if !wal.Mode().IsRegular() {
		held = "is " + describeType(wal.Mode()) + ", which opening the database with SQLite would try to delete"
	}

	files := []string{walPath}
	if _, err := os.Lstat(db + "-shm"); err == nil {
		files = append(files, db+"-shm")
	}
	if !missing {
		files = append(files, db)
	}

	them := "them"
	if len(files) == 1 {
		them = "it"
	}
	return fmt.Errorf("%w: the database %s %s, but the -wal beside it, %s, %s. Before changing anything, "+
		"copy %s somewhere safe; once the copy is safe, moving %s aside lets field-docket create a new "+
		"store at this path", ErrStrandedWAL, db, state, walPath, held, joinFiles(files), them)
}

// joinFiles lists paths as a reader would: "a", "a and b", "a, b and c".
func joinFiles(files []string) string {
	if len(files) == 1 {
		return files[0]
	}
	return strings.Join(files[:len(files)-1], ", ") + " and " + files[len(files)-1]
}
