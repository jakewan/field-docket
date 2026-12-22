//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

// fileIdentity names the file at path by device and inode, so that every name
// it has, a hard link included, gives the same answer.
func fileIdentity(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("%s: no device and inode reported", shownPath(path))
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
