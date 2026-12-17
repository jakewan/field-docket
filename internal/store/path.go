package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
