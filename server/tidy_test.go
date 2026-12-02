package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The hidden name, the original's path and its copy are on disk in the
// journal before File Station is asked to rename the original: a stop right
// after the rename leaves nothing the next start does not know about.
func TestRetireRecordsTheHiddenNameBeforeRenaming(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	tracked(t, f, sess, dir, p)
	var hidden string
	var atRename []journalLine
	f.onRename = func(path, name string) bool {
		if strings.HasPrefix(name, ".dupfinder-del-") {
			hidden, atRename = name, journalLines(t, dir)
		}
		return true
	}
	if _, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if hidden == "" {
		t.Fatal("the original was never renamed to a hidden name")
	}
	var got *journalLine
	for i := range atRename {
		if atRename[i].Retire != "" {
			got = &atRename[i]
		}
	}
	if got == nil {
		t.Fatalf("no Retire line in the journal when the rename was asked for: %+v", atRename)
	}
	if got.Where != "/Backups/"+hidden || got.Retire != filepath.Join(f.root, hidden) ||
		got.Orig != "/Backups/a.bin" || got.Copy != filepath.Join(f.root, "dest", "a.bin") {
		t.Errorf("Retire line: %+v", got)
	}
}

// writeRetireJournal is the journal of a batch stopped right after the
// original took its hidden name.
func writeRetireJournal(t *testing.T, dir, src, hiddenShare, hiddenFS, origShare, copyFS string) {
	t.Helper()
	j, err := openJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.f.Close()
	for _, l := range []journalLine{
		{Begin: &journalBegin{ID: "m1", Tool: "duplicates", Dest: "/Backups/dest", Files: []string{src}}},
		{Start: src},
		{Placed: copyFS, Where: "/Backups/dest/" + filepath.Base(copyFS)},
		{Retire: hiddenFS, Where: hiddenShare, Orig: origShare, Copy: copyFS},
	} {
		if err := j.write(l, true); err != nil {
			t.Fatal(err)
		}
	}
}

func reportError(r *moveReport, path string) string {
	if r == nil {
		return ""
	}
	for _, e := range r.Errors {
		if e["path"] == path {
			return e["error"]
		}
	}
	return ""
}

// A stop between hiding the original and deleting it: the next start knows
// about it, and the next move or scan deletes it once it matches its copy
// byte for byte, and says the move finished.
func TestHiddenOriginalIsDeletedWhenItMatchesItsCopy(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	body := bytes.Repeat([]byte{0x42}, 80*1024)
	src := filepath.Join(f.root, "a.bin")
	hidden := filepath.Join(f.root, ".dupfinder-del-1")
	cp := filepath.Join(f.root, "dest", "a.bin")
	os.WriteFile(hidden, body, 0o644)
	os.WriteFile(cp, body, 0o644)
	writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/a.bin", cp)

	s := reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	if msg := reportError(s.lastMove, src); !strings.Contains(msg, "next time you scan or move") {
		t.Errorf("the interrupted report must say what happens next, got %q", msg)
	}
	if len(s.tidy) != 1 || s.tidy[0].Retired != "/Backups/.dupfinder-del-1" || s.tidy[0].Src != src {
		t.Fatalf("the hidden original was not noted for tidying: %+v", s.tidy)
	}
	// It survives another restart before the next move or scan.
	s = reload(dir)
	s.loadMoveReport()
	s.loadTidy()
	if len(s.tidy) != 1 {
		t.Fatalf("the note did not survive a restart: %+v", s.tidy)
	}

	s.tidyUp(sess)
	if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
		t.Errorf("the hidden original is still there: %v", err)
	}
	if got, err := os.ReadFile(cp); err != nil || !bytes.Equal(got, body) {
		t.Errorf("the copy must be untouched: %v", err)
	}
	if f.recursiveDeletes != 0 {
		t.Errorf("a file is deleted with recursive=false, got %d recursive deletes", f.recursiveDeletes)
	}
	if reportError(s.lastMove, src) != "" || len(s.lastMove.Moved) != 1 || s.lastMove.Moved[0] != src {
		t.Errorf("the report must now say it moved: %+v", s.lastMove)
	}
	if len(s.tidy) != 0 {
		t.Errorf("the note must be gone: %+v", s.tidy)
	}
	if _, err := os.Stat(filepath.Join(dir, tidyFile)); !os.IsNotExist(err) {
		t.Errorf("an empty tidy list leaves no file: %v", err)
	}
}

