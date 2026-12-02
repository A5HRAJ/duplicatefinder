package main

// A verified move between disks must have its copy written to the
// destination disk before the original is deleted (settle.go): reading the
// copy back is served from memory, and a power cut in between lost files on a
// real NAS.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTransitSavesTheCopyToDiskBeforeRemovingTheOriginal(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	var settled []string
	var origAtSettle bool
	old := settleOnDisk
	settleOnDisk = func(path string) error {
		settled = append(settled, path)
		_, err := os.Stat(p)
		origAtSettle = err == nil
		return settleCopy(path)
	}
	t.Cleanup(func() { settleOnDisk = old })
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err != nil {
		t.Fatalf("verified transit failed: %v", err)
	}
	if len(settled) != 2 || filepath.Base(filepath.Dir(settled[0]))[:15] != ".dupfinder-tmp-" || settled[1] != at {
		t.Fatalf("the copy must be saved to disk in staging, then again once placed at %q, saw %v", at, settled)
	}
	if !origAtSettle {
		t.Fatal("the original was deleted before its copy was saved to disk")
	}
	if _, serr := os.Stat(p); !os.IsNotExist(serr) {
		t.Fatal("the original must be removed once its copy is saved")
	}
}

func TestTransitKeepsTheOriginalWhenTheCopyCannotBeSaved(t *testing.T) {
	for _, verify := range []bool{true, false} {
		forceTransit(t)
		f, sess := newMoveVerifyFake(t)
		dest := filepath.Join(f.root, "dest")
		os.Mkdir(dest, 0o755)
		p, want, body := mkMoveFile(t, f, "a.bin")
		old := settleOnDisk
		settleOnDisk = func(string) error { return errors.New("input/output error") }
		at, err := execMoveFSAt(sess, p, p, "/Backups/dest", dest, []entIdent{want}, nil, verify, nil)
		settleOnDisk = old
		if err == nil || !strings.Contains(err.Error(), "could not be confirmed as saved") ||
			!strings.Contains(err.Error(), "the original is untouched") {
			t.Fatalf("verify=%v: a copy that cannot be saved must be refused with the original untouched, got %v", verify, err)
		}
		var mbe movedButError
		if errors.As(err, &mbe) || at != "" {
			t.Fatalf("verify=%v: nothing moved, yet reported as landed (%q, %v)", verify, at, err)
		}
		if got, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(got, body) {
			t.Fatalf("verify=%v: the original must be exactly as it was: %v", verify, rerr)
		}
		if ents, _ := os.ReadDir(dest); len(ents) != 0 {
			t.Fatalf("verify=%v: the unsaved copy was left at the destination: %v", verify, ents)
		}
	}
}

// Once in place, the rename itself must reach the disk too; if that cannot
// be confirmed, both copies are kept.
func TestTransitKeepsBothWhenThePlacedCopyCannotBeSaved(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	old := settleOnDisk
	calls := 0
	settleOnDisk = func(path string) error {
		if calls++; calls == 2 {
			return errors.New("input/output error")
		}
		return settleCopy(path)
	}
	t.Cleanup(func() { settleOnDisk = old })
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, false, nil)
	if err == nil || !strings.Contains(err.Error(), "could not be confirmed as saved") ||
		!strings.Contains(err.Error(), "both copies now exist") {
		t.Fatalf("an unsaved placed copy must leave both copies and say so, got %v", err)
	}
	var mbe movedButError
	if errors.As(err, &mbe) {
		t.Fatal("the original is still at its path — the row must not prune")
	}
	if at == "" {
		t.Fatal("the copy is at the destination and must be reported as landed")
	}
	if got, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the original must be exactly as it was: %v", rerr)
	}
}

func TestTransitFolderIsSavedToDiskBeforeItsOriginalGoes(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	d, want := mkJunkFolder(t, f, "junk")
	var origAtSettle bool
	old := settleOnDisk
	settleOnDisk = func(path string) error {
		_, err := os.Stat(d)
		origAtSettle = err == nil
		return settleCopy(path)
	}
	t.Cleanup(func() { settleOnDisk = old })
	if _, err := execMoveFSAt(sess, d, d, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil); err != nil {
		t.Fatalf("verified folder transit failed: %v", err)
	}
	if !origAtSettle {
		t.Fatal("the original folder was deleted before its copy was saved to disk")
	}
}

func TestSettleCopySyncsFilesAndFoldersAndReportsAMissingCopy(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.bin")
	os.WriteFile(file, []byte("data"), 0o644)
	tree := filepath.Join(dir, "tree")
	os.MkdirAll(filepath.Join(tree, "sub"), 0o755)
	os.WriteFile(filepath.Join(tree, "sub", "x.tmp"), []byte("x"), 0o644)
	os.Symlink("/nonexistent", filepath.Join(tree, "link"))
	if err := settleCopy(file); err != nil {
		t.Fatalf("a file: %v", err)
	}
	if err := settleCopy(tree); err != nil {
		t.Fatalf("a folder with a dangling link inside: %v", err)
	}
	if err := settleCopy(filepath.Join(dir, "gone")); err == nil {
		t.Fatal("a copy that is not there cannot have been saved")
	}
}
