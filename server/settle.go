package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// settleOnDisk makes a verified copy durable on the disk it was copied to,
// before its original is deleted. Reading the copy back proves its bytes,
// but the read is served from the NAS's memory: the copy may not have
// reached the destination disk yet, while the original's deletion on its own
// disk is committed within seconds. Measured on a DS124 (DSM 7.4.1): a power
// cut 15 s into a verified move to an exFAT USB disk lost four files — the
// originals deleted, the copies never written. A variable so tests can make
// it fail.
var settleOnDisk = settleCopy

// settleCopy flushes the whole filesystem holding path (the copy's data, its
// folder entries and the rename that put it in place), then syncs the copy
// itself — every file and folder inside it for a folder — so a failed write
// is reported rather than only attempted. A filesystem that cannot sync a
// file or folder says so with EINVAL or ENOTSUP, which is not a failed write
// once the filesystem flush has succeeded; any other error is.
func settleCopy(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syncFilesystem(f); err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return syncTolerant(f)
	}
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		// Links and special files are not followed: the filesystem flush
		// above already wrote them out, and opening one could reach outside
		// the copy.
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		e, oerr := os.Open(p)
		if oerr != nil {
			return oerr
		}
		serr := syncTolerant(e)
		e.Close()
		return serr
	})
}

func syncTolerant(f *os.File) error {
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}