// When the copy differs from the hidden original, or is gone, the original
// is put back under its own name — which can never lose anything.
func TestHiddenOriginalIsPutBackWhenItsCopyDoesNotMatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		copy []byte // nil: the copy is gone
	}{
		{"differs", bytes.Repeat([]byte{0x43}, 80*1024)},
		{"gone", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, sess := newMoveVerifyFake(t)
			dir := t.TempDir()
			os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
			body := bytes.Repeat([]byte{0x42}, 80*1024)
			src := filepath.Join(f.root, "a.bin")
			hidden := filepath.Join(f.root, ".dupfinder-del-1")
			cp := filepath.Join(f.root, "dest", "a.bin")
			os.WriteFile(hidden, body, 0o644)
			if tc.copy != nil {
				os.WriteFile(cp, tc.copy, 0o644)
			}
			writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/a.bin", cp)
			s := reload(dir)
			s.loadTidy()
			s.replayMoveJournal()
			s.tidyUp(sess)
			if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("the original must be back under its own name, whole: %v", err)
			}
			if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
				t.Errorf("the hidden name must be gone: %v", err)
			}
			if tc.copy != nil {
				if got, _ := os.ReadFile(cp); !bytes.Equal(got, tc.copy) {
					t.Error("the copy must be untouched")
				}
			}
			// Only when there IS a copy does the report speak of two: told to
			// "delete one", a user could otherwise delete the only one.
			msg := reportError(s.lastMove, src)
			if tc.copy != nil && !strings.Contains(msg, "both copies now exist") {
				t.Errorf("the report must say the original was put back beside its copy, got %q", msg)
			}
			if tc.copy == nil && (strings.Contains(msg, "both copies") || !strings.Contains(msg, "the only copy")) {
				t.Errorf("the report must say the original is the only copy, got %q", msg)
			}
			if len(s.tidy) != 0 {
				t.Errorf("the note must be gone: %+v", s.tidy)
			}
		})
	}
}

// A hidden FOLDER is deleted only when every entry in it matches its copy.
func TestHiddenFolderIsDeletedOnlyWhenEveryEntryMatches(t *testing.T) {
	for _, same := range []bool{true, false} {
		f, sess := newMoveVerifyFake(t)
		dir := t.TempDir()
		hidden := filepath.Join(f.root, ".dupfinder-del-1")
		cp := filepath.Join(f.root, "dest", "junk")
		for _, d := range []string{hidden, cp} {
			os.MkdirAll(filepath.Join(d, "@eaDir"), 0o755)
			os.WriteFile(filepath.Join(d, "x.tmp"), []byte("tmp bytes"), 0o644)
			os.WriteFile(filepath.Join(d, "@eaDir", "thumb"), []byte("t"), 0o644)
		}
		if !same {
			os.WriteFile(filepath.Join(cp, "x.tmp"), []byte("tmp bytez"), 0o644) // same size, other bytes
		}
		src := filepath.Join(f.root, "junk")
		writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/junk", cp)
		s := reload(dir)
		s.loadTidy()
		s.replayMoveJournal()
		s.tidyUp(sess)
		_, herr := os.Lstat(hidden)
		_, serr := os.Lstat(src)
		if same && (!os.IsNotExist(herr) || !os.IsNotExist(serr)) {
			t.Errorf("an identical hidden folder must be deleted: hidden %v, src %v", herr, serr)
		}
		if !same && (serr != nil || !os.IsNotExist(herr)) {
			t.Errorf("a folder whose copy differs must be put back: hidden %v, src %v", herr, serr)
		}
	}
}

