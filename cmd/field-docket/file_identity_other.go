//go:build !unix

package main

import "path/filepath"

// fileIdentity names the file at path by its resolved path, where the platform
// reports no device and inode. A hard link reads as another file here.
func fileIdentity(path string) (string, error) {
	return filepath.EvalSymlinks(displayPath(path))
}
