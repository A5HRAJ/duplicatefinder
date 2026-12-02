//go:build !linux

package main

import "os"

// syncFilesystem is a no-op off Linux: the daemon only runs on DSM, and on
// the development hosts the per-file syncs in settleCopy are enough.
func syncFilesystem(*os.File) error { return nil }