// An original that could be neither deleted nor put back during the move is
// noted by the batch, and settled by the next move or scan.
func TestOriginalStuckUnderItsHiddenNameIsSettledLater(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	tracked(t, f, sess, dir, p)
	left := &batchLeft{reportID: "m1"}
	sess.track.left = left
	f.onDelete = func(path string) bool { return !strings.Contains(path, ".dupfinder-del-") }
	f.onRename = func(path, name string) bool { return !strings.Contains(path, ".dupfinder-del-") }
	_, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, false, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) || !strings.Contains(err.Error(), ".dupfinder-del-") {
		t.Fatalf("want the original reported at its hidden name, got %v", err)
	}
	if len(left.retired) != 1 || left.retired[0].Src != p || left.retired[0].ReportID != "m1" {
		t.Fatalf("the stuck original was not collected: %+v", left.retired)
	}
	s := &Server{varDir: dir, results: map[string]*toolResult{}}
	s.publishMoveReport(&moveReport{ID: "m1", Moved: []string{}, Errors: []map[string]string{{"path": p, "error": err.Error()}}})
	s.noteLeftovers(left)

	s = reload(dir)
	s.loadMoveReport()
	s.loadTidy()
	f.onDelete, f.onRename = nil, nil
	s.tidyUp(sess)
	if got := leftovers(t, f.root); len(got) != 0 {
		t.Errorf("hidden entries left: %v", got)
	}
	if got, rerr := os.ReadFile(filepath.Join(f.root, "dest", "a.bin")); rerr != nil || !bytes.Equal(got, body) {
		t.Errorf("the copy must be whole: %v", rerr)
	}
	if reportError(s.lastMove, p) != "" || len(s.lastMove.Moved) != 1 {
		t.Errorf("the report must now say it moved: %+v", s.lastMove)
	}
}

// A report replaced by a later move's is left alone.
func TestTidyDoesNotTouchALaterMovesReport(t *testing.T) {
	s := &Server{results: map[string]*toolResult{}}
	later := &moveReport{ID: "m2", Moved: []string{}, Errors: []map[string]string{{"path": "/x", "error": "e"}}}
	s.lastMove = later
	s.amendReport(tidyItem{Src: "/x", ReportID: "m1"}, true, "")
	if s.lastMove != later || len(later.Errors) != 1 {
		t.Errorf("a later move's report was changed: %+v", s.lastMove)
	}
}

