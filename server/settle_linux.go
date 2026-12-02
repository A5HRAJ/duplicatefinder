//go:build linux

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncFilesystem writes out everything pending on the filesystem holding f:
// on a FAT-family USB disk a file's folder entry is separate from the file,
// and only a whole-filesystem flush is sure to include it.
func syncFilesystem(f *os.File) error {
	return unix.Syncfs(int(f.Fd()))
}
