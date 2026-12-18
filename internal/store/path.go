package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultPath returns the store location under the XDG state directory.
//
// XDG_STATE_HOME is read with os.Getenv rather than through os.UserConfigDir so
// the resolution is identical on every platform and can be exercised with
// t.Setenv. The fallback is not a rare branch: agent shells are non-interactive
// and do not source the profile that exports the XDG variables, so
// ~/.local/state is the live path in the environment this server actually runs
// in.
func DefaultPath() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving home directory for the default store path: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "field-docket", "field-docket.db"), nil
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
// there; where the directory is missing too, there is nothing to find yet. A
// link that leads nowhere is an error, and so refused.
//
// A missing directory is refused where the path holds a "..". With "new"
// missing, "new/../link/../new" names nothing yet, but once "new" exists,
// whoever makes it, the kernel follows "link" to wherever it leads, which may
// already hold a docket or loose sidecars. Where the path would then lead cannot be known before the
// directory is made, so no check made beforehand could judge the files it
// names. Without a "..", making the missing directories leads only into the
// new, empty ones.
func resolveDatabasePath(path string) (string, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		dir, base := splitDir(path)
		resolved, derr := filepath.EvalSymlinks(dir)
		if errors.Is(derr, os.ErrNotExist) {
			// The final component counts too: "new/.." leads wherever "new"
			// turns out to be once it is made.
			if slices.Contains(strings.FieldsFunc(path, isPathSeparator), "..") {
				return "", fmt.Errorf("the directory of %s does not exist, and the path holds a \"..\", "+
					"so where it leads cannot be known until the directory is made; create the directory "+
					"first, or name the store without \"..\"", path)
			}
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

// splitDir splits an absolute path at its last separator into the directory
// and the final component, without cleaning. filepath.Dir cleans, and so
// removes "a/.." before anything can follow the link "a", naming a directory
// the kernel never reaches.
func splitDir(path string) (dir, base string) {
	// Either separator, since Windows takes "/" as well as "\\", and a path
	// given with only "/" there would otherwise find none.
	i := strings.LastIndexFunc(path, isPathSeparator)
	dir, base = path[:i], path[i+1:]
	// A file at the root leaves only the volume name: "" here, "C:" on
	// Windows, which would name the working directory, not the root.
	if dir == filepath.VolumeName(path) {
		dir += string(filepath.Separator)
	}
	return dir, base
}

// isPathSeparator is os.IsPathSeparator for a rune, so "/" counts on Windows
// as well as "\\".
func isPathSeparator(r rune) bool {
	return r < 0x80 && os.IsPathSeparator(uint8(r))
}

// resolvePath names the database SQLite would open for the store path, as an
// absolute path through any symbolic links: the file whose -wal, -shm and
// -journal sit beside it, and so the one an operator repairs or copies. A
// link that leads nowhere is an error satisfying errors.Is(err,
// os.ErrNotExist).
func resolvePath(path string) (string, error) {
	abs, err := absolutePath(path)
	if err != nil {
		return "", err
	}
	return resolveDatabasePath(abs)
}

// Exempts reports whether any entry names the docket whose database is
// database, as InspectPermissions resolved it for the store path. Each entry
// is resolved the same way, so an entry and a store path match when they lead
// to the same database, whatever links or ".." either is spelled through:
// cleaning a spelling as text would take a ".." from the wrong directory, and
// could name another docket. git's safe.directory likewise resolves both
// sides of its comparison through their links before comparing.
//
// An entry that cannot be resolved here, such as a link that leads nowhere,
// exempts nothing and is no error. One config may be shared across machines,
// and an entry naming a path that exists only on another is not a fault on
// this one; git's safe.directory skips such an entry for that reason. That
// includes an entry the kernel cannot look up, such as a chain of links
// longer than it follows: filepath.EvalSymlinks walks one link at a time and
// would follow the chain further, to a docket no lookup of the entry reaches.
//
// Resolving an entry trusts every directory and link along it: whoever can
// change one of them decides which docket the entry reaches.
//
// The permission check and this match share one resolver. Were it to drift
// from the one SQLite uses, the check would judge files SQLite does not open
// and this would match that same file, so the exemption would add nothing
// wrong of its own. Each side of that drift is pinned to the kernel's
// reading of a link and of a ".." after one: SQLite's by
// TestOpeningThroughALinkKeepsTheSidecarsBesideItsTarget and
// TestOpenMakesNoDirectoryTheKernelDoesNotReach, the resolver's by
// TestInspectPermissionsResolvesLinksAnywhereInTheStorePath.
func Exempts(database string, entries []string) bool {
	for _, entry := range entries {
		// A database not made yet is not found by the lookup, but still
		// names a file, which resolvePath resolves.
		if _, serr := os.Stat(entry); serr != nil && !errors.Is(serr, fs.ErrNotExist) {
			continue
		}
		resolved, err := resolvePath(entry)
		if err == nil && resolved == database {
			return true
		}
	}
	return false
}