// Staging folders a stopped batch left: an empty one is removed, one holding
// anything is left as it is, and one already gone is not noted at all.
func TestLeftoverStagingFoldersAreRemovedOnlyWhenEmpty(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	dest := filepath.Join(f.root, "dest")
	empty := filepath.Join(dest, ".dupfinder-tmp-1")
	full := filepath.Join(dest, ".dupfinder-tmp-2")
	gone := filepath.Join(dest, ".dupfinder-tmp-3")
	os.MkdirAll(empty, 0o755)
	os.MkdirAll(full, 0o755)
	os.WriteFile(filepath.Join(full, "a.bin"), []byte("only copy?"), 0o644)
	j, err := openJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []journalLine{
		{Begin: &journalBegin{ID: "m1", Files: []string{"/a", "/b", "/c"}}},
		{Start: "/a"}, {Staging: empty, Where: "/Backups/dest/.dupfinder-tmp-1"},
		{Done: "/a", Err: "x"},
		{Start: "/b"}, {Staging: gone, Where: "/Backups/dest/.dupfinder-tmp-3"},
		{Done: "/b", Moved: true},
		{Start: "/c"}, {Staging: full, Where: "/Backups/dest/.dupfinder-tmp-2"},
	} {
		j.write(l, true)
	}
	j.f.Close()
	s := reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	if len(s.tidy) != 2 {
		t.Fatalf("want the two staging folders still there noted, got %+v", s.tidy)
	}
	s.tidyUp(sess)
	if _, err := os.Lstat(empty); !os.IsNotExist(err) {
		t.Errorf("the empty staging folder must be removed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(full, "a.bin")); err != nil || string(b) != "only copy?" {
		t.Errorf("a staging folder holding anything must be left as it is: %v", err)
	}
	if f.recursiveDeletes != 0 {
		t.Errorf("staging folders are removed with recursive=false only, got %d recursive deletes", f.recursiveDeletes)
	}
	if len(s.tidy) != 0 {
		t.Errorf("both are settled: %+v", s.tidy)
	}
}

// A staging folder on a disk that is away (unplugged mid-move) stays noted
// until the disk is back, and is removed then.
func TestStagingFolderOnAnUnpluggedDiskIsRemovedWhenItComesBack(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	usb := filepath.Join(f.root, "usb")
	stg := filepath.Join(usb, ".dupfinder-tmp-1")
	s := &Server{varDir: dir, results: map[string]*toolResult{}}
	s.noteLeftovers(&batchLeft{staging: []stagingLeft{{share: "/Backups/usb/.dupfinder-tmp-1", fs: stg}}})
	if len(s.tidy) != 1 {
		t.Fatalf("a staging folder whose disk is away must be noted: %+v", s.tidy)
	}
	f.away = true
	s.tidyUp(sess)
	if len(s.tidy) != 1 {
		t.Fatalf("the note must stay while the disk is away: %+v", s.tidy)
	}
	f.away = false
	os.MkdirAll(stg, 0o755) // the disk is back, with the folder on it
	s.tidyUp(sess)
	if _, err := os.Lstat(stg); !os.IsNotExist(err) {
		t.Errorf("the empty staging folder must be removed once its disk is back: %v", err)
	}
	if len(s.tidy) != 0 {
		t.Errorf("settled: %+v", s.tidy)
	}
}

// A disk that comes back without the folder the staging folder was made in —
// made moments before it was unplugged, and never written out — settles the
// note: nothing of it can come back any more.
func TestStagingFolderWhoseFolderNeverCameBackIsSettled(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	stg := filepath.Join(f.root, "usb", "dest", ".dupfinder-tmp-1")
	s := &Server{varDir: t.TempDir(), results: map[string]*toolResult{}}
	s.noteLeftovers(&batchLeft{staging: []stagingLeft{{share: "/Backups/usb/dest/.dupfinder-tmp-1", fs: stg}}})
	if len(s.tidy) != 1 {
		t.Fatalf("a staging folder whose disk is away must be noted: %+v", s.tidy)
	}
	f.away = true
	s.tidyUp(sess)
	if len(s.tidy) != 1 {
		t.Fatalf("the note must stay while the disk is away: %+v", s.tidy)
	}
	f.away = false // back, but without usb/dest
	s.tidyUp(sess)
	if len(s.tidy) != 0 {
		t.Errorf("the disk is back and the folder with it is gone: the note is settled, got %+v", s.tidy)
	}
	if shareTop("/usbshare1/a/b") != "/usbshare1" || shareTop("/usbshare1") != "/usbshare1" || shareTop("") != "" || shareTop("x/y") != "" {
		t.Error("shareTop")
	}
}

// A batch notes only the staging folders still there at its end.
func TestBatchNotesOnlyStagingFoldersStillThere(t *testing.T) {
	root := t.TempDir()
	there := filepath.Join(root, ".dupfinder-tmp-1")
	os.Mkdir(there, 0o755)
	s := &Server{varDir: t.TempDir(), results: map[string]*toolResult{}}
	s.noteLeftovers(&batchLeft{staging: []stagingLeft{
		{share: "/s/.dupfinder-tmp-1", fs: there},
		{share: "/s/.dupfinder-tmp-2", fs: filepath.Join(root, ".dupfinder-tmp-2")},
	}})
	if len(s.tidy) != 1 || s.tidy[0].Staging != "/s/.dupfinder-tmp-1" {
		t.Errorf("noted: %+v", s.tidy)
	}
}

// The staging folder is journaled before File Station is asked to make it.
func TestStagingFolderIsJournaledBeforeItIsMade(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	tracked(t, f, sess, dir, p)
	f.onCreate = func(path, name string) {
		if !strings.HasPrefix(name, ".dupfinder-tmp-") {
			return
		}
		for _, l := range journalLines(t, dir) {
			if l.Where == path+"/"+name && l.Staging != "" {
				return
			}
		}
		t.Errorf("staging folder %s/%s made before its journal line", path, name)
	}
	if _, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil); err != nil {
		t.Fatal(err)
	}
}

// DSM can answer that a delete succeeded when the disk refused it. The
// original is then reported where it is, not as moved, and the next move or
// scan deletes it once the disk lets it; a staging folder stays noted too.
func TestADeleteIsBelievedOnlyOnceItsTargetIsGone(t *testing.T) {
	forceTransit(t)
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	tracked(t, f, sess, dir, p)
	left := &batchLeft{reportID: "m1"}
	sess.track.left = left
	f.falseDelete = func(path string) bool { return strings.Contains(path, ".dupfinder-del-") }
	_, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) || !strings.Contains(err.Error(), "tries again") {
		t.Fatalf("a delete that did not happen must not be reported as a move, got %v", err)
	}
	if len(left.retired) != 1 {
		t.Fatalf("the original left behind must be noted: %+v", left.retired)
	}
	s := &Server{varDir: dir, results: map[string]*toolResult{}}
	s.publishMoveReport(&moveReport{ID: "m1", Moved: []string{}, Errors: []map[string]string{{"path": p, "error": err.Error()}}})
	s.noteLeftovers(left)
	s.tidyUp(sess) // the disk still refuses
	if len(s.tidy) != 1 || len(leftovers(t, f.root)) != 1 {
		t.Fatalf("still refused: the note and the original must stay: %+v", s.tidy)
	}
	f.falseDelete = nil // the disk was checked
	s.tidyUp(sess)
	if len(s.tidy) != 0 || len(leftovers(t, f.root)) != 0 {
		t.Fatalf("settled once the disk lets it: %+v %v", s.tidy, leftovers(t, f.root))
	}
	if got, _ := os.ReadFile(filepath.Join(f.root, "dest", "a.bin")); !bytes.Equal(got, body) {
		t.Error("the copy must be whole")
	}
	if reportError(s.lastMove, p) != "" || len(s.lastMove.Moved) != 1 {
		t.Errorf("the report must now say it moved: %+v", s.lastMove)
	}

	stg := filepath.Join(f.root, "dest", ".dupfinder-tmp-9")
	os.Mkdir(stg, 0o755)
	f.falseDelete = func(path string) bool { return strings.Contains(path, ".dupfinder-tmp-") }
	s.noteLeftovers(&batchLeft{staging: []stagingLeft{{share: "/Backups/dest/.dupfinder-tmp-9", fs: stg}}})
	s.tidyUp(sess)
	if len(s.tidy) != 1 {
		t.Fatalf("a staging folder the disk would not remove stays noted: %+v", s.tidy)
	}
	f.falseDelete = nil
	s.tidyUp(sess)
	if _, err := os.Lstat(stg); !os.IsNotExist(err) || len(s.tidy) != 0 {
		t.Errorf("removed once the disk lets it: %v %+v", err, s.tidy)
	}
}

// writeHiddenOriginal sets up an original left under its hidden name with its
// copy at the destination, as a batch stopped between the two leaves them,
// and the server that will tidy it.
func writeHiddenOriginal(t *testing.T, f *moveVerifyFake, body, copyBody []byte) (s *Server, src, hidden, cp string) {
	t.Helper()
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	src = filepath.Join(f.root, "a.bin")
	hidden = filepath.Join(f.root, ".dupfinder-del-1")
	cp = filepath.Join(f.root, "dest", "a.bin")
	os.WriteFile(hidden, body, 0o644)
	os.WriteFile(cp, copyBody, 0o644)
	writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/a.bin", cp)
	s = reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	return s, src, hidden, cp
}

// The copy a hidden original matched is forced onto its disk before the
// original is deleted, as during a move: the file at the copy's path may be
// a newer one, still only in the NAS's memory. One that cannot be saved puts
// the original back.
func TestTidySavesTheCopyToDiskBeforeDeletingTheOriginal(t *testing.T) {
	body := bytes.Repeat([]byte{0x42}, 80*1024)
	t.Run("saved first", func(t *testing.T) {
		f, sess := newMoveVerifyFake(t)
		s, _, hidden, cp := writeHiddenOriginal(t, f, body, body)
		var settled []string
		old := settleOnDisk
		settleOnDisk = func(p string) error {
			if _, err := os.Lstat(hidden); err != nil {
				t.Errorf("the copy was saved only after the original was deleted")
			}
			settled = append(settled, p)
			return nil
		}
		defer func() { settleOnDisk = old }()
		s.tidyUp(sess)
		if len(settled) != 1 || settled[0] != cp {
			t.Errorf("the copy must be saved to disk, got %v", settled)
		}
		if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
			t.Errorf("the original must then be deleted: %v", err)
		}
	})
	t.Run("cannot be saved", func(t *testing.T) {
		f, sess := newMoveVerifyFake(t)
		s, src, hidden, _ := writeHiddenOriginal(t, f, body, body)
		old := settleOnDisk
		settleOnDisk = func(string) error { return errors.New("input/output error") }
		defer func() { settleOnDisk = old }()
		s.tidyUp(sess)
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("the original must be put back whole: %v", err)
		}
		if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
			t.Errorf("the hidden name must be gone: %v", err)
		}
	})
}

// An original written to after it was compared — by a program that still had
// it open — is not deleted: the comparison no longer speaks for it.
func TestTidyKeepsAnOriginalThatChangedAfterTheComparison(t *testing.T) {
	body := bytes.Repeat([]byte{0x42}, 80*1024)
	for _, folder := range []bool{false, true} {
		f, sess := newMoveVerifyFake(t)
		var s *Server
		var src, hidden string
		var changed string
		if folder {
			dir := t.TempDir()
			src = filepath.Join(f.root, "junk")
			hidden = filepath.Join(f.root, ".dupfinder-del-1")
			cp := filepath.Join(f.root, "dest", "junk")
			for _, d := range []string{hidden, cp} {
				os.MkdirAll(d, 0o755)
				os.WriteFile(filepath.Join(d, "x.tmp"), body, 0o644)
			}
			changed = filepath.Join(hidden, "x.tmp")
			writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/junk", cp)
			s = reload(dir)
			s.loadTidy()
			s.replayMoveJournal()
		} else {
			s, src, hidden, _ = writeHiddenOriginal(t, f, body, body)
			changed = hidden
		}
		old := settleOnDisk
		settleOnDisk = func(string) error {
			// Between the comparison and the delete: same size, newer bytes.
			later := bytes.Repeat([]byte{0x99}, len(body))
			if err := os.WriteFile(changed, later, 0o644); err != nil {
				t.Fatal(err)
			}
			fi, _ := os.Lstat(changed)
			os.Chtimes(changed, fi.ModTime(), fi.ModTime().Add(1500*1e6))
			return nil
		}
		s.tidyUp(sess)
		settleOnDisk = old
		if _, err := os.Lstat(src); err != nil {
			t.Errorf("folder=%v: the changed original must be put back, not deleted: %v", folder, err)
		}
		if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
			t.Errorf("folder=%v: the hidden name must be gone: %v", folder, err)
		}
	}
}

// A hidden original on a disk that is away — a USB disk the move came from,
// unplugged before the next scan — stays noted until the disk is back, and is
// settled then. File Station finds nothing on an absent disk, which must not
// read as "already deleted".
func TestHiddenOriginalOnAnUnpluggedDiskIsSettledWhenItComesBack(t *testing.T) {
	body := bytes.Repeat([]byte{0x42}, 80*1024)
	f, sess := newMoveVerifyFake(t)
	s, _, hidden, cp := writeHiddenOriginal(t, f, body, body)
	f.away = true
	s.tidyUp(sess)
	if len(s.tidy) != 1 {
		t.Fatalf("the note must stay while the disk is away: %+v", s.tidy)
	}
	s = reload(s.varDir)
	s.loadTidy()
	if len(s.tidy) != 1 {
		t.Fatalf("the note must survive a restart: %+v", s.tidy)
	}
	f.away = false
	s.tidyUp(sess)
	if _, err := os.Lstat(hidden); !os.IsNotExist(err) {
		t.Errorf("once the disk is back the original must be settled: %v", err)
	}
	if got, _ := os.ReadFile(cp); !bytes.Equal(got, body) {
		t.Error("the copy must be whole")
	}
	if len(s.tidy) != 0 {
		t.Errorf("settled: %+v", s.tidy)
	}
}

// Only a FOLDER named @eaDir is DSM's thumbnail cache; a file of that name is
// compared like any other, so a hidden folder holding one its copy lacks is
// put back, not deleted.
func TestAFileNamedEaDirIsComparedLikeAnyOther(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	dir := t.TempDir()
	hidden := filepath.Join(f.root, ".dupfinder-del-1")
	cp := filepath.Join(f.root, "dest", "junk")
	for _, d := range []string{hidden, cp} {
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "x.tmp"), []byte("tmp bytes"), 0o644)
	}
	os.WriteFile(filepath.Join(hidden, "@eaDir"), []byte("not a cache"), 0o644)
	src := filepath.Join(f.root, "junk")
	writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/junk", cp)
	s := reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	s.tidyUp(sess)
	if b, err := os.ReadFile(filepath.Join(src, "@eaDir")); err != nil || string(b) != "not a cache" {
		t.Fatalf("the folder must be put back with its file: %v", err)
	}
	m, err := takeManifest(src, false)
	if err != nil || m["@eaDir"].typ.IsDir() || len(m) != 2 {
		t.Errorf("a file named @eaDir is an entry of the manifest: %+v %v", m, err)
	}
}

// A note that cannot be saved keeps the journal that holds it, so a restart
// still knows; it is noted once the list can be written.
func TestJournalStaysWhenTheTidyListCannotBeSaved(t *testing.T) {
	body := bytes.Repeat([]byte{0x42}, 1024)
	f, _ := newMoveVerifyFake(t)
	dir := t.TempDir()
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	src := filepath.Join(f.root, "a.bin")
	hidden := filepath.Join(f.root, ".dupfinder-del-1")
	cp := filepath.Join(f.root, "dest", "a.bin")
	os.WriteFile(hidden, body, 0o644)
	os.WriteFile(cp, body, 0o644)
	writeRetireJournal(t, dir, src, "/Backups/.dupfinder-del-1", hidden, "/Backups/a.bin", cp)
	// tidy.json cannot be written: a folder sits where it would go.
	block := filepath.Join(dir, tidyFile)
	os.Mkdir(block, 0o755)
	os.WriteFile(filepath.Join(block, "x"), nil, 0o644)

	s := reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	if _, err := os.Stat(filepath.Join(dir, journalFile)); err != nil {
		t.Fatalf("the journal must stay while its note cannot be saved: %v", err)
	}
	if err := s.noteLeftovers(&batchLeft{retired: []tidyItem{{Retired: "/Backups/.x", RetiredFS: "/x"}}}); err == nil {
		t.Error("a batch must learn that its note was not saved")
	}

	os.RemoveAll(block)
	s = reload(dir)
	s.loadTidy()
	s.replayMoveJournal()
	if len(s.tidy) != 1 || s.tidy[0].Retired != "/Backups/.dupfinder-del-1" {
		t.Fatalf("the next start must note it: %+v", s.tidy)
	}
	if _, err := os.Stat(filepath.Join(dir, journalFile)); !os.IsNotExist(err) {
		t.Errorf("once noted, the journal goes: %v", err)
	}
}

// An unplugged USB disk leaves its mount point behind as an empty folder: a
// staging folder made at the top of the disk's shared folder may come back.
func TestStagingFolderUnderAnEmptyMountPointMayRemain(t *testing.T) {
	mount := t.TempDir()
	if !stagingRemains(filepath.Join(mount, ".dupfinder-tmp-1")) {
		t.Error("an empty folder above it may be an absent disk's mount point")
	}
	os.WriteFile(filepath.Join(mount, "a"), nil, 0o644)
	if stagingRemains(filepath.Join(mount, ".dupfinder-tmp-1")) {
		t.Error("a folder above it holding entries is a disk that is there")
	}
}
